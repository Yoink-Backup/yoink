// Package azblob is the store.Store driver of Azure Blob Storage with version-level immutability, on the standard
// library: one container of one storage account.
//
// The container's locked default immutability policy locks every new blob version from its write, as an S3 bucket's
// default compliance retention does; versioning must be on, which version-level immutability requires. The driver sends
// no immutability header of its own, and the reader checks each version's policy (x-ms-immutability-policy-mode locked,
// until its write plus the store's days).
//
// The driver signs with a client identity by default: an Entra ID service principal (client secret) or a workload
// identity (federated token) whose role is scoped to the container. Its requests carry a bearer token, and its grants
// are user delegation SAS, signed with a user delegation key the identity asks for, valid at most seven days. A
// storage account key controls the whole account, its containers and their policies included, so the driver uses one
// only when the store says so (AccountKey), signing its requests with Shared Key and its grants as service SAS.
//
// A SAS binds no request header, so a grant cannot bind If-None-Match. A grant to write carries only the create
// permission (c), with which Azure refuses to overwrite an existing blob, and never the immutability permission (i), so
// the holder can neither replace a blob nor set a policy of its own. Azure verifies Content-MD5, not SHA-256: the grant
// names the MD5 the holder must send.
//
// The specifications: https://learn.microsoft.com/rest/api/storageservices/blob-service-rest-api,
// https://learn.microsoft.com/rest/api/storageservices/authorize-with-shared-key,
// https://learn.microsoft.com/rest/api/storageservices/create-user-delegation-sas and
// https://learn.microsoft.com/rest/api/storageservices/create-service-sas
package azblob

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Yoink-Backup/yoink/internal/store"
)

// Driver names the driver, as a BackupStore's backend.driver does.
const Driver = "azureBlob"

const (
	// APIVersion is the Blob service version the driver speaks and its grants name.
	APIVersion = "2023-11-03"
	// MaxObject is the largest blob one Put Blob writes.
	MaxObject = 5000 << 20
	// LongestGrant is the longest a user delegation key, and so a grant, lasts.
	LongestGrant = 7 * 24 * time.Hour
	// HeaderVersionID names the version a write made.
	HeaderVersionID = "x-ms-version-id"
	// DefaultAuthority is Entra ID's token endpoint's host.
	DefaultAuthority = "https://login.microsoftonline.com"
	scope            = "https://storage.azure.com/.default"
	sasTime          = "2006-01-02T15:04:05Z"
)

// Config describes one container and the key the driver uses.
type Config struct {
	// Endpoint is the account's blob endpoint: https://<account>.blob.core.windows.net, or an endpoint that names the
	// account as its path's first element (an emulator's, http://127.0.0.1:10000/<account>).
	Endpoint  string
	Container string
	Key       store.Credentials
	// AccountKey allows a storage account key (Key's AccessKey the account, SecretKey its key, base64): the weaker
	// option, since such a key controls the whole account.
	AccountKey bool
	// Authority is Entra ID's token endpoint's base URL; empty: DefaultAuthority.
	Authority string
	HTTP      *http.Client
	Now       func() time.Time
}

// Container is the store of one container.
type Container struct {
	cfg     Config
	account string
	base    *url.URL // the account's endpoint
	key     []byte   // the account key, with AccountKey

	mu         sync.Mutex
	token      string
	tokenUntil time.Time
	keptKey    *delegationKey
}

var (
	_ store.Store  = (*Container)(nil)
	_ store.Walker = (*Container)(nil)
)

