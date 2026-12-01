package storetest

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/store"
)

// RealServices is the environment variable that turns on the drivers' runs against the real services (the
// real-services workflow). Each run needs its cloud's variables besides and skips, naming them, without.
const RealServices = "YOINK_REAL_SERVICES"

// RunPrefix begins the name of every bucket and container a real-service run creates, and of no other.
const RunPrefix = "yoink-ci-"

const runTime = "20060102t150405"

// RealService returns the named environment variables of a real-service run, or skips the test with what is missing.
func RealService(t *testing.T, names ...string) map[string]string {
	t.Helper()
	if os.Getenv(RealServices) != "1" {
		t.Skipf("set %s=1 and %s to run the driver against the real service", RealServices, strings.Join(names, ", "))
	}
	out := map[string]string{}
	var missing []string
	for _, name := range names {
		if out[name] = os.Getenv(name); out[name] == "" {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		t.Skipf("the real service is not configured: %s unset (docs/real-service-ci.md)", strings.Join(missing, ", "))
	}
	return out
}

// GitHubIDToken asks the GitHub Actions job for an OIDC ID token for audience: the federated credential a cloud
// exchanges for short-lived tokens of its own, so that a run holds no stored key. The job needs `id-token: write`, and
// the token lasts minutes: exchange it at once.
func GitHubIDToken(t *testing.T, audience string) string {
	t.Helper()
	endpoint, bearer := os.Getenv("ACTIONS_ID_TOKEN_REQUEST_URL"), os.Getenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN")
	if endpoint == "" || bearer == "" {
		t.Fatal("no GitHub Actions ID token: the job needs the permission id-token: write")
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("audience", audience)
	u.RawQuery = q.Encode()
	var answer struct {
		Value string `json:"value"`
	}
	if _, err := Call(context.Background(), http.MethodGet, u.String(), bearer, nil, nil, &answer); err != nil || answer.Value == "" {
		t.Fatalf("the GitHub Actions ID token: %v", err)
	}
	return answer.Value
}

// RunName names a bucket or container of a run that starts at now: RunPrefix, the start in UTC and random letters,
// valid as an Azure container's name and as a Google Cloud Storage bucket's.
func RunName(now time.Time) string {
	b := make([]byte, 3)
	_, _ = rand.Read(b)
	return RunPrefix + now.UTC().Format(runTime) + "-" + hex.EncodeToString(b)
}

// StartOf reads a run's start from the name of a bucket or container it created, or of one named after it
// (<run>-<purpose>); false for any other name.
func StartOf(name string) (time.Time, bool) {
	rest, ok := strings.CutPrefix(name, RunPrefix)
	if !ok || len(rest) < len(runTime) {
		return time.Time{}, false
	}
	at, err := time.Parse(runTime, rest[:len(runTime)])
	return at, err == nil
}

// Call sends a request with a bearer token and in, unless nil, as JSON, and decodes a JSON answer into out, unless
// nil. It returns the answer's status, and an error for a status other than 2xx, with the start of the answer.
func Call(ctx context.Context, method, rawURL, bearer string, headers map[string]string, in, out any) (int, error) {
	var body io.Reader
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return 0, err
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, body)
	if err != nil {
		return 0, err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return Answer(http.DefaultClient.Do(req))(out)
}

// Form posts a form, a token request's, and decodes its JSON answer into out.
func Form(ctx context.Context, rawURL string, form url.Values, out any) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rawURL, strings.NewReader(form.Encode()))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return Answer(http.DefaultClient.Do(req))(out)
}

