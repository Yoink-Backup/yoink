package azblob_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/Yoink-Backup/yoink/internal/azblob"
	"github.com/Yoink-Backup/yoink/internal/store"
	"github.com/Yoink-Backup/yoink/internal/store/storetest"
)

// Azurite is Azure's own emulator of Blob Storage. It keeps no versions and enforces no immutability policy, so the
// suite skips the checks of both against it.
var azurite = storetest.Emulator{
	Image: "mcr.microsoft.com/azure-storage/azurite@sha256:647c63a91102a9d8e8000aab803436e1fc85fbb285e7ce830a82ee5d6661cf37", // 3.35.0
	Port:  "10000",
	Args:  []string{"azurite-blob", "--blobHost", "0.0.0.0", "--skipApiVersionCheck", "--disableProductStyleUrl"},
}

// devAccount is the emulator's account, whose key each test makes afresh and hands the emulator (AZURITE_ACCOUNTS).
const devAccount = "yoinklab"

// accountKey is a random account key, base64, as Azure's.
func accountKey(t *testing.T) string {
	t.Helper()
	b := make([]byte, 64)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(b)
}

// withAccount is the emulator serving only devAccount with key.
func withAccount(e storetest.Emulator, key string) storetest.Emulator {
	e.Env = map[string]string{"AZURITE_ACCOUNTS": devAccount + ":" + key}
	return e
}

