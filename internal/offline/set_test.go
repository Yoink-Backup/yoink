package offline_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"filippo.io/age"

	"github.com/Yoink-Backup/yoink/internal/offline"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/s3"
	"github.com/Yoink-Backup/yoink/internal/s3/s3test"
	"github.com/Yoink-Backup/yoink/internal/store"
)

func TestRestoreSetRequiresEveryExpectedMemberAndPublishesOnlyAfterFullRead(t *testing.T) {
	f := setup(t)
	const run = "20261123t040000z"
	const bucket = "repo-region-b"
	ctx := t.Context()
	other := repository.DataSet{Cluster: ds.Cluster, Namespace: ds.Namespace, Name: "paired-files"}
	writer := f.srv.Client("region-b", "writer")
	up := func(ctx context.Context, n string, b []byte) error {
		k, err := other.ObjectKey(run, n)
		if err != nil {
			return err
		}
		return writer.Put(ctx, bucket, k, b, map[string]string{s3.HeaderChecksum: store.Checksum(b)})
	}
	contents := []byte("consistent fixture files")
	payload, err := repository.Write(ctx, bytes.NewReader(contents), []age.Recipient{f.escrow.Recipient()}, up, 4096, repository.PointArchive)
	if err != nil {
		t.Fatal(err)
	}
	if err := repository.Commit(ctx, &repository.Manifest{Kind: "fixture", DataSet: other, Run: run, Tier: "test", Recipients: []string{f.escrow.Recipient().String()}, Payload: payload}, up); err != nil {
		t.Fatal(err)
	}
	f.srv.Buckets[bucket].Policy["restore"] = append(f.srv.Buckets[bucket].Policy["restore"], s3test.GetVersion, s3test.ListVersions)
	dir := t.TempDir()
	file := func(n string, b []byte) string {
		p := filepath.Join(dir, n)
		if err := os.WriteFile(p, b, 0600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	witness := []byte("fixture source coordinator receipt")
	evidence := file("cut.json", witness)
	members := []map[string]any{}
	for _, set := range []repository.DataSet{ds, other} {
		k, _ := set.ObjectKey(run, repository.ManifestName)
		b := f.srv.Object(bucket, k).Body
		members = append(members, map[string]any{"version": 1, "dataSet": set, "run": run, "manifestSize": len(b), "manifestSHA256": store.Checksum(b)})
	}
	statement := map[string]any{"version": 1, "id": "fixture-cut", "evidenceSHA256": fmt.Sprintf("sha256:%x", sha256.Sum256(witness)), "members": members}
	data, _ := json.Marshal(statement)
	const purpose = "application/vnd.yoink.repository-point-set.v1+json"
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	der, _ := x509.MarshalPKIXPublicKey(pub)
	public := file("root.pem", pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
	sign := func(typ string, data []byte, key ed25519.PrivateKey) []byte {
		t.Helper()
		prefix := fmt.Appendf(nil, "DSSEv1 %d %s %d ", len(typ), typ, len(data))
		raw, err := json.Marshal(map[string]any{"payloadType": typ, "payload": base64.StdEncoding.EncodeToString(data), "signatures": []map[string]string{{"sig": base64.StdEncoding.EncodeToString(ed25519.Sign(key, append(prefix, data...)))}}})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	envelope := sign(purpose, data, priv)
	setFile := file("set.json", envelope)
	dest := t.TempDir()
	args := []string{"restore-set", "--set", setFile, "--set-id", "fixture-cut", "--set-key", public, "--evidence", evidence, "--member", ds.Cluster + "/" + ds.String(), "--to", dest, "--bucket", "region-b/" + bucket}
	check := func(args []string, pass bool) {
		t.Helper()
		f.errOut.Reset()
		code := offline.Main(ctx, withStores(args), f.env)
		if (code == 0) != pass {
			t.Fatalf("exit %d: %s", code, f.errOut)
		}
		if !pass {
			if entries, _ := os.ReadDir(dest); len(entries) != 0 {
				t.Fatalf("published partial point set: %v", entries)
			}
		}
	}
	check(args, false)
	args = append(args, "--member", other.Cluster+"/"+other.String())
	file("cut.json", []byte("wrong cut"))
	check(args, false)
	if f.srv.Requests["restore"] != 0 {
		t.Fatal("unverified selection opened a store")
	}
	file("cut.json", witness)
	// An independent set signer can require a specific offline execution kit.
	// A recovery reader must reject a missing or substituted kit before opening a store.
	media, image, _ := fixtureRuntime(t)
	assetFiles := []map[string]any{}
	for _, role := range []string{"launcher", "kernel", "guest-rootfs", "guest-executor"} {
		sum := fmt.Sprintf("%x", sha256.Sum256([]byte(role)))
		if err := os.WriteFile(filepath.Join(media, "blobs", "sha256", sum), []byte(role), 0600); err != nil {
			t.Fatal(err)
		}
		assetFiles = append(assetFiles, map[string]any{"role": role, "name": role, "sha256": "sha256:" + sum, "size": len(role)})
	}
	helper := []byte("approved host isolation executable")
	helperSum := fmt.Sprintf("%x", sha256.Sum256(helper))
	helperBlob := filepath.Join(media, "blobs", "sha256", helperSum)
	if err := os.WriteFile(helperBlob, helper, 0600); err != nil {
		t.Fatal(err)
	}
	assetFiles = append(assetFiles, map[string]any{"role": "host-isolator", "name": "isolate", "sha256": "sha256:" + helperSum, "size": len(helper)})
	// The ELF interpreter or libc can have the same filename in two different closures.
	for _, role := range []string{"launcher-library", "host-isolator-library"} {
		body := []byte(role)
		sum := fmt.Sprintf("%x", sha256.Sum256(body))
		if err := os.WriteFile(filepath.Join(media, "blobs", "sha256", sum), body, 0600); err != nil {
			t.Fatal(err)
		}
		assetFiles = append(assetFiles, map[string]any{"role": role, "name": "libc.so.6", "size": len(body), "sha256": "sha256:" + sum})
	}
	kitPayload, _ := json.Marshal(map[string]any{"version": 1, "platform": "linux/amd64", "files": assetFiles, "runtimes": []string{image}})
	kitPub, kitPriv, _ := ed25519.GenerateKey(rand.Reader)
	kitDER, _ := x509.MarshalPKIXPublicKey(kitPub)
	kitKey := file("kit.pem", pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: kitDER}))
	const kitType = "application/vnd.yoink.recovery-kit.v1+json"
	kitFile := file("kit.json", sign(kitType, kitPayload, kitPriv))
	statement["kitSHA256"] = fmt.Sprintf("sha256:%x", sha256.Sum256(kitPayload))
	withKit, _ := json.Marshal(statement)
	file("set.json", sign(purpose, withKit, priv))
	check(args, false)
	if !strings.Contains(f.errOut.String(), "requires the signed recovery kit") {
		t.Fatalf("missing kit: %s", f.errOut)
	}
	kitArgs := append(append([]string{}, args...), "--kit", kitFile, "--kit-platform", "linux/amd64", "--kit-media", filepath.Join(dir, "missing"), "--kit-key", kitKey)
	check(kitArgs, false)
	kitArgs = append(kitArgs, "--kit-media", media)
	file("kit.json", sign(kitType, kitPayload, priv))
	check(kitArgs, false)
	shared := append([]string{}, kitArgs...)
	for i := range shared {
		if shared[i] == "--kit-key" {
			shared[i+1] = public
		}
	}
	check(shared, false)
	file("kit.json", sign(kitType, append(kitPayload, ' '), kitPriv))
	check(kitArgs, false)
	file("kit.json", sign(kitType, kitPayload, kitPriv))
	// Rotation can put more than one trusted signature on the set.
	var first, second map[string]json.RawMessage
	json.Unmarshal(sign(purpose, withKit, priv), &first)
	json.Unmarshal(sign(purpose, withKit, kitPriv), &second)
	var sigA, sigB []json.RawMessage
	json.Unmarshal(first["signatures"], &sigA)
	json.Unmarshal(second["signatures"], &sigB)
	first["signatures"], _ = json.Marshal(append(sigA, sigB...))
	dual, _ := json.Marshal(first)
	file("set.json", dual)
	check(append(append([]string{}, kitArgs...), "--set-key", kitKey), false)
	file("set.json", sign(purpose, withKit, priv))
	if f.srv.Requests["restore"] != 0 {
		t.Fatal("incomplete or unauthenticated kit accessed stores")
	}
	for _, tc := range []struct {
		name  string
		files []map[string]any
		pass  bool
	}{
		{"without host isolator", assetFiles[:4], true},
		{"orphaned isolator library", append(slices.Clone(assetFiles[:4]), assetFiles[len(assetFiles)-1]), false},
		{"two host isolators", append(append([]map[string]any{}, assetFiles...), map[string]any{"role": "host-isolator", "name": "second", "sha256": "sha256:" + helperSum, "size": len(helper)}), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(map[string]any{"version": 1, "platform": "linux/amd64", "files": tc.files, "runtimes": []string{image}})
			if err != nil {
				t.Fatal(err)
			}
			variantSet := maps.Clone(statement)
			variantSet["kitSHA256"] = fmt.Sprintf("sha256:%x", sha256.Sum256(raw))
			body, err := json.Marshal(variantSet)
			if err != nil {
				t.Fatal(err)
			}
			opts := slices.Clone(kitArgs)
			target := t.TempDir()
			for i, flag := range opts {
				switch flag {
				case "--to":
					opts[i+1] = target
				case "--kit":
					opts[i+1] = file("variant-kit.json", sign(kitType, raw, kitPriv))
				case "--set":
					opts[i+1] = file("variant-set.json", sign(purpose, body, priv))
				}
			}
			code := offline.Main(ctx, withStores(opts), f.env)
			if (code == 0) != tc.pass {
				t.Fatalf("host isolator validation, exit %d: %s", code, f.errOut)
			}
		})
	}
	if err := os.WriteFile(helperBlob, bytes.Repeat([]byte("x"), len(helper)), 0600); err != nil {
		t.Fatal(err)
	}
	check(kitArgs, false)
	if err := os.WriteFile(helperBlob, helper, 0600); err != nil {
		t.Fatal(err)
	}
	check(kitArgs, true)
	results, _ := filepath.Glob(filepath.Join(dest, "yoink-set-*", "ready", "kit", "boot", "kernel"))
	if len(results) != 1 {
		t.Fatal("kit missing from published set")
	}
	staged, err := os.ReadFile(filepath.Join(filepath.Dir(filepath.Dir(results[0])), "isolation", "isolate"))
	if err != nil || !bytes.Equal(staged, helper) {
		t.Fatalf("incorrect staged host isolator: %v", err)
	}
	for dir, expected := range map[string]string{"boot": "launcher-library", "isolation": "host-isolator-library"} {
		lib, err := os.ReadFile(filepath.Join(filepath.Dir(filepath.Dir(results[0])), dir, "libc.so.6"))
		if err != nil || string(lib) != expected {
			t.Fatal("mixed signed library closures", dir, err)
		}
	}
	boot, err := os.ReadFile(results[0])
	if err != nil || string(boot) != "kernel" {
		t.Fatal("incorrect staged kernel")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(filepath.Dir(results[0])), "images", strings.TrimPrefix(image, "sha256:"), "oci-layout")); err != nil {
		t.Fatal(err)
	}
	dest = t.TempDir()
	archiveArgs := append(append([]string{}, kitArgs...), "--kit-archives")
	for i := range archiveArgs {
		if archiveArgs[i] == "--to" {
			archiveArgs[i+1] = dest
		}
	}
	part, _ := other.ObjectKey(run, repository.PartName(0))
	obj := f.srv.Object(bucket, part)
	saved := obj.Body
	obj.Body = []byte("incomplete payload")
	check(archiveArgs, false)
	obj.Body = saved
	check(archiveArgs, true)
	archives, _ := filepath.Glob(filepath.Join(dest, "yoink-set-*", "ready", "kit", "images", strings.TrimPrefix(image, "sha256:"), "image.tar"))
	if len(archives) != 1 {
		t.Fatal("missing guest archive", archives)
	}
	entries, err := os.ReadDir(filepath.Dir(archives[0]))
	if err != nil || len(entries) != 1 {
		t.Fatal("guest archive was staged twice", entries, err)
	}
	dest = t.TempDir()
	for i := range args {
		if args[i] == "--to" {
			args[i+1] = dest
		}
	}
	file("set.json", envelope)
	check(append(append([]string{}, args...), "--kit-archives"), false)
	k, _ := other.ObjectKey(run, repository.PartName(0))
	o := f.srv.Object(bucket, k)
	original := o.Body
	o.Body = []byte("corrupt")
	check(args, false)
	o.Body = original
	check(args, true)
	matches, err := filepath.Glob(filepath.Join(dest, "yoink-set-*", "ready", "*", "*"))
	if err != nil {
		t.Fatal(err)
	}
	var recoveredDB, recoveredFiles bool
	for _, p := range matches {
		b, _ := os.ReadFile(p)
		recoveredDB = recoveredDB || bytes.Equal(b, f.plain)
		recoveredFiles = recoveredFiles || bytes.Equal(b, contents)
	}
	if !recoveredDB || !recoveredFiles {
		t.Fatal("both consistent plaintext members must be present")
	}
}