// New is the store of a container; it refuses an account key the config does not allow and a key of neither kind.
func New(cfg Config) (*Container, error) {
	u, err := url.Parse(strings.TrimSuffix(cfg.Endpoint, "/"))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("the endpoint %q is no http(s) base URL", cfg.Endpoint)
	}
	if cfg.Container == "" {
		return nil, errors.New("no container")
	}
	c := &Container{cfg: cfg, base: u}
	if p := strings.Trim(u.Path, "/"); p != "" {
		c.account, _, _ = strings.Cut(p, "/")
	} else {
		c.account, _, _ = strings.Cut(u.Host, ".")
	}
	if c.account == "" {
		return nil, fmt.Errorf("the endpoint %q names no account", cfg.Endpoint)
	}
	switch k := cfg.Key; {
	case k.Identity():
	case k.AccessKey == "" && k.SecretKey == "":
		// a store opened only to check its description
	case !cfg.AccountKey:
		return nil, errors.New("an account key controls the whole storage account: the store must allow it (accountKey) or name a client identity")
	default:
		if k.AccessKey != c.account {
			return nil, fmt.Errorf("the account key is account %s's, not %s's", k.AccessKey, c.account)
		}
		if c.key, err = base64.StdEncoding.DecodeString(k.SecretKey); err != nil {
			return nil, errors.New("the account key is no base64")
		}
	}
	if c.cfg.HTTP == nil {
		c.cfg.HTTP = &http.Client{Timeout: 10 * time.Minute}
	}
	return c, nil
}

func (c *Container) now() time.Time {
	if c.cfg.Now != nil {
		return c.cfg.Now().UTC()
	}
	return time.Now().UTC()
}

// Capabilities are Azure Blob's with version-level immutability: locked (compliance) and unlocked (governance)
// policies, SAS, a create that cannot overwrite, Content-MD5 and versions.
func (c *Container) Capabilities() store.Capabilities {
	return Capabilities()
}

// Capabilities describes the storage operations supported by this driver.
func Capabilities() store.Capabilities {
	return store.Capabilities{
		Driver: Driver, LockModes: []string{store.Compliance, store.Governance}, Presign: true, ConditionalCreate: true,
		Checksums: []string{store.MD5}, Versioning: true, MaxObject: MaxObject, LongestGrant: LongestGrant,
		// a write to a blob whose current version is locked makes a new version under the container's policy
		ReplacesLocked: true,
	}
}

// blobURL is the URL of a blob, with query parameters.
func (c *Container) blobURL(key string, query url.Values) string {
	u := *c.base
	u.Path = strings.TrimSuffix(u.Path, "/") + "/" + c.cfg.Container
	if key != "" {
		u.Path += "/" + key
	}
	u.RawPath = ""
	u.RawQuery = query.Encode()
	return u.String()
}

// containerURL is the URL of the container with query parameters.
func (c *Container) containerURL(query url.Values) string {
	return c.blobURL("", query)
}

// errorOf reads Azure's error code from a failed answer, never its message, which may quote a key. An existing blob
// refused to a create reads as 412, as on every backend.
func errorOf(op string, resp *http.Response) error {
	code := resp.Header.Get("x-ms-error-code")
	if code == "" {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		var parsed struct {
			Code string `xml:"Code"`
		}
		_ = xml.Unmarshal(body, &parsed)
		code = parsed.Code
	}
	status := resp.StatusCode
	if status == http.StatusConflict && code == "BlobAlreadyExists" {
		status = http.StatusPreconditionFailed
	}
	return &store.Error{Op: op, Status: status, Code: code}
}

// do signs and sends a request: with a bearer token of the client identity, or with Shared Key.
func (c *Container) do(ctx context.Context, method, rawURL string, body []byte, headers map[string]string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, rawURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.ContentLength = int64(len(body))
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("x-ms-version", APIVersion)
	req.Header.Set("x-ms-date", c.now().Format(http.TimeFormat))
	store.StoredBytes(req)
	switch {
	case c.cfg.Key.Identity():
		token, err := c.bearer(ctx)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
	case c.key != nil:
		req.Header.Set("Authorization", "SharedKey "+c.account+":"+c.sharedKey(req))
	default:
		return nil, errors.New("the store was opened without a key")
	}
	return c.cfg.HTTP.Do(req)
}

