package gcs_test

import (
	"context"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/gcs"
	"github.com/Yoink-Backup/yoink/internal/store"
	"github.com/Yoink-Backup/yoink/internal/store/storetest"
)

// The real-service run's variables (docs/real-service-ci.md): the project it tests in, the workload identity provider
// that trusts the workflow, the service account the workflow acts as, and the location of the run's buckets.
const (
	envProject        = "YOINK_GCP_PROJECT_ID"
	envProvider       = "YOINK_GCP_WORKLOAD_IDENTITY_PROVIDER"
	envServiceAccount = "YOINK_GCP_SERVICE_ACCOUNT"
	envLocation       = "YOINK_GCS_LOCATION"

	jsonAPI = gcs.DefaultEndpoint + "/storage/v1"
	// a run's buckets are removed once their locks of one day have ended
	staleAfter = 48 * time.Hour
	// an HMAC key a run left behind is removed after this
	staleKey = time.Hour
)

// google is a real-service run's access to the project with the service account's own token: the JSON API for the
// buckets, the HMAC key the driver signs with and what the driver's identities may not do.
type google struct {
	t                                  *testing.T
	project, account, location, bearer string
	names                              map[store.Store]string
	key                                store.Credentials
}

// TestTheRealService runs the driver's proofs against Google Cloud Storage, signed in with the workflow's federated
// identity and no stored key: the conformance suite on a bucket with object retention, whose writes each lock for a
// day, the refusals of a delete and of a shortened lock, the copier's streamed copy and a log bucket's removals. The
// driver signs with an HMAC key that the run creates for the service account and removes at its end. Each run creates
// its buckets; the locked ones are removed by a later run once their locks have ended.
func TestTheRealService(t *testing.T) {
	env := storetest.RealService(t, envProject, envProvider, envServiceAccount, envLocation)
	g := &google{t: t, project: env[envProject], account: env[envServiceAccount], location: env[envLocation],
		names: map[store.Store]string{}}
	g.bearer = g.token(env[envProvider])
	g.sweep()
	g.hmacKey()

	run := storetest.RunName(time.Now())
	points, copies, logs := g.bucket(run, true), g.bucket(run+"-copies", true), g.bucket(run+"-logs", false)
	t.Cleanup(func() {
		g.remove(run + "-logs")
		for _, name := range []string{run, run + "-copies"} {
			if err := g.call(http.MethodDelete, "/b/"+name, nil, nil); err != nil {
				t.Logf("%s stays until its locks end, for a later run to remove: %v", name, err)
			}
		}
	})
	g.ready(points)

	storetest.Run(t, storetest.Backend{Store: points, HTTP: http.DefaultClient, LockDays: 1, Versions: true})
	t.Run("refusals", func(t *testing.T) {
		storetest.RunRefusals(t, storetest.Refusals{Locked: points, Unlocked: logs, LockDays: 1,
			DeleteVersion: g.deleteVersion, Retain: func(ctx context.Context, key, version string, until time.Time) error {
				return g.retain(ctx, points, key, version, until)
			}})
	})
	t.Run("streamed copy", func(t *testing.T) { storetest.RunStreamedCopy(t, points, copies, 1) })
	t.Run("removals", func(t *testing.T) { storetest.RunRemover(t, logs) })
}

// token exchanges the workflow's ID token for a federated token (Security Token Service) and that for the service
// account's access token, of an hour.
func (g *google) token(provider string) string {
	g.t.Helper()
	ctx := context.Background()
	audience := "//iam.googleapis.com/" + provider
	var federated struct {
		Token string `json:"access_token"`
	}
	if _, err := storetest.Call(ctx, http.MethodPost, "https://sts.googleapis.com/v1/token", "", nil, map[string]string{
		"grantType":          "urn:ietf:params:oauth:grant-type:token-exchange",
		"audience":           audience,
		"scope":              "https://www.googleapis.com/auth/cloud-platform",
		"requestedTokenType": "urn:ietf:params:oauth:token-type:access_token",
		"subjectTokenType":   "urn:ietf:params:oauth:token-type:jwt",
		"subjectToken":       storetest.GitHubIDToken(g.t, audience),
	}, &federated); err != nil {
		g.t.Fatalf("the federated token: %v", err)
	}
	var account struct {
		Token string `json:"accessToken"`
	}
	if _, err := storetest.Call(ctx, http.MethodPost, "https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/"+
		url.PathEscape(g.account)+":generateAccessToken", federated.Token, nil, map[string]any{
		"scope": []string{"https://www.googleapis.com/auth/cloud-platform"}, "lifetime": "3600s",
	}, &account); err != nil {
		g.t.Fatalf("the service account's token: %v", err)
	}
	return account.Token
}

func (g *google) call(method, path string, in, out any) error {
	_, err := storetest.Call(context.Background(), method, jsonAPI+path, g.bearer, nil, in, out)
	return err
}

