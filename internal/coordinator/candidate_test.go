package coordinator

import (
	"os"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestCandidateDigestReload(t *testing.T) {
	platform, c, _ := changeFixture(t)
	c.Image = "localhost:5000/path/yoink:stable@" + changeRuntime
	c.CandidateNamespace = "shop"
	c.CandidateDigestFile = t.TempDir() + "/digest"
	if c.Pass(t.Context()) == nil {
		t.Fatal("missing file accepted")
	}
	write := func(s string) {
		t.Helper()
		if err := os.WriteFile(c.CandidateDigestFile, []byte(s), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, bad := range []string{"", changeImage, changeRuntime + "\n" + changeRuntime, strings.ToUpper(changeRuntime), changeRuntime + "0", "sha256:" + strings.Repeat("x", 64)} {
		write(bad)
		if err := c.Pass(t.Context()); err == nil || strings.Contains(err.Error(), changeImage) {
			t.Fatalf("invalid digest produced %v", err)
		}
	}
	if len(changeTests(t, platform)) != 0 {
		t.Fatal("started tests without a valid digest")
	}
	for i, ch := range []string{"b", "c"} {
		digest := "sha256:" + strings.Repeat(ch, 64)
		write(digest + "\n")
		pass(t, c)
		pass(t, c)
		tests := changeTests(t, platform)
		image := "localhost:5000/path/yoink@" + digest
		want := expected(t, platform, "snapshots-a", image)
		r := tests[changeTestName("orders-snapshots", want)]
		if r == nil || len(tests) != 2*(i+1) {
			t.Fatalf("unexpected tests %v", keys(tests))
		}
		for key, v := range map[string]string{"stepImage": image, "digest": want} {
			got, _, _ := unstructured.NestedString(r.Object, "spec", "changeTest", key)
			if got != v {
				t.Fatalf("%s = %s, want %s", key, got, v)
			}
		}
	}
}

func TestCandidateScope(t *testing.T) {
	platform, c, _, _ := sealedFixture(t)
	c.CandidateNamespace = "another"
	c.CandidateDigestFile = t.TempDir() + "/missing"
	if c.Pass(t.Context()) == nil {
		t.Fatal("missing file accepted")
	}
	want := dumpDigest(t, platform, changeImage)
	if captures(t, platform)[changeTestName("orders-db", want)] == nil {
		t.Fatal("unrelated capture blocked")
	}
}

func TestCandidateCapture(t *testing.T) {
	platform, c, _, _ := sealedFixture(t)
	c.CandidateNamespace = "shop"
	c.CandidateDigestFile = t.TempDir() + "/digest"
	if err := os.WriteFile(c.CandidateDigestFile, []byte(changeRuntime), 0600); err != nil {
		t.Fatal(err)
	}
	pass(t, c)
	image := "registry.example/yoink@" + changeRuntime
	want := dumpDigest(t, platform, image)
	b := captures(t, platform)[changeTestName("orders-db", want)]
	if b == nil {
		t.Fatal("missing candidate capture")
	}
	if got, _, _ := unstructured.NestedString(b.Object, "spec", "changeTest", "stepImage"); got != image {
		t.Fatalf("wrong step image %q", got)
	}
}
