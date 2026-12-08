package offline

import (
	"io"
	"os"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/backend"
	"github.com/Yoink-Backup/yoink/internal/s3"
	"github.com/Yoink-Backup/yoink/internal/store"
)

func TestRecoveryBucketAddressing(t *testing.T) {
	s := storeFile{Version: 1, Endpoint: "https://s3.example:9443", Region: "west-1", Bucket: "recovery-data", Addressing: "virtualHosted", CredentialProfile: "DR_B"}
	if got, err := s.bucketURL(); err != nil || got != "https://recovery-data.s3.example:9443" {
		t.Fatalf("got %q: %v", got, err)
	}
	s.Addressing = "path"
	if got, err := s.bucketURL(); err != nil || got != "https://s3.example:9443/recovery-data" {
		t.Fatalf("got %q: %v", got, err)
	}
	for _, invalid := range []string{"../escape", "a/b", "a@host", "a..b", "127.0.0.1"} {
		s.Bucket = invalid
		if _, err := s.bucketURL(); err == nil {
			t.Fatalf("accepted bucket %q", invalid)
		}
	}
}

// A store profile, as a signed inventory site carries one, may name its objects repository on the same endpoint, where a
// run's referenced objects lie: its site then reads that bucket's own URL with the profile's credentials, and a site
// without one names the field it lacks.
func TestAStoreProfileNamesItsObjectsRepository(t *testing.T) {
	path := t.TempDir() + "/store.json"
	write := func(objects string) {
		t.Helper()
		data := `{"version":1,"endpoint":"https://s3.example","region":"west-1","bucket":"recovery-data","addressing":"path","credentialProfile":"DR"` + objects + `}`
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	e := &Env{Err: io.Discard, Getenv: func(name string) string {
		return map[string]string{"YOINK_STORE_DR_ACCESS_KEY": "reader", "YOINK_STORE_DR_SECRET_KEY": "secret"}[name]
	}}
	write(`,"objectBucket":"recovery-objects"`)
	sites, err := e.sites(storeOptions{files: stringList{path}})
	if err != nil || len(sites) != 1 {
		t.Fatalf("%v %v", sites, err)
	}
	s := sites[0]
	objects, _ := s.objectStore.(*s3.Bucket)
	repo, _ := s.repo.(*s3.Bucket)
	if s.objects != "recovery-objects" || objects == nil || repo == nil || objects.Client.Endpoint(objects.Name) != "https://s3.example/recovery-objects" ||
		repo.Client.Endpoint(repo.Name) != "https://s3.example/recovery-data" || s.url != "https://s3.example/recovery-data" {
		t.Fatalf("site %+v", s.location)
	}
	for _, bad := range []string{`,"objectBucket":"recovery-data"`, `,"objectBucket":"../x"`} {
		write(bad)
		if _, err := e.sites(storeOptions{files: stringList{path}}); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
	write("")
	if _, err := e.sites(storeOptions{files: stringList{path}, objects: stringList{"west-1/recovery-objects"}}); err == nil {
		t.Error("--object-bucket was accepted for a store profile, which names its own")
	}
	reader := objectPartReader{sites: pointSites{{site: site{location: location{region: "west-1", bucket: "recovery-data", origin: "https://s3.example"}}}}}
	_, err = reader.read(t.Context(), "k", 1, "x")
	if err == nil || !strings.Contains(err.Error(), "objectBucket") {
		t.Fatalf("the missing objects repository is not named: %v", err)
	}
}

// A store profile names its driver: an Azure Blob Storage container below its account's endpoint, with a client identity
// or, with accountKey, the account's key, and a Google Cloud Storage bucket below the XML API's endpoint with an HMAC key.
// Each opens through its driver; what a driver does not take is refused.
func TestAStoreProfileOfEveryDriverOpensThroughItsDriver(t *testing.T) {
	path := t.TempDir() + "/store.json"
	env := map[string]string{}
	var opened []backend.Spec
	var keys []store.Credentials
	e := &Env{Err: io.Discard, Getenv: func(name string) string { return env[name] }, Open: func(spec backend.Spec, key store.Credentials) (store.Store, error) {
		opened, keys = append(opened, spec), append(keys, key)
		return backend.Open(spec, key)
	}}
	sitesOf := func(profile string) ([]site, error) {
		t.Helper()
		opened, keys = nil, nil
		if err := os.WriteFile(path, []byte(profile), 0o600); err != nil {
			t.Fatal(err)
		}
		return e.sites(storeOptions{files: stringList{path}})
	}
	env = map[string]string{"YOINK_STORE_AZ_TENANT_ID": "tenant", "YOINK_STORE_AZ_CLIENT_ID": "client", "YOINK_STORE_AZ_CLIENT_SECRET": "secret"}
	sites, err := sitesOf(`{"version":1,"driver":"azureBlob","endpoint":"https://account-b.blob.example.com","region":"region-b","bucket":"recovery-points","credentialProfile":"AZ","objectBucket":"recovery-objects"}`)
	if err != nil || len(sites) != 1 || sites[0].accessErr != nil {
		t.Fatalf("%v %v", sites, err)
	}
	if sites[0].url != "https://account-b.blob.example.com/recovery-points" || len(opened) != 2 || opened[0].Driver != "azureBlob" ||
		opened[0].Bucket != "recovery-points" || opened[1].Bucket != "recovery-objects" || opened[0].AccountKey || opened[0].HTTP == nil ||
		keys[0] != (store.Credentials{Tenant: "tenant", Client: "client", ClientSecret: "secret"}) {
		t.Fatalf("site %s, opened %+v", sites[0].url, opened)
	}
	if sites[0].repo.Capabilities().Driver != "azureBlob" || sites[0].objectStore.Capabilities().Driver != "azureBlob" {
		t.Fatal("the site is not reached through the azureBlob driver")
	}
	env = map[string]string{"YOINK_STORE_AZ_ACCESS_KEY": "account-b", "YOINK_STORE_AZ_SECRET_KEY": "a2V5"}
	if sites, err := sitesOf(`{"version":1,"driver":"azureBlob","endpoint":"https://account-b.blob.example.com","region":"region-b","bucket":"recovery-points","credentialProfile":"AZ","accountKey":true}`); err != nil || sites[0].accessErr != nil || !opened[0].AccountKey {
		t.Fatalf("an account key: %v %v %+v", sites, err, opened)
	}
	env = map[string]string{"YOINK_STORE_GS_ACCESS_KEY": "GOOG1READER", "YOINK_STORE_GS_SECRET_KEY": "secret"}
	sites, err = sitesOf(`{"version":1,"driver":"gcs","endpoint":"https://storage.example.com","region":"region-c","bucket":"recovery-points","credentialProfile":"GS"}`)
	if err != nil || sites[0].accessErr != nil || sites[0].url != "https://storage.example.com/recovery-points" || opened[0].Driver != "gcs" ||
		sites[0].repo.Capabilities().Driver != "gcs" || sites[0].objectStore != nil {
		t.Fatalf("%v %v %+v", sites, err, opened)
	}
	for _, bad := range []string{
		`{"version":1,"driver":"nfs","endpoint":"https://storage.example.com","region":"region-c","bucket":"recovery-points","credentialProfile":"GS"}`,
		`{"version":1,"driver":"gcs","endpoint":"https://storage.example.com","region":"region-c","bucket":"recovery-points","addressing":"path","credentialProfile":"GS"}`,
		`{"version":1,"driver":"gcs","endpoint":"https://storage.example.com","region":"region-c","bucket":"recovery-points","accountKey":true,"credentialProfile":"GS"}`,
		`{"version":1,"endpoint":"https://s3.example.com","region":"region-a","bucket":"recovery-points","credentialProfile":"GS"}`,
		`{"version":1,"driver":"azureBlob","endpoint":"http://account-b.blob.example.com","region":"region-b","bucket":"recovery-points","credentialProfile":"AZ"}`,
	} {
		if _, err := sitesOf(bad); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
	// a site whose identity is incomplete is unavailable, as one without credentials
	env = map[string]string{"YOINK_STORE_AZ_CLIENT_ID": "client"}
	sites, err = sitesOf(`{"version":1,"driver":"azureBlob","endpoint":"https://account-b.blob.example.com","region":"region-b","bucket":"recovery-points","credentialProfile":"AZ"}`)
	if err != nil || sites[0].accessErr == nil || len(opened) != 0 {
		t.Fatalf("an incomplete identity: %v %v", sites, err)
	}
}