// sharedKey signs a request with the account key (Shared Key, version 2009-09-19 and later).
func (c *Container) sharedKey(req *http.Request) string {
	h := req.Header
	length := ""
	if req.ContentLength > 0 {
		length = strconv.FormatInt(req.ContentLength, 10)
	}
	var names []string
	for name := range h {
		if lower := strings.ToLower(name); strings.HasPrefix(lower, "x-ms-") {
			names = append(names, lower)
		}
	}
	slices.Sort(names)
	var headers strings.Builder
	for _, name := range names {
		headers.WriteString(name + ":" + strings.TrimSpace(h.Get(name)) + "\n")
	}
	resource := "/" + c.account + req.URL.EscapedPath()
	query := req.URL.Query()
	var params []string
	for name := range query {
		params = append(params, strings.ToLower(name))
	}
	slices.Sort(params)
	for _, name := range params {
		values := slices.Clone(query[name])
		slices.Sort(values)
		resource += "\n" + name + ":" + strings.Join(values, ",")
	}
	toSign := strings.Join([]string{req.Method, h.Get("Content-Encoding"), h.Get("Content-Language"), length,
		h.Get("Content-MD5"), h.Get("Content-Type"), "", h.Get("If-Modified-Since"), h.Get("If-Match"),
		h.Get("If-None-Match"), h.Get("If-Unmodified-Since"), h.Get("Range"), headers.String() + resource}, "\n")
	return mac(c.key, toSign)
}

func mac(key []byte, s string) string {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(s))
	return base64.StdEncoding.EncodeToString(m.Sum(nil))
}

// bearer is a token of the client identity for the storage service, asked for once and kept until shortly before it
// ends. The client secret or the federated token is the one the credentials hold now: config.Key reads it at each use.
func (c *Container) bearer(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token != "" && c.now().Before(c.tokenUntil) {
		return c.token, nil
	}
	k := c.cfg.Key
	form := url.Values{"grant_type": {"client_credentials"}, "client_id": {k.Client}, "scope": {scope}}
	if k.FederatedToken != "" {
		form.Set("client_assertion_type", "urn:ietf:params:oauth:client-assertion-type:jwt-bearer")
		form.Set("client_assertion", k.FederatedToken)
	} else {
		form.Set("client_secret", k.ClientSecret)
	}
	authority := strings.TrimSuffix(c.cfg.Authority, "/")
	if authority == "" {
		authority = DefaultAuthority
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, authority+"/"+url.PathEscape(k.Tenant)+"/oauth2/v2.0/token", strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := c.cfg.HTTP.Do(req)
	if err != nil {
		return "", fmt.Errorf("the identity's token: %w", store.Keyless(err))
	}
	defer resp.Body.Close()
	body, err := store.ReadResponse(resp, 1<<20)
	if err != nil {
		return "", err
	}
	var answer struct {
		Token     string          `json:"access_token"`
		ExpiresIn json.RawMessage `json:"expires_in"`
		Error     string          `json:"error"`
	}
	_ = json.Unmarshal(body, &answer)
	if resp.StatusCode != http.StatusOK || answer.Token == "" {
		return "", fmt.Errorf("the identity's token: %d %s", resp.StatusCode, answer.Error)
	}
	seconds, _ := strconv.Atoi(strings.Trim(string(answer.ExpiresIn), `"`))
	c.token, c.tokenUntil = answer.Token, c.now().Add(time.Duration(seconds)*time.Second-5*time.Minute)
	return c.token, nil
}

// delegationKey is a user delegation key: what Azure signs a user delegation SAS with.
type delegationKey struct {
	XMLName xml.Name `xml:"UserDelegationKey"`
	OID     string   `xml:"SignedOid"`
	TID     string   `xml:"SignedTid"`
	Start   string   `xml:"SignedStart"`
	Expiry  string   `xml:"SignedExpiry"`
	Service string   `xml:"SignedService"`
	Version string   `xml:"SignedVersion"`
	Value   string   `xml:"Value"`
	until   time.Time
}

// delegation is a user delegation key that lasts at least until, asked for when the kept one ends sooner; it lasts the
// longest Azure grants, so the broker asks for one about once a week.
func (c *Container) delegation(ctx context.Context, until time.Time) (*delegationKey, error) {
	c.mu.Lock()
	kept := c.keptKey
	c.mu.Unlock()
	if kept != nil && !kept.until.Before(until) {
		return kept, nil
	}
	now := c.now()
	body := fmt.Sprintf("<?xml version=\"1.0\" encoding=\"utf-8\"?><KeyInfo><Start>%s</Start><Expiry>%s</Expiry></KeyInfo>",
		now.Add(-5*time.Minute).Format(sasTime), now.Add(LongestGrant-time.Minute).Format(sasTime))
	u := *c.base
	u.RawQuery = "restype=service&comp=userdelegationkey"
	u.Path = strings.TrimSuffix(u.Path, "/") + "/"
	resp, err := c.do(ctx, http.MethodPost, u.String(), []byte(body), map[string]string{"Content-Type": "application/xml"})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, errorOf("user delegation key", resp)
	}
	data, err := store.ReadResponse(resp, 64<<10)
	if err != nil {
		return nil, err
	}
	var k delegationKey
	if err := xml.Unmarshal(data, &k); err != nil || k.Value == "" {
		return nil, errors.New("user delegation key: no key in the answer")
	}
	if k.until, err = time.Parse(time.RFC3339, k.Expiry); err != nil {
		return nil, errors.New("user delegation key: no expiry in the answer")
	}
	c.mu.Lock()
	c.keptKey = &k
	c.mu.Unlock()
	if k.until.Before(until) {
		return nil, fmt.Errorf("a grant until %s outlasts the user delegation key", until.Format(time.RFC3339))
	}
	return &k, nil
}

