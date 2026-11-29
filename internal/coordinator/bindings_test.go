package coordinator

import (
	"errors"
	"testing"

	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func subject(apiVersion, kind, name string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion(apiVersion)
	u.SetKind(kind)
	u.SetNamespace("shop")
	u.SetName(name)
	u.SetUID("subject-uid")
	_ = unstructured.SetNestedField(u.Object, "orders-conn", "spec", "writeConnectionSecretToRef", "name")
	return u
}

var readerGrant = Grant{Subjects: []GrantSubject{
	{APIVersion: "stores.example.com/v1alpha1", Kind: "PostgreSQLDatabase", Secret: &SecretSelector{NameFrom: "metadata.name", Suffix: "-backup-reader"}, Keys: []string{"host", "password"}},
	{APIVersion: "example.com/v1", Kind: "Store", Secret: &SecretSelector{NameFrom: "spec.writeConnectionSecretToRef.name"}, Keys: []string{"uri"}},
}}

func TestGrantSelectsTheSecretOfTheSubjectKind(t *testing.T) {
	for _, tc := range []struct {
		subject *unstructured.Unstructured
		want    string
	}{
		{subject("stores.example.com/v1alpha1", "PostgreSQLDatabase", "orders"), "orders-backup-reader"},
		{subject("example.com/v1", "Store", "orders"), "orders-conn"},
	} {
		got, err := readerGrant.Resolve("shop", tc.subject)
		if err != nil || got.Secret != tc.want || got.Namespace != "shop" {
			t.Fatalf("Resolve(%s) = %+v, %v; want %s in shop", tc.subject.GetKind(), got, err, tc.want)
		}
	}
}

func TestGrantRefusesUnlistedKindsAndUnusableNames(t *testing.T) {
	if _, err := readerGrant.Resolve("shop", subject("example.com/v2", "Store", "orders")); err == nil {
		t.Fatal("a grant must not apply to a subject kind it does not list")
	}
	broken := Grant{Subjects: []GrantSubject{{APIVersion: "example.com/v1", Kind: "Store", Secret: &SecretSelector{NameFrom: "spec.missing"}, Keys: []string{"uri"}}}}
	if _, err := broken.Resolve("shop", subject("example.com/v1", "Store", "orders")); err == nil {
		t.Fatal("a missing name field must not resolve")
	}
	invalid := Grant{Subjects: []GrantSubject{{APIVersion: "example.com/v1", Kind: "Store", Secret: &SecretSelector{NameFrom: "metadata.name", Suffix: "_Bad"}, Keys: []string{"uri"}}}}
	if _, err := invalid.Resolve("shop", subject("example.com/v1", "Store", "orders")); err == nil {
		t.Fatal("a name that is no Secret name must not resolve")
	}
}

func TestGrantCopiesExactlyWhatItGivesIntoJobOwnedObjects(t *testing.T) {
	source := map[string]map[string][]byte{
		"orders-backup-reader": {"host": []byte("db"), "password": []byte("pw"), "uri": []byte("not granted")},
		"tool-secret":          {"token": []byte("t"), "other": []byte("not granted")},
	}
	configs := map[string]map[string]string{"tool-config": {"tool.yml": "a: 1", "unused": "x"}}
	granted := Granted{Namespace: "shop", Secret: "orders-backup-reader", Keys: []string{"host", "password"}, Files: map[string][]GrantFileSource{
		"config": {{ConfigMap: "tool-config", Items: []GrantFileItem{{Key: "tool.yml", Path: "templates/tool.yml"}}}, {Secret: "tool-secret", Items: []GrantFileItem{{Key: "token", Path: "token"}}}},
	}}
	secret := func(n string) (map[string][]byte, error) {
		if d, ok := source[n]; ok {
			return d, nil
		}
		return nil, errors.New("not found")
	}
	config := func(n string) (map[string]string, error) {
		if d, ok := configs[n]; ok {
			return d, nil
		}
		return nil, errors.New("not found")
	}
	secrets, cms, err := grantedData(granted, secret, config)
	if err != nil {
		t.Fatal(err)
	}
	if len(secrets) != 3 || string(secrets["password"]) != "pw" || string(secrets[fileKey("config", 1, "token")]) != "t" {
		t.Fatalf("secret copy %v", secrets)
	}
	if len(cms) != 1 || cms[fileKey("config", 0, "tool.yml")] != "a: 1" {
		t.Fatalf("config copy %v", cms)
	}
	got := GrantSecret("shop", secrets, GrantIdentity{
		Name: "step-1-grant", JobName: "step-1", JobUID: "job-uid", StepDigest: "sha256:aa", SourceUID: "subject-uid", GrantRef: "database-backup-reader", ConfigRef: "libpq-environment",
	})
	if got.Immutable == nil || !*got.Immutable || got.Type != core.SecretTypeOpaque || len(got.OwnerReferences) != 1 || got.OwnerReferences[0].UID != "job-uid" {
		t.Fatalf("grant must be an immutable Secret of exactly its Job: %+v", got)
	}
	source["orders-backup-reader"] = map[string][]byte{"host": []byte("db")}
	if _, _, err := grantedData(granted, secret, config); err == nil {
		t.Fatal("a source lacking a granted key must not produce a partial grant")
	}
}

// A grant gives a step files, a token or a frozen volume with or without a Secret's keys; it names a claim of its
// subject and a token's audience, and nothing that resolves outside the namespace or to an unsafe path.
func TestGrantResolvesFilesATokenAndAFrozenVolume(t *testing.T) {
	store := subject("example.com/v1", "Store", "orders")
	mode := int32(0o555)
	full := GrantSubject{APIVersion: "example.com/v1", Kind: "Store",
		Files:  map[string][]GrantFileSource{"observer": {{ConfigMap: "tools", Items: []GrantFileItem{{Key: "observe", Path: "observe", Mode: &mode}}}}},
		Token:  &TokenGrant{Audience: "store"},
		Volume: &VolumeGrant{SnapshotClassName: "snapshots"},
	}
	full.Volume.Claim.NameFrom, full.Volume.Claim.Prefix, full.Volume.Claim.Suffix = "metadata.name", "data-", "-0"
	got, err := Grant{Subjects: []GrantSubject{full}}.Resolve("shop", store)
	if err != nil {
		t.Fatal(err)
	}
	if got.Secret != "" || got.Claim != "data-orders-0" || got.SnapshotClass != "snapshots" || got.Token.Audience != "store" || got.Token.ExpirationSeconds != 600 {
		t.Fatalf("resolved %+v", got)
	}
	for name, change := range map[string]func(*GrantSubject){
		"nothing":            func(s *GrantSubject) { s.Files, s.Token, s.Volume = nil, nil, nil },
		"an absolute file":   func(s *GrantSubject) { s.Files["observer"][0].Items[0].Path = "/etc/observe" },
		"a parent file":      func(s *GrantSubject) { s.Files["observer"][0].Items[0].Path = "a/../b" },
		"a writable file":    func(s *GrantSubject) { m := int32(0o755); s.Files["observer"][0].Items[0].Mode = &m },
		"two sources":        func(s *GrantSubject) { s.Files["observer"][0].Secret = "also" },
		"a token for anyone": func(s *GrantSubject) { s.Token.Audience = "" },
		"a long token":       func(s *GrantSubject) { s.Token.ExpirationSeconds = 86400 },
		"keys alone":         func(s *GrantSubject) { s.Keys = []string{"k"} },
	} {
		bad := full
		bad.Files = map[string][]GrantFileSource{"observer": {{ConfigMap: "tools", Items: []GrantFileItem{{Key: "observe", Path: "observe", Mode: &mode}}}}}
		token := *full.Token
		bad.Token = &token
		change(&bad)
		if _, err := (Grant{Subjects: []GrantSubject{bad}}).Resolve("shop", store); err == nil {
			t.Fatalf("%s: resolved", name)
		}
	}
}

func TestFormatMapsOnlyGrantedKeys(t *testing.T) {
	f := Format{Env: map[string]string{"PGHOST": "host", "PGPASSWORD": "password"}}
	if err := f.Check(Granted{Keys: []string{"host", "password"}}); err != nil {
		t.Fatal(err)
	}
	if err := f.Check(Granted{Keys: []string{"host"}}); err == nil {
		t.Fatal("a format must not read a key the grant does not provide")
	}
	if err := (Format{Env: map[string]string{"PATH": "host"}}).Check(Granted{Keys: []string{"host"}}); err == nil {
		t.Fatal("a format must not replace PATH")
	}
	// a format places only what the grant gives, outside the step runner's directories
	granted := Granted{Files: map[string][]GrantFileSource{"config": nil}, Token: &TokenGrant{Audience: "store"}, Claim: "data"}
	if err := (Format{FilePaths: map[string]string{"config": "/etc/tool"}, TokenPath: "/run/store", VolumePath: "/source"}).Check(granted); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []Format{
		{FilePaths: map[string]string{"other": "/etc/tool"}},
		{FilePaths: map[string]string{"config": "/work/tool"}},
		{TokenPath: "/bindings/x"},
		{VolumePath: "/point"},
		{VolumePath: "/a/../source"},
		{TokenPath: "/run/store", VolumePath: "/source"},
	} {
		g := granted
		if bad.TokenPath != "" && bad.VolumePath != "" {
			g = Granted{}
		}
		if err := bad.Check(g); err == nil {
			t.Fatalf("format %+v accepted", bad)
		}
	}
}

// Each copy is built from its own sources alone: the Secret copy reads no ConfigMap, the ConfigMap copy no Secret.
func TestEachCopyReadsOnlyItsOwnSources(t *testing.T) {
	granted := Granted{Namespace: "shop", Files: map[string][]GrantFileSource{
		"config": {{ConfigMap: "gone", Items: []GrantFileItem{{Key: "k", Path: "k"}}}, {Secret: "tool-secret", Items: []GrantFileItem{{Key: "token", Path: "token"}}}},
	}}
	secrets, configs, err := grantedData(granted, func(string) (map[string][]byte, error) { return map[string][]byte{"token": []byte("t")}, nil }, nil)
	if err != nil || len(secrets) != 1 || len(configs) != 0 {
		t.Fatalf("Secret copy: %v %v %v", secrets, configs, err)
	}
	if _, configs, err = grantedData(granted, nil, func(string) (map[string]string, error) { return map[string]string{"k": "v"}, nil }); err != nil || len(configs) != 1 {
		t.Fatalf("ConfigMap copy: %v %v", configs, err)
	}
}

// Every key and file item of one source object comes from one read of it, so a copy never mixes two of its versions.
func TestGrantedDataReadsEachSourceOnce(t *testing.T) {
	granted := Granted{Namespace: "ns", Secret: "s", Keys: []string{"a"}, Files: map[string][]GrantFileSource{
		"g": {
			{Secret: "s", Items: []GrantFileItem{{Key: "a", Path: "a"}, {Key: "b", Path: "b"}}},
			{ConfigMap: "c", Items: []GrantFileItem{{Key: "x", Path: "x"}, {Key: "y", Path: "y"}}},
		},
	}}
	reads := map[string]int{}
	secret := func(name string) (map[string][]byte, error) {
		reads["secret/"+name]++
		return map[string][]byte{"a": []byte("1"), "b": []byte("2")}, nil
	}
	config := func(name string) (map[string]string, error) {
		reads["configmap/"+name]++
		return map[string]string{"x": "1", "y": "2"}, nil
	}
	if _, _, err := grantedData(granted, secret, config); err != nil {
		t.Fatal(err)
	}
	if reads["secret/s"] != 1 || reads["configmap/c"] != 1 {
		t.Fatalf("reads %v", reads)
	}
}