// hmacKey creates the HMAC key of the service account that the run's stores sign with, deactivated and removed at the
// run's end.
func (g *google) hmacKey() {
	g.t.Helper()
	var created struct {
		Secret   string `json:"secret"`
		Metadata struct {
			AccessID string `json:"accessId"`
		} `json:"metadata"`
	}
	if err := g.call(http.MethodPost, "/projects/"+g.project+"/hmacKeys?serviceAccountEmail="+url.QueryEscape(g.account), nil, &created); err != nil {
		g.t.Fatal(err)
	}
	g.key = store.Credentials{AccessKey: created.Metadata.AccessID, SecretKey: created.Secret}
	g.t.Cleanup(func() { g.removeKey(created.Metadata.AccessID) })
}

func (g *google) removeKey(id string) {
	path := "/projects/" + g.project + "/hmacKeys/" + url.PathEscape(id)
	if err := g.call(http.MethodPut, path, map[string]string{"state": "INACTIVE"}, nil); err != nil {
		g.t.Logf("deactivating the HMAC key %s: %v", id, err)
	}
	if err := g.call(http.MethodDelete, path, nil, nil); err != nil {
		g.t.Logf("removing the HMAC key %s: %v", id, err)
	}
}

// bucket creates a bucket of the run with Object Versioning and returns the driver's store of it: with object retention
// when locked, its writes locked for a day; without, a bucket whose objects the driver removes.
func (g *google) bucket(name string, locked bool) store.Store {
	g.t.Helper()
	query := "?project=" + url.QueryEscape(g.project)
	spec := map[string]any{"name": name, "location": g.location,
		"iamConfiguration": map[string]any{"uniformBucketLevelAccess": map[string]any{"enabled": true}}}
	spec["versioning"] = map[string]any{"enabled": true}
	days := 0
	if locked {
		query += "&enableObjectRetention=true"
		days = 1
	}
	if err := g.call(http.MethodPost, "/b"+query, spec, nil); err != nil {
		g.t.Fatal(err)
	}
	b, err := gcs.New(gcs.Config{Bucket: name, Days: days, Key: g.key})
	if err != nil {
		g.t.Fatal(err)
	}
	g.names[b] = name
	return b
}

// ready waits until the new HMAC key signs: a while after its creation, the service may still refuse it.
func (g *google) ready(s store.Store) {
	g.t.Helper()
	for deadline := time.Now().Add(2 * time.Minute); ; time.Sleep(5 * time.Second) {
		_, err := s.Head(context.Background(), "absent", "")
		if store.StatusOf(err) == http.StatusNotFound {
			return
		}
		if time.Now().After(deadline) {
			g.t.Fatalf("the HMAC key does not sign: %v", err)
		}
	}
}

func (g *google) object(bucket, key string, version string) string {
	return "/b/" + bucket + "/o/" + url.PathEscape(key) + "?generation=" + url.QueryEscape(version)
}

func (g *google) deleteVersion(_ context.Context, s store.Store, key, version string) error {
	return g.call(http.MethodDelete, g.object(g.names[s], key, version), nil, nil)
}

// retain sets a generation's retention, locked (compliance), until.
func (g *google) retain(_ context.Context, s store.Store, key, version string, until time.Time) error {
	return g.call(http.MethodPatch, g.object(g.names[s], key, version), map[string]any{
		"retention": map[string]string{"mode": "Locked", "retainUntilTime": until.UTC().Format(time.RFC3339)},
	}, nil)
}

// remove deletes a bucket whose locks have ended, after every generation of its objects.
func (g *google) remove(name string) {
	for token := ""; ; {
		var listed struct {
			Items []struct {
				Name       string `json:"name"`
				Generation string `json:"generation"`
			} `json:"items"`
			Next string `json:"nextPageToken"`
		}
		if err := g.call(http.MethodGet, "/b/"+name+"/o?versions=true&pageToken="+url.QueryEscape(token), nil, &listed); err != nil {
			g.t.Logf("listing %s: %v", name, err)
			break
		}
		for _, o := range listed.Items {
			_ = g.call(http.MethodDelete, g.object(name, o.Name, o.Generation), nil, nil)
		}
		if token = listed.Next; token == "" {
			break
		}
	}
	if err := g.call(http.MethodDelete, "/b/"+name, nil, nil); err != nil {
		g.t.Logf("%s stays: %v", name, err)
	}
}

// sweep removes the buckets of earlier runs whose locks have ended and the HMAC keys runs left behind.
func (g *google) sweep() {
	var buckets struct {
		Items []struct {
			Name string `json:"name"`
		} `json:"items"`
	}
	if err := g.call(http.MethodGet, "/b?project="+url.QueryEscape(g.project)+"&prefix="+storetest.RunPrefix, nil, &buckets); err != nil {
		g.t.Fatal(err)
	}
	for _, b := range buckets.Items {
		if at, ok := storetest.StartOf(b.Name); ok && time.Since(at) > staleAfter {
			g.remove(b.Name)
		}
	}
	var keys struct {
		Items []struct {
			AccessID string    `json:"accessId"`
			Created  time.Time `json:"timeCreated"`
		} `json:"items"`
	}
	if err := g.call(http.MethodGet, "/projects/"+g.project+"/hmacKeys?serviceAccountEmail="+url.QueryEscape(g.account), nil, &keys); err != nil {
		g.t.Fatal(err)
	}
	for _, k := range keys.Items {
		if time.Since(k.Created) > staleKey {
			g.removeKey(k.AccessID)
		}
	}
}