// grant signs a SAS of one blob (of its version, unless "") with permissions, for expires: a user delegation SAS with a
// client identity, a service SAS with an account key.
func (c *Container) grant(ctx context.Context, method, key, version, permissions string, headers map[string]string, expires time.Duration) (store.Grant, error) {
	if expires < time.Second || expires > LongestGrant-2*time.Minute {
		return store.Grant{}, fmt.Errorf("a grant lasts 1 s to %s, not %s", LongestGrant-2*time.Minute, expires)
	}
	now := c.now()
	start, expiry := now.Add(-5*time.Minute), now.Add(expires).Truncate(time.Second)
	resource, snapshot := "b", ""
	if version != "" {
		resource, snapshot = "bv", version
	}
	canonical := "/blob/" + c.account + "/" + c.cfg.Container + "/" + key
	protocol := ""
	if c.base.Scheme == "https" {
		protocol = "https"
	}
	q := url.Values{"sp": {permissions}, "st": {start.Format(sasTime)}, "se": {expiry.Format(sasTime)}, "sv": {APIVersion}, "sr": {resource}}
	if protocol != "" {
		q.Set("spr", protocol)
	}
	var toSign string
	var signingKey []byte
	if c.cfg.Key.Identity() {
		k, err := c.delegation(ctx, expiry)
		if err != nil {
			return store.Grant{}, err
		}
		if signingKey, err = base64.StdEncoding.DecodeString(k.Value); err != nil {
			return store.Grant{}, errors.New("user delegation key: no base64")
		}
		for name, value := range map[string]string{"skoid": k.OID, "sktid": k.TID, "skt": k.Start, "ske": k.Expiry, "sks": k.Service, "skv": k.Version} {
			q.Set(name, value)
		}
		toSign = strings.Join([]string{permissions, start.Format(sasTime), expiry.Format(sasTime), canonical,
			k.OID, k.TID, k.Start, k.Expiry, k.Service, k.Version, "", "", "", "", protocol, APIVersion, resource, snapshot,
			"", "", "", "", "", ""}, "\n")
	} else {
		if c.key == nil {
			return store.Grant{}, errors.New("the store was opened without a key")
		}
		signingKey = c.key
		toSign = strings.Join([]string{permissions, start.Format(sasTime), expiry.Format(sasTime), canonical,
			"", "", protocol, APIVersion, resource, snapshot, "", "", "", "", "", ""}, "\n")
	}
	q.Set("sig", mac(signingKey, toSign))
	if version != "" {
		q.Set("versionid", version)
	}
	sent := map[string]string{"x-ms-version": APIVersion}
	for k, v := range headers {
		sent[k] = v
	}
	return store.Grant{Method: method, URL: c.blobURL(key, q), Headers: sent, Expires: expiry, VersionHeader: HeaderVersionID}, nil
}

