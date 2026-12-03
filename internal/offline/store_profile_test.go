package offline

import (
	"io"
	"os"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/s3"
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
	}, Client: s3.New}
	write(`,"objectBucket":"recovery-objects"`)
	sites, err := e.sites(storeOptions{files: stringList{path}})
	if err != nil || len(sites) != 1 {
		t.Fatalf("%v %v", sites, err)
	}
	s := sites[0]
	if s.objects != "recovery-objects" || s.client.Endpoint("recovery-objects") != "https://s3.example/recovery-objects" ||
		s.client.Endpoint("recovery-data") != "https://s3.example/recovery-data" {
		t.Fatalf("site %+v: %s", s.location, s.client.Endpoint("recovery-objects"))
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
	reader := objectPartReader{sites: pointSites{{location: location{region: "west-1", bucket: "recovery-data", origin: "https://s3.example"}}}}
	_, err = reader.read(t.Context(), "k", 1, "x")
	if err == nil || !strings.Contains(err.Error(), "objectBucket") {
		t.Fatalf("the missing objects repository is not named: %v", err)
	}
}
