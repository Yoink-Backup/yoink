// Package dns_test runs the switchover actions of the recipe switchover-dns in their runtime's upstream Python image against an
// authoritative DNS server, the BIND project's upstream image, serving the zone example.test (testdata) that only a
// TSIG key may update. It runs only with YOINK_PROCEDURE_IMAGES=1 (the pipeline's procedures job); DOCKER names another
// docker-compatible CLI, such as podman. The checks of the recipe itself run always.
package dns_test

import (
	"crypto/rand"
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/containertest"
	"github.com/Yoink-Backup/yoink/procedures/switchover/internal/actiontest"
)

// bind is the DNS server: internetsystemsconsortium/bind9:9.18.
const bind = "docker.io/internetsystemsconsortium/bind9@sha256:1ffb29c718ee2540c5643c1e8166629a07bbd505f99107baae535e9f86eb7eef"

func TestTheManifestsEmbedTheScriptsAndDeclareValidActions(t *testing.T) {
	s := actiontest.Load(t, "switchover-dns")
	s.Embedded(t, "switchover-dns", "dns.py")
	s.Validate(t)
}

func write(t *testing.T, dir string, files map[string]string, mode os.FileMode) {
	t.Helper()
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}
}

// startBind starts the server with a fresh key and returns its name on the network and a binding of the key.
func startBind(t *testing.T, p *containertest.Platform, network string) (string, string) {
	t.Helper()
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		t.Fatal(err)
	}
	encoded := base64.StdEncoding.EncodeToString(secret)
	config, zones := t.TempDir(), t.TempDir()
	conf, err := os.ReadFile("testdata/named.conf")
	if err != nil {
		t.Fatal(err)
	}
	zone, err := os.ReadFile("testdata/example.test.zone")
	if err != nil {
		t.Fatal(err)
	}
	write(t, config, map[string]string{"named.conf": string(conf),
		"key.conf": `key "switchover" { algorithm hmac-sha256; secret "` + encoded + `"; };` + "\n"}, 0o644)
	// the server writes its journal beside the zone, as its own user
	write(t, zones, map[string]string{"example.test.zone": string(zone)}, 0o666)
	if err := os.Chmod(zones, 0o777); err != nil {
		t.Fatal(err)
	}
	name := "yoink-dns-" + strings.ToLower(rand.Text()[:8])
	args := []string{"run", "--detach", "--name", name, "--network", network, "--network-alias", name,
		"--volume", filepath.Join(config, "named.conf") + ":/etc/bind/named.conf:ro", "--volume", filepath.Join(config, "key.conf") + ":/etc/bind/key.conf:ro",
		"--volume", zones + ":/var/cache/bind", bind, "-g", "-c", "/etc/bind/named.conf"}
	if out, err := exec.Command(p.Engine.Program, args...).CombinedOutput(); err != nil {
		t.Fatalf("starting bind: %v: %s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command(p.Engine.Program, "rm", "--force", name).Run() })
	p.Ready(name, []string{"dig", "+short", "@127.0.0.1", "ns.example.test", "A"}, time.Minute)
	key := t.TempDir()
	write(t, key, map[string]string{"name": "switchover", "algorithm": "hmac-sha256", "secret": encoded}, 0o644)
	return name, key
}

func TestTheActionsAwaitAndUpdateRecords(t *testing.T) {
	actiontest.Images(t)
	p := containertest.New(t)
	network := p.Network(false)
	server, key := startBind(t, p, network)
	r := actiontest.NewRunner(t, p, actiontest.Load(t, "switchover-dns"), network)
	keys := map[string]string{"key": key}
	await := func(code int, name, rtype string, expect ...string) actiontest.Result {
		return r.Must(t, code, "dns-await", "run", map[string]any{"name": name, "type": rtype, "expect": expect, "resolvers": []string{server}, "timeout": "5s"}, nil)
	}
	await(0, "www.example.test", "CNAME", "source.example.test")
	await(0, "www.example.test", "A", "192.0.2.10") // through the CNAME
	await(1, "www.example.test", "CNAME", "target.example.test")

	alias := map[string]any{"server": server, "zone": "example.test", "name": "www.example.test", "value": "target.example.test."}
	r.Must(t, 1, "dns-alias", "check", alias, keys)
	r.Must(t, 0, "dns-alias", "run", alias, keys)
	r.Must(t, 0, "dns-alias", "check", alias, keys)
	await(0, "www.example.test", "A", "192.0.2.20")
	if res := r.Must(t, 0, "dns-alias", "run", alias, keys); res.Summary["changed"] != false {
		t.Fatalf("a second run changed the record again: %v", res.Summary)
	}
	r.Must(t, 0, "dns-alias", "undo", alias, keys)
	await(0, "www.example.test", "CNAME", "source.example.test")

	// someone else moved the record after the run: the undo does not overwrite it
	r.Must(t, 0, "dns-alias", "run", alias, keys)
	other := actiontest.NewRunner(t, p, r.Set, network)
	other.Must(t, 0, "dns-alias", "run", map[string]any{"server": server, "zone": "example.test", "name": "www.example.test", "value": "other.example.test"}, keys)
	if res := r.Do(t, "dns-alias", "undo", alias, keys); res.Code == 0 || !strings.Contains(res.Stderr, "changed since it was read") {
		t.Fatalf("the undo overwrote a later change: %d %s", res.Code, res.Stderr)
	}
	await(0, "www.example.test", "CNAME", "other.example.test")

	// a record that did not exist: the undo removes it again
	created := actiontest.NewRunner(t, p, r.Set, network)
	record := map[string]any{"server": server, "zone": "example.test", "name": "new.example.test", "type": "A", "value": "192.0.2.30", "ttl": "60"}
	created.Must(t, 0, "dns-alias", "run", record, keys)
	await(0, "new.example.test", "A", "192.0.2.30")
	created.Must(t, 0, "dns-alias", "undo", record, keys)
	created.Must(t, 1, "dns-alias", "check", record, keys)

	// a wrong key is refused
	wrong := t.TempDir()
	write(t, wrong, map[string]string{"name": "switchover", "secret": base64.StdEncoding.EncodeToString([]byte("not the key"))}, 0o644)
	if res := created.Do(t, "dns-alias", "run", record, map[string]string{"key": wrong}); res.Code == 0 {
		t.Fatal("an update with a wrong key succeeded")
	}
}