// Delete removes a blob's current version; a blob that is gone counts as removed.
func (c *Container) Delete(ctx context.Context, key string) error {
	resp, err := c.do(ctx, http.MethodDelete, c.blobURL(key, nil), nil, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 && resp.StatusCode != http.StatusNotFound {
		return errorOf("delete "+key, resp)
	}
	return nil
}

// Create makes the container; one that exists already counts as made. A hosting provisions its containers with their
// immutability policies; the platform calls this only to set up an emulator's.
func (c *Container) Create(ctx context.Context) error {
	resp, err := c.do(ctx, http.MethodPut, c.containerURL(url.Values{"restype": {"container"}}), nil, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 && resp.Header.Get("x-ms-error-code") != "ContainerAlreadyExists" {
		return errorOf("create container", resp)
	}
	return nil
}

// GrantPut grants one Put Blob of a new blob (permission c alone), whose body must match Content-MD5.
func (c *Container) GrantPut(key string, sums store.Sums, expires time.Duration) (store.Grant, error) {
	if sums.MD5 == "" {
		return store.Grant{}, errors.New("an Azure grant needs the body's MD5")
	}
	return c.grant(context.Background(), http.MethodPut, key, "", "c", map[string]string{
		"x-ms-blob-type": "BlockBlob", "Content-MD5": sums.MD5, "If-None-Match": "*",
	}, expires)
}

// GrantGet grants one read of a blob, of its version unless "".
func (c *Container) GrantGet(key, version string, expires time.Duration) (store.Grant, error) {
	return c.grant(context.Background(), http.MethodGet, key, version, "r", nil, expires)
}

// Put writes a block blob with its Content-MD5, If-None-Match: * when ifAbsent.
func (c *Container) Put(ctx context.Context, key string, body []byte, ifAbsent bool) (string, error) {
	sum := md5.Sum(body) // a transport checksum Azure verifies
	headers := map[string]string{"x-ms-blob-type": "BlockBlob", "Content-MD5": base64.StdEncoding.EncodeToString(sum[:])}
	if ifAbsent {
		headers["If-None-Match"] = "*"
	}
	resp, err := c.do(ctx, http.MethodPut, c.blobURL(key, nil), body, headers)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return "", errorOf("put "+key, resp)
	}
	return resp.Header.Get(HeaderVersionID), nil
}

func versionQuery(version string) url.Values {
	if version == "" {
		return nil
	}
	return url.Values{"versionid": {version}}
}

// Get reads a blob (a version of it), at most limit bytes, under its listing's ETag unless tag is empty.
func (c *Container) Get(ctx context.Context, key, version, tag string, limit int64) ([]byte, error) {
	var headers map[string]string
	if tag != "" {
		headers = map[string]string{"If-Match": tag}
	}
	resp, err := c.do(ctx, http.MethodGet, c.blobURL(key, versionQuery(version)), nil, headers)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return nil, errorOf("get "+key, resp)
	}
	return store.ReadResponse(resp, limit)
}

// GetRange reads length bytes of a blob (a version of it) from offset, fewer at its end, in a request of its own.
func (c *Container) GetRange(ctx context.Context, key, version string, offset, length int64) ([]byte, error) {
	header, err := store.RangeHeader(key, offset, length)
	if err != nil {
		return nil, err
	}
	resp, err := c.do(ctx, http.MethodGet, c.blobURL(key, versionQuery(version)), nil, map[string]string{"x-ms-range": header})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent {
		return nil, errorOf("get "+key, resp)
	}
	return store.ReadResponse(resp, length)
}

// OpenChecked streams a blob's current version with its length; Azure keeps no SHA-256 of it, so the checksum is "".
func (c *Container) OpenChecked(ctx context.Context, key string) (io.ReadCloser, int64, string, error) {
	resp, err := c.do(ctx, http.MethodGet, c.blobURL(key, nil), nil, nil)
	if err != nil {
		return nil, 0, "", err
	}
	if resp.StatusCode/100 != 2 {
		defer resp.Body.Close()
		return nil, 0, "", errorOf("get "+key, resp)
	}
	return resp.Body, resp.ContentLength, "", nil
}

// blockSize is how much of a streamed blob one Put Block carries, and so all the driver holds of it at once.
const blockSize = 4 << 20