// Answer reads a response: its status, and its JSON body into out, unless nil; an error for a status other than 2xx.
func Answer(resp *http.Response, err error) func(out any) (int, error) {
	return func(out any) (int, error) {
		if err != nil {
			return 0, err
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		if err != nil {
			return resp.StatusCode, err
		}
		if resp.StatusCode/100 != 2 {
			return resp.StatusCode, fmt.Errorf("%s %s: %d %.400s", resp.Request.Method, resp.Request.URL.Path, resp.StatusCode, data)
		}
		if out != nil && len(data) > 0 {
			if err := json.Unmarshal(data, out); err != nil {
				return resp.StatusCode, fmt.Errorf("%s %s: %w", resp.Request.Method, resp.Request.URL.Path, err)
			}
		}
		return resp.StatusCode, nil
	}
}

// Refusals are what a real-service run needs to prove that a locked version can neither be deleted nor have its lock
// shortened, by an identity that has the rights to do both: the service's lock refuses it, not a missing right. The
// functions act with that identity, outside the driver, whose identities hold neither right.
type Refusals struct {
	// Locked is the store of a bucket that locks each object for LockDays from its write; Unlocked one that locks none
	// and keeps earlier versions.
	Locked, Unlocked store.Store
	LockDays         int
	// DeleteVersion deletes one version of an object of the store.
	DeleteVersion func(ctx context.Context, s store.Store, key, version string) error
	// Retain sets an object's version's compliance lock to until.
	Retain func(ctx context.Context, key, version string, until time.Time) error
}

// RunRefusals proves the lock: the identity extends a lock and deletes an earlier version of an unlocked object, so it
// holds both rights, and yet the service refuses to shorten the locked version's lock or to delete it, also once the
// object itself was deleted (where the service keeps the version as an earlier one).
func RunRefusals(t *testing.T, r Refusals) {
	ctx := context.Background()
	key := "refusals/kept"
	version, err := r.Locked.Put(ctx, key, []byte("kept until its lock ends"), true)
	if err != nil {
		t.Fatal(err)
	}
	info := CheckLock(t, r.Locked, key, version, r.LockDays)

	extended := info.Lock.Until.Add(time.Hour).Truncate(time.Second)
	t.Run("the identity may extend a lock", func(t *testing.T) {
		if err := r.Retain(ctx, key, version, extended); err != nil {
			t.Fatalf("extending the lock: %v", err)
		}
		if got, _ := r.Locked.Head(ctx, key, version); got.Lock.Mode != store.Compliance || got.Lock.Until.Before(extended.Add(-time.Second)) {
			t.Fatalf("the extended lock reads %+v, want until %s", got.Lock, extended)
		}
	})

	t.Run("a lock cannot be shortened", func(t *testing.T) {
		if err := r.Retain(ctx, key, version, time.Now().Add(time.Hour)); err == nil {
			t.Fatal("a compliance lock was shortened")
		}
		if got, _ := r.Locked.Head(ctx, key, version); got.Lock.Mode != store.Compliance || got.Lock.Until.Before(extended.Add(-time.Second)) {
			t.Fatalf("the lock reads %+v after a refused shortening, want until %s", got.Lock, extended)
		}
	})

	t.Run("the identity may delete a version", func(t *testing.T) {
		earlier, err := r.Unlocked.Put(ctx, "refusals/removable", []byte("removable"), false)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.Unlocked.Put(ctx, "refusals/removable", []byte("its successor"), false); err != nil {
			t.Fatal(err)
		}
		if err := r.DeleteVersion(ctx, r.Unlocked, "refusals/removable", earlier); err != nil {
			t.Fatalf("an unlocked version: %v", err)
		}
		if _, err := r.Unlocked.Head(ctx, "refusals/removable", earlier); store.StatusOf(err) != http.StatusNotFound {
			t.Fatalf("a deleted version: %v", err)
		}
	})

	t.Run("a locked version cannot be deleted", func(t *testing.T) {
		if err := r.DeleteVersion(ctx, r.Locked, key, version); err == nil {
			t.Fatal("a locked version was deleted")
		}
		// the service may refuse to delete the object too, or keep its version as an earlier one
		if remover, ok := r.Locked.(store.Remover); ok {
			_ = remover.Delete(ctx, key)
		}
		if err := r.DeleteVersion(ctx, r.Locked, key, version); err == nil {
			t.Fatal("a locked version was deleted once its object was")
		}
		if got, err := r.Locked.Get(ctx, key, version, "", 1<<10); err != nil || string(got) != "kept until its lock ends" {
			t.Fatalf("the locked version reads %q, %v", got, err)
		}
	})
}

// RunStreamedCopy copies an object of several blocks or chunks from src to dst as the copier does (store.OpenSummed,
// then the destination's PutStream), and proves that it lands whole, locked for days, and once.
func RunStreamedCopy(t *testing.T, src, dst store.Store, days int) {
	ctx := context.Background()
	body := bytes.Repeat([]byte("a copied part "), 1_500_000) // 21 MB: several Azure blocks and Google chunks
	sum := store.Checksum(body)
	if _, err := src.PutStream(ctx, "copied/whole", bytes.NewReader(body), int64(len(body)), sum, true); err != nil {
		t.Fatal(err)
	}
	copyOnce := func() error {
		r, size, checksum, err := store.OpenSummed(ctx, src, "copied/whole")
		if err != nil {
			return err
		}
		defer r.Close()
		if size != int64(len(body)) || checksum != sum {
			t.Fatalf("the source opens with size %d and checksum %q", size, checksum)
		}
		_, err = dst.PutStream(ctx, "copied/whole", r, size, checksum, true)
		return err
	}
	if err := copyOnce(); err != nil {
		t.Fatal(err)
	}
	got, err := dst.Get(ctx, "copied/whole", "", "", 32<<20)
	if err != nil || !bytes.Equal(got, body) {
		t.Fatalf("the copy reads %d bytes, %v", len(got), err)
	}
	CheckLock(t, dst, "copied/whole", "", days)
	objects, _ := dst.List(ctx, "copied/")
	m := md5.Sum(body)
	if len(objects) != 1 || objects[0].MD5 != hex.EncodeToString(m[:]) {
		t.Fatalf("the copy lists as %+v", objects)
	}
	if err := copyOnce(); store.StatusOf(err) != http.StatusPreconditionFailed {
		t.Fatalf("a second copy: %v, want 412", err)
	}
}