func TestAContainerIsAStoreWithAnAccountKey(t *testing.T) {
	devKey := accountKey(t)
	base := storetest.Start(t, withAccount(azurite, devKey))
	storetest.WaitReady(t, http.DefaultClient, base+"/"+devAccount)
	c, err := azblob.New(azblob.Config{Endpoint: base + "/" + devAccount, Container: "repository", AccountKey: true,
		Key: store.Credentials{AccessKey: devAccount, SecretKey: devKey}})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Create(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Run("overlapping streams", func(t *testing.T) {
		client := &http.Client{Transport: beforeBlockCommit(func() {
			// A second writer stages different bytes, then abandons the upload before commit.
			_, err := c.PutStream(t.Context(), "overlap", strings.NewReader("later"), 5, store.Checksum([]byte("other")), true)
			if store.StatusOf(err) != http.StatusBadRequest {
				t.Fatalf("abandoned upload returned %v, want checksum mismatch", err)
			}
		})}
		first, err := azblob.New(azblob.Config{Endpoint: base + "/" + devAccount, Container: "repository", AccountKey: true,
			HTTP: client, Key: store.Credentials{AccessKey: devAccount, SecretKey: devKey}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := first.PutStream(t.Context(), "overlap", strings.NewReader("first"), 5, store.Checksum([]byte("first")), true); err != nil {
			t.Fatal(err)
		}
		got, err := c.Get(t.Context(), "overlap", "", "", 5)
		if err != nil || string(got) != "first" {
			t.Fatalf("committed body %q, error %v, want first writer's bytes", got, err)
		}
	})
	storetest.Run(t, storetest.Backend{Store: c, HTTP: http.DefaultClient})
	logs, err := azblob.New(azblob.Config{Endpoint: base + "/" + devAccount, Container: "logs", AccountKey: true,
		Key: store.Credentials{AccessKey: devAccount, SecretKey: devKey}})
	if err != nil {
		t.Fatal(err)
	}
	if err := logs.Create(context.Background()); err != nil {
		t.Fatal(err)
	}
	storetest.RunRemover(t, logs)
}

// TestAContainerIsAStoreWithAClientIdentity signs with a client identity: a bearer token from the identity's token
// endpoint (a stand-in here, whose token the emulator's basic OAuth mode reads without checking a signature) and user
// delegation SAS. The emulator takes OAuth only over HTTPS, with a certificate the test makes.
func TestAContainerIsAStoreWithAClientIdentity(t *testing.T) {
	dir, pool := certificate(t)
	e := withAccount(azurite, accountKey(t))
	e.Mount = dir
	e.Args = append(slices.Clone(e.Args), "--oauth", "basic", "--cert", "/yoink/cert.pem", "--key", "/yoink/key.pem")
	base := strings.Replace(storetest.Start(t, e), "http://", "https://", 1)
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}}}
	storetest.WaitReady(t, client, base+"/"+devAccount)

	var form url.Values
	authority := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		form = r.PostForm
		if r.URL.Path != "/tenant-a/oauth2/v2.0/token" || form.Get("client_secret") != "s3cret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": fakeToken("tenant-a"), "expires_in": 3600})
	}))
	defer authority.Close()

	c, err := azblob.New(azblob.Config{Endpoint: base + "/" + devAccount, Container: "repository", Authority: authority.URL,
		HTTP: client, Key: store.Credentials{Tenant: "tenant-a", Client: "client-a", ClientSecret: "s3cret"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Create(context.Background()); err != nil {
		t.Fatal(err)
	}
	storetest.Run(t, storetest.Backend{Store: c, HTTP: client})
	if form.Get("scope") != "https://storage.azure.com/.default" || form.Get("client_id") != "client-a" {
		t.Fatalf("the token was asked for with %v", form)
	}
	g, err := c.GrantGet("read", "", time.Hour)
	if err != nil || !strings.Contains(g.URL, "skoid=") {
		t.Fatalf("a client identity's grant is no user delegation SAS: %v %v", g.URL, err)
	}
}

func TestAnAccountKeyNeedsTheStoresConsent(t *testing.T) {
	_, err := azblob.New(azblob.Config{Endpoint: "https://" + devAccount + ".blob.core.windows.net", Container: "c",
		Key: store.Credentials{AccessKey: devAccount, SecretKey: accountKey(t)}})
	if err == nil || !strings.Contains(err.Error(), "whole storage account") {
		t.Fatalf("an account key the store does not allow: %v", err)
	}
}

func TestInfoReadsTheImmutabilityPolicy(t *testing.T) {
	h := http.Header{}
	h.Set("x-ms-immutability-policy-mode", "locked")
	h.Set("x-ms-immutability-policy-until-date", "Thu, 24 Dec 2026 04:00:00 GMT")
	h.Set("x-ms-legal-hold", "false")
	h.Set("x-ms-version-id", "2026-11-24T04:00:00.0000000Z")
	info := azblob.InfoOf(h)
	want := time.Date(2026, 12, 24, 4, 0, 0, 0, time.UTC)
	if info.Lock.Mode != store.Compliance || !info.Lock.Until.Equal(want) || info.Lock.LegalHold || info.VersionID == "" {
		t.Fatalf("%+v", info)
	}
	h.Set("x-ms-immutability-policy-mode", "unlocked")
	h.Set("x-ms-legal-hold", "true")
	if info := azblob.InfoOf(h); info.Lock.Mode != store.Governance || !info.Lock.LegalHold {
		t.Fatalf("%+v", info)
	}
}

// fakeToken is an unsigned token of the shape Entra ID issues for the storage service.
func fakeToken(tenant string) string {
	enc := func(v any) string { b, _ := json.Marshal(v); return base64.RawURLEncoding.EncodeToString(b) }
	now := time.Now().Unix()
	return enc(map[string]any{"alg": "RS256", "typ": "JWT"}) + "." + enc(map[string]any{
		"aud": "https://storage.azure.com", "iss": "https://sts.windows.net/" + tenant + "/", "tid": tenant, // public-tree: fixture
		"oid": "00000000-0000-0000-0000-00000000000a", "iat": now - 60, "nbf": now - 60, "exp": now + 3600,
	}) + ".c2lnbmF0dXJl"
}

// certificate writes a self-signed certificate of 127.0.0.1 into a directory the emulator mounts and returns its pool.
func certificate(t *testing.T) (string, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "127.0.0.1"},
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, _ := x509.MarshalPKCS8PrivateKey(key)
	dir := t.TempDir()
	_ = os.Chmod(dir, 0o755)
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if err := os.WriteFile(filepath.Join(dir, "cert.pem"), certPEM, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "key.pem"), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o644); err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(certPEM)
	return dir, pool
}

func TestStreamFailsWhenSourceEndsUnexpectedly(t *testing.T) {
	committed := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("comp") == "blocklist" {
			committed <- struct{}{}
		}
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()
	c, err := azblob.New(azblob.Config{Endpoint: srv.URL + "/" + devAccount, Container: "repository", AccountKey: true, Key: store.Credentials{AccessKey: devAccount, SecretKey: accountKey(t)}})
	if err != nil {
		t.Fatal(err)
	}
	src := io.MultiReader(strings.NewReader("part"), iotest.ErrReader(io.ErrUnexpectedEOF))
	_, err = c.PutStream(t.Context(), "copy", src, 4, store.Checksum([]byte("part")), true)
	if !errors.Is(err, io.ErrUnexpectedEOF) || len(committed) != 0 {
		t.Fatalf("upload after unexpected EOF: %v, want the source error and no commit", err)
	}
}

// beforeBlockCommit runs the other writer after staging and just before committing the first writer's blocks.
type beforeBlockCommit func()

func (f beforeBlockCommit) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Query().Get("comp") == "blocklist" {
		f()
	}
	return http.DefaultTransport.RoundTrip(r)
}