// PutStream writes a block blob of size bytes as it reads body, without holding it: block by block, each under the
// Content-MD5 Azure verifies, while it hashes the whole; only when the whole's SHA-256 is checksum does Put Block List
// commit the blocks (If-None-Match: * when ifAbsent), naming the whole's MD5 as the blob's. Blocks never committed are
// discarded by Azure.
func (c *Container) PutStream(ctx context.Context, key string, body io.Reader, size int64, checksum string, ifAbsent bool) (string, error) {
	whole, wholeMD5 := sha256.New(), md5.New()
	var ids []string
	var read int64
	for chunk, err := range store.Chunks(body, blockSize) {
		if err != nil {
			return "", err
		}
		data := chunk.Data
		if len(data) == 0 {
			continue
		}
		// Block IDs share a namespace across all uploads to this blob. Keep the
		// 14-byte width of earlier writers for Azure's equal-length requirement.
		var blockID [14]byte
		rand.Read(blockID[:])
		id := base64.StdEncoding.EncodeToString(blockID[:])
		whole.Write(data)
		wholeMD5.Write(data)
		read += int64(len(data))
		sum := md5.Sum(data) // a transport checksum Azure verifies
		q := url.Values{"comp": {"block"}, "blockid": {id}}
		resp, perr := c.do(ctx, http.MethodPut, c.blobURL(key, q), data, map[string]string{"Content-MD5": base64.StdEncoding.EncodeToString(sum[:])})
		if perr != nil {
			return "", perr
		}
		if resp.StatusCode/100 != 2 {
			err := errorOf("put block of "+key, resp)
			resp.Body.Close()
			return "", err
		}
		resp.Body.Close()
		ids = append(ids, id)
	}
	if read != size {
		return "", fmt.Errorf("put %s: read %d bytes, not %d", key, read, size)
	}
	if got := base64.StdEncoding.EncodeToString(whole.Sum(nil)); got != checksum {
		return "", &store.Error{Op: "put " + key, Status: http.StatusBadRequest, Code: "XAmzContentSHA256Mismatch"}
	}
	var list strings.Builder
	list.WriteString(`<?xml version="1.0" encoding="utf-8"?><BlockList>`)
	for _, id := range ids {
		list.WriteString("<Latest>" + id + "</Latest>")
	}
	list.WriteString("</BlockList>")
	// the blob's MD5, which Azure keeps and lists as a single Put Blob's (the copier recognizes its earlier write by it)
	headers := map[string]string{"Content-Type": "application/xml", "x-ms-blob-content-md5": base64.StdEncoding.EncodeToString(wholeMD5.Sum(nil))}
	if ifAbsent {
		headers["If-None-Match"] = "*"
	}
	resp, err := c.do(ctx, http.MethodPut, c.blobURL(key, url.Values{"comp": {"blocklist"}}), []byte(list.String()), headers)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return "", errorOf("put "+key, resp)
	}
	return resp.Header.Get(HeaderVersionID), nil
}

// Open streams a blob (a version of it).
func (c *Container) Open(ctx context.Context, key, version string) (io.ReadCloser, error) {
	resp, err := c.do(ctx, http.MethodGet, c.blobURL(key, versionQuery(version)), nil, nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		defer resp.Body.Close()
		return nil, errorOf("get "+key, resp)
	}
	return resp.Body, nil
}

