package backend_test

import (
	"flag"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/backend"
	"github.com/Yoink-Backup/yoink/internal/store"
)

func TestEveryDriverMeetsThePlatformsRequirements(t *testing.T) {
	for _, d := range backend.Drivers {
		caps, ok := backend.Capabilities(d)
		if !ok || caps.Driver != d {
			t.Fatalf("%s: %+v", d, caps)
		}
		if missing := caps.Missing(store.Compliance); len(missing) > 0 {
			t.Errorf("%s lacks %v", d, missing)
		}
	}
	if _, ok := backend.Capabilities("nfs"); ok {
		t.Error("an unknown driver has capabilities")
	}
}

func TestCheckRefusesWhatADriverCannotUse(t *testing.T) {
	for name, s := range map[string]backend.Spec{
		"unknown driver": {Driver: "nfs", Endpoint: "https://x.example.com", Bucket: "b"},
		"no bucket":      {Driver: "s3", Endpoint: "https://s3.example.com", Region: "r"},
		"plain http":     {Driver: "azureBlob", Endpoint: "http://account.example.com", Bucket: "b"},
		"s3 sans region": {Driver: "s3", Endpoint: "https://s3.example.com", Bucket: "b"},
	} {
		if err := backend.Check(s); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	for name, s := range map[string]backend.Spec{
		"s3":    {Driver: "s3", Endpoint: "https://s3.example.com", Region: "r", Bucket: "b"},
		"azure": {Driver: "azureBlob", Endpoint: "https://account.blob.example.com", Bucket: "c"},
		"gcs":   {Driver: "gcs", Endpoint: "https://storage.example.com", Bucket: "b", Days: 30},
	} {
		if err := backend.Check(s); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A command that reaches its stores as --bucket <region>/<bucket> names each region's endpoint with --region-endpoint and,
// for a region of another backend than S3, its driver with --driver: every driver is reached alike.
func TestRegionFlagsOpenEveryDriver(t *testing.T) {
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	regions := backend.RegionFlags(fs)
	if err := fs.Parse([]string{
		"--region-endpoint", "region-a=https://s3.region-a.example.com", "--s3-path-style",
		"--region-endpoint", "region-b=https://account-b.blob.example.com", "--driver", "region-b=azureBlob", "--account-key", "region-b",
		"--region-endpoint", "region-c=https://storage.example.com", "--driver", "region-c=gcs",
	}); err != nil {
		t.Fatal(err)
	}
	r, err := regions()
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Require("region-a", "region-b", "region-c"); err != nil {
		t.Fatal(err)
	}
	if err := r.Require("region-d"); err == nil {
		t.Error("a region without an endpoint was accepted")
	}
	want := map[string]backend.Spec{
		"region-a": {Driver: "s3", Endpoint: "https://s3.region-a.example.com", Region: "region-a", PathStyle: true, Bucket: "b"},
		"region-b": {Driver: "azureBlob", Endpoint: "https://account-b.blob.example.com", Region: "region-b", Bucket: "b", AccountKey: true},
		"region-c": {Driver: "gcs", Endpoint: "https://storage.example.com", Region: "region-c", Bucket: "b"},
	}
	for region, w := range want {
		got := r.Spec(region, "b")
		if got != w {
			t.Errorf("%s: %+v, not %+v", region, got, w)
		}
		if err := backend.Check(got); err != nil {
			t.Errorf("%s: %v", region, err)
		}
	}
	for _, bad := range [][]string{
		{"--region-endpoint", "r=https://x.example.com", "--driver", "r=nfs"},
		{"--region-endpoint", "r=https://x.example.com", "--driver", "r=gcs", "--driver", "r=gcs"},
		{"--region-endpoint", "r=https://x.example.com", "--driver", "q=gcs"},
		{"--region-endpoint", "r=https://x.example.com", "--account-key", "r"},
		{"--region-endpoint", "r=https://x.example.com", "--driver", "r=gcs", "--account-key", "r"},
	} {
		fs := flag.NewFlagSet("t", flag.ContinueOnError)
		regions := backend.RegionFlags(fs)
		if err := fs.Parse(bad); err != nil {
			continue
		}
		if _, err := regions(); err == nil {
			t.Errorf("%v: accepted", bad)
		}
	}
}

// A key comes from the environment as every driver takes it: a key of two parts from the standard variables of S3
// clients, or an Entra ID client identity from the standard variables of Azure's clients.
func TestEnvCredentialsReadsAKeyOrAClientIdentity(t *testing.T) {
	env := func(vars map[string]string) func(string) string { return func(k string) string { return vars[k] } }
	c, ok, err := backend.EnvCredentials(env(map[string]string{"AWS_ACCESS_KEY_ID": "a", "AWS_SECRET_ACCESS_KEY": "s"}))
	if err != nil || !ok || c != (store.Credentials{AccessKey: "a", SecretKey: "s"}) {
		t.Fatalf("%v %v %v", c, ok, err)
	}
	c, ok, err = backend.EnvCredentials(env(map[string]string{"AZURE_TENANT_ID": "t", "AZURE_CLIENT_ID": "c", "AZURE_CLIENT_SECRET": "x"}))
	if err != nil || !ok || c != (store.Credentials{Tenant: "t", Client: "c", ClientSecret: "x"}) {
		t.Fatalf("%v %v %v", c, ok, err)
	}
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("federated\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, ok, err = backend.EnvCredentials(env(map[string]string{"AZURE_TENANT_ID": "t", "AZURE_CLIENT_ID": "c", "AZURE_FEDERATED_TOKEN_FILE": token}))
	if err != nil || !ok || c != (store.Credentials{Tenant: "t", Client: "c", FederatedToken: "federated"}) {
		t.Fatalf("%v %v %v", c, ok, err)
	}
	if _, ok, err := backend.EnvCredentials(env(nil)); ok || err != nil {
		t.Fatalf("an empty environment: %v %v", ok, err)
	}
	for _, bad := range []map[string]string{
		{"AZURE_CLIENT_ID": "c", "AZURE_CLIENT_SECRET": "x"},
		{"AZURE_TENANT_ID": "t", "AZURE_CLIENT_ID": "c"},
		{"AZURE_TENANT_ID": "t", "AZURE_CLIENT_ID": "c", "AZURE_CLIENT_SECRET": "x", "AZURE_FEDERATED_TOKEN_FILE": token},
		{"AZURE_TENANT_ID": "t", "AZURE_CLIENT_ID": "c", "AZURE_FEDERATED_TOKEN_FILE": token + ".missing"},
	} {
		if _, _, err := backend.EnvCredentials(env(bad)); err == nil {
			t.Errorf("%v: accepted", bad)
		}
	}
}

// Open hands every driver the HTTP client a Spec names, so a caller can refuse redirects whichever backend it reaches.
func TestOpenUsesTheSpecsHTTPClientForEveryDriver(t *testing.T) {
	var seen atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "no", http.StatusForbidden)
	}))
	defer srv.Close()
	client := &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
		seen.Add(1)
		return http.DefaultTransport.RoundTrip(r)
	})}
	for _, s := range []backend.Spec{
		{Driver: "s3", Endpoint: srv.URL, Region: "r", PathStyle: true, Bucket: "b"},
		{Driver: "azureBlob", Endpoint: srv.URL + "/account", Bucket: "c", AccountKey: true},
		{Driver: "gcs", Endpoint: srv.URL, Bucket: "b"},
	} {
		s.HTTP = client
		st, err := backend.Open(s, store.Credentials{AccessKey: "account", SecretKey: "a2V5"})
		if err != nil {
			t.Fatalf("%s: %v", s.Driver, err)
		}
		before := seen.Load()
		_, _ = st.List(t.Context(), "")
		if seen.Load() == before {
			t.Errorf("%s did not use the Spec's HTTP client", s.Driver)
		}
	}
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A store written into on a driver that locks each write itself (gcs) takes its region's days; no other driver does.
func TestWriteSpecTakesTheLockDaysOfAGoogleCloudStorageRegionOnly(t *testing.T) {
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	regions := backend.RegionFlags(fs)
	if err := fs.Parse([]string{"--region-endpoint", "a=https://s3.example.com", "--region-endpoint", "c=https://storage.example.com", "--driver", "c=gcs"}); err != nil {
		t.Fatal(err)
	}
	r, err := regions()
	if err != nil {
		t.Fatal(err)
	}
	days, err := backend.LockDays([]string{"c=30"})
	if err != nil {
		t.Fatal(err)
	}
	if s, err := r.WriteSpec("c", "b", days); err != nil || s.Days != 30 || s.Driver != "gcs" {
		t.Fatalf("%+v %v", s, err)
	}
	if s, err := r.WriteSpec("a", "b", days); err != nil || s.Days != 0 {
		t.Fatalf("%+v %v", s, err)
	}
	if _, err := r.WriteSpec("c", "b", nil); err == nil {
		t.Error("a gcs store without its days was accepted")
	}
	if _, err := r.WriteSpec("a", "b", map[string]int{"a": 30}); err == nil {
		t.Error("an s3 store with days was accepted")
	}
	for _, bad := range [][]string{{"c"}, {"c=0"}, {"c=x"}, {"=3"}, {"c=3", "c=4"}} {
		if _, err := backend.LockDays(bad); err == nil {
			t.Errorf("%v: accepted", bad)
		}
	}
}
