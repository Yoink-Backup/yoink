package offline

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// replay --bind takes a binding in the forms switchover run --bind takes: a directory of key files (the static
// form, or a kubeconfig), or a file of KEY=value lines, a key named twice refused.
func TestReplayBindingsTakeTheFormsOfASwitchoversBindings(t *testing.T) {
	static, kubeconfig, lines := t.TempDir(), t.TempDir(), filepath.Join(t.TempDir(), "keys")
	for path, content := range map[string]string{
		filepath.Join(static, "server"): "https://api.example.com:6443", filepath.Join(static, "token"): "t",
		filepath.Join(kubeconfig, "kubeconfig"): "apiVersion: v1\nkind: Config\n", lines: "host=db.example.com\npassword=p\n",
	} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	got, err := bindingKeys(pairs{"targetApi": static, "sourceApi": kubeconfig, "targetWriter": lines})
	if err != nil {
		t.Fatal(err)
	}
	if got["targetApi"]["server"] != "https://api.example.com:6443" || got["sourceApi"]["kubeconfig"] == "" || got["targetWriter"]["password"] != "p" {
		t.Fatalf("keys %v", got)
	}
	twice := filepath.Join(t.TempDir(), "keys")
	if err := os.WriteFile(twice, []byte("a=1\na=2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := bindingKeys(pairs{"x": twice}); err == nil || !strings.Contains(err.Error(), "--bind x: ") || !strings.Contains(err.Error(), "names a again") {
		t.Fatalf("a key named twice: %v", err)
	}
}