// Head reports a blob (a version of it) with its immutability policy and legal hold.
func (c *Container) Head(ctx context.Context, key, version string) (store.Info, error) {
	resp, err := c.do(ctx, http.MethodHead, c.blobURL(key, versionQuery(version)), nil, nil)
	if err != nil {
		return store.Info{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return store.Info{}, &store.Error{Op: "head " + key, Status: resp.StatusCode, Code: resp.Header.Get("x-ms-error-code")}
	}
	return InfoOf(resp.Header), nil
}

// InfoOf reads what Azure's response headers say of a blob: a locked policy is a compliance lock, an unlocked one a
// governance lock.
func InfoOf(h http.Header) store.Info {
	info := store.Info{ETag: h.Get("ETag"), VersionID: h.Get(HeaderVersionID)}
	info.Size, _ = strconv.ParseInt(h.Get("Content-Length"), 10, 64)
	info.LastModified, _ = http.ParseTime(h.Get("Last-Modified"))
	switch strings.ToLower(h.Get("x-ms-immutability-policy-mode")) {
	case "locked":
		info.Lock.Mode = store.Compliance
	case "unlocked":
		info.Lock.Mode = store.Governance
	}
	if until := h.Get("x-ms-immutability-policy-until-date"); until != "" {
		if t, err := http.ParseTime(until); err == nil {
			info.Lock.Until = t.UTC()
		} else if t, err := time.Parse(time.RFC3339, until); err == nil {
			info.Lock.Until = t.UTC()
		}
	}
	info.Lock.LegalHold = strings.EqualFold(h.Get("x-ms-legal-hold"), "true")
	return info
}

type listResult struct {
	XMLName xml.Name `xml:"EnumerationResults"`
	Blobs   struct {
		Blob []struct {
			Name             string `xml:"Name"`
			VersionID        string `xml:"VersionId"`
			IsCurrentVersion *bool  `xml:"IsCurrentVersion"`
			Properties       struct {
				LastModified  string `xml:"Last-Modified"`
				ETag          string `xml:"Etag"`
				ContentLength int64  `xml:"Content-Length"`
				ContentMD5    string `xml:"Content-MD5"`
			} `xml:"Properties"`
		} `xml:"Blob"`
	} `xml:"Blobs"`
	NextMarker string `xml:"NextMarker"`
}

// list pages through a listing of the container.
func (c *Container) list(ctx context.Context, query url.Values, page func(listResult) error) error {
	query.Set("restype", "container")
	query.Set("comp", "list")
	seen := map[string]bool{}
	for {
		resp, err := c.do(ctx, http.MethodGet, c.containerURL(query), nil, nil)
		if err != nil {
			return err
		}
		if resp.StatusCode/100 != 2 {
			err := errorOf("list "+c.cfg.Container, resp)
			resp.Body.Close()
			return err
		}
		body, err := store.ReadResponse(resp, 64<<20)
		resp.Body.Close()
		if err != nil {
			return err
		}
		var result listResult
		if err := xml.Unmarshal(body, &result); err != nil {
			return fmt.Errorf("list %s: no EnumerationResults: %w", c.cfg.Container, err)
		}
		if err := page(result); err != nil {
			return err
		}
		if result.NextMarker == "" {
			return nil
		}
		if seen[result.NextMarker] {
			return fmt.Errorf("list %s: repeated marker", c.cfg.Container)
		}
		seen[result.NextMarker] = true
		query.Set("marker", result.NextMarker)
	}
}

// List returns every blob under prefix.
func (c *Container) List(ctx context.Context, prefix string) ([]store.Object, error) {
	var out []store.Object
	err := c.Walk(ctx, prefix, func(o store.Object) error {
		out = append(out, o)
		return nil
	})
	return out, err
}

// Walk calls each with every blob under prefix, a page at a time, and stops at each's first error.
func (c *Container) Walk(ctx context.Context, prefix string, each func(store.Object) error) error {
	return c.list(ctx, url.Values{"prefix": {prefix}}, func(r listResult) error {
		for _, b := range r.Blobs.Blob {
			modified, _ := http.ParseTime(b.Properties.LastModified)
			sum, _ := base64.StdEncoding.DecodeString(b.Properties.ContentMD5)
			if err := each(store.Object{Key: b.Name, ETag: b.Properties.ETag, MD5: hex.EncodeToString(sum), Size: b.Properties.ContentLength, LastModified: modified.UTC()}); err != nil {
				return err
			}
		}
		return nil
	})
}

// ListVersions returns every version under prefix; Azure keeps no delete markers, so a blob whose current version was
// deleted has versions none of which is the latest.
func (c *Container) ListVersions(ctx context.Context, prefix string) ([]store.Version, error) {
	var out []store.Version
	err := c.list(ctx, url.Values{"prefix": {prefix}, "include": {"versions"}}, func(r listResult) error {
		for _, b := range r.Blobs.Blob {
			modified, _ := http.ParseTime(b.Properties.LastModified)
			latest := b.IsCurrentVersion != nil && *b.IsCurrentVersion
			out = append(out, store.Version{Key: b.Name, VersionID: b.VersionID, Latest: latest, Size: b.Properties.ContentLength, LastModified: modified.UTC()})
		}
		return nil
	})
	return out, err
}
