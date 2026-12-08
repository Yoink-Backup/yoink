package recipe

import (
	"crypto/rand"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/replay"
	"github.com/Yoink-Backup/yoink/internal/replay/replaytest"
)

// Image is the image of the ClusterBackupRuntime name among objs, by its first registry and digest.
func Image(t testing.TB, objs []*unstructured.Unstructured, name string) string {
	t.Helper()
	var rt struct {
		Image replay.RuntimeImage `json:"image"`
	}
	for _, o := range objs {
		if o.GetKind() == "ClusterBackupRuntime" && o.GetName() == name {
			if err := api.Decode(o.Object, &rt, "spec"); err != nil {
				t.Fatal(err)
			}
			if len(rt.Image.Sources) == 0 || rt.Image.Sources[0].Registry == "" {
				t.Fatalf("the runtime %s has no source registry", name)
			}
			return rt.Image.Sources[0].Registry + "@" + rt.Image.Digest
		}
	}
	t.Fatalf("no ClusterBackupRuntime %s", name)
	return ""
}

// Postgres starts a PostgreSQL server of the image on the lab's network with superuser postgres and returns its host.
func Postgres(l *replaytest.Lab, image, password string) string {
	l.T.Helper()
	host := "pg-" + strings.ToLower(rand.Text()[:6])
	l.Do("run", "-d", "--name", host, "--network", l.Network, "--network-alias", host, "-e", "POSTGRES_PASSWORD="+password, image)
	l.T.Cleanup(func() { _ = exec.Command(l.Engine.Program, "rm", "-f", "-v", host).Run() })
	for deadline, ok := time.Now().Add(2*time.Minute), 0; ok < 2; time.Sleep(time.Second) {
		if exec.Command(l.Engine.Program, "exec", host, "pg_isready", "-q", "-h", "127.0.0.1", "-U", "postgres").Run() == nil {
			ok++
		} else {
			ok = 0
		}
		if time.Now().After(deadline) {
			l.T.Fatalf("%s did not become ready", host)
		}
	}
	return host
}

// SQL runs statements with psql in the server's container as postgres on database db and returns the output.
func SQL(l *replaytest.Lab, host, db, statements string) string {
	l.T.Helper()
	cmd := exec.Command(l.Engine.Program, "exec", "-i", host, "psql", "-X", "-At", "-v", "ON_ERROR_STOP=1", "-U", "postgres", "-d", db)
	cmd.Stdin = strings.NewReader(statements)
	out, err := cmd.CombinedOutput()
	if err != nil {
		l.T.Fatalf("sql on %s/%s: %v\n%s", host, db, err, out)
	}
	return strings.TrimSpace(string(out))
}

// Read is the file's content; it fails the test when it cannot read it.
func Read(t testing.TB, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
