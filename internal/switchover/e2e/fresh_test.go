package e2e_test

import (
	"flag"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/switchover"
)

var update = flag.Bool("update", false, "rewrite the golden files")

// The switchover actions the plans name, and the cluster-state procedure's declarations with the binding format they
// sign in with.
var actionFiles = []string{
	"../../../procedures/switchover/kubernetes/manifests.yaml",
	"../../../procedures/switchover/argo-cd/manifests.yaml",
	clusterStateManifests,
}

// planFiles writes a plan of testdata with the lab's network and the rig's policy beside it, and returns the files
// every switchover command takes.
func (l *lab) planFiles(name string) []string {
	l.t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name, "plan.yaml"))
	if err != nil {
		l.t.Fatal(err)
	}
	policy, err := os.ReadFile(filepath.Join("testdata", "policy-rig.yaml"))
	if err != nil {
		l.t.Fatal(err)
	}
	l.writeFile(filepath.Join("plans", name, "policy-rig.yaml"), string(policy))
	plan := l.writeFile(filepath.Join("plans", name, "plan.yaml"), strings.ReplaceAll(string(raw), "$(NETWORK)", l.network))
	var args []string
	for _, f := range append([]string{plan}, actionFiles...) {
		args = append(args, "--plan", f)
	}
	return args
}

// steps are the options every command that runs steps takes.
func (l *lab) steps(engine string) []string {
	return []string{"--catalog", clusterStateManifests, "--worker", l.worker, "--engine", engine}
}

// scrubbed is the plan's review without what differs between runs: the plan's digest and the lab's network.
func (l *lab) scrubbed(out string) string {
	out = regexp.MustCompile(`sha256:[0-9a-f]{64}`).ReplaceAllString(out, "sha256:<digest>")
	return strings.ReplaceAll(out, l.network, "<network>")
}

func golden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", name)
	if *update {
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(want) != got {
		t.Fatalf("the output differs from %s (go test -run %s -update):\n%s", path, t.Name(), got)
	}
}

// failOn fails the test with every violation of the checks.
func failOn(t *testing.T, phase string, violations ...[]string) {
	t.Helper()
	var all []string
	for _, v := range violations {
		all = append(all, v...)
	}
	if len(all) > 0 {
		t.Fatalf("after %s:\n  %s", phase, strings.Join(all, "\n  "))
	}
}

// Scenario 1: a fresh switchover with Argo CD. The source runs the shop from its definition: its database and role in
// PostgreSQL through crossplane.io, its name in DNS through external-dns, and a signing key that exists only as a
// Secret. The target is built by its own Argo CD from a definition of its own, with its own database and name. The run
// restores the signing key alone, finds no external name both clusters hold, verifies that nothing changed the
// restored objects, and rolls back; the source never changes.
func TestAFreshSwitchoverFillsATargetItsOwnArgoCDBuiltWithoutFightingIt(t *testing.T) {
	l := newLab(t)
	w := l.startWorld()
	source, target := l.startCluster("source"), l.startCluster("target")
	ctx := t.Context()
	l.parallel(func() error { return source.ready(ctx) }, func() error { return target.ready(ctx) })
	clients := map[string]string{source.IP: "source", target.IP: "target"}

	sourceDef := definition{Cluster: "source", Database: "shop_source", Host: "shop-source." + zone}
	targetDef := definition{Cluster: "target", Database: "shop_target", Host: "shop-target." + zone}
	out := outside{RepoURL: w.git.RepoURL(), PostgresIP: w.postgres.IP, PostgresPassword: w.postgres.Password,
		DNSIP: w.dns.IP, DNSKeyName: w.dns.KeyName, DNSKey: w.dns.Secret}
	revision := w.git.push(configRepository(t, t.TempDir(), out, sourceDef, targetDef), "the source's and the target's definitions")

	// the source, built by its Argo CD; the target is provisioned the same way, from its own definition, while the
	// source's point is taken, as a hosting's provisioning builds a new cluster
	install := argoCDInstall(t)
	source.bootstrap(install, w.git.RepoURL(), "clusters/source")
	target.bootstrap(install, w.git.RepoURL(), "clusters/target")
	l.parallel(func() error { return source.synced(ctx, revision, "cluster", "crossplane") })
	source.kubectl("", "create", "secret", "generic", "signing-key", "--namespace", "shop", "--from-literal=key=source-"+randomSuffix())
	l.eventually("the source's name in DNS", 2*time.Minute, func() error {
		if len(w.dns.resolve(sourceDef.Host)) == 0 {
			return os.ErrNotExist
		}
		return nil
	})
	rp := l.newRepo(w.objects)
	rp.capture(source, "20261130t120000z")
	point := rp.restore()

	// the plan's review: what the restore takes and leaves to the target's own Argo CD
	plan := l.planFiles("fresh")
	engine := filepath.Base(l.engine.Program)
	code, review := rp.offline(append(append([]string{"switchover", "plan", "--point", point}, plan...), l.steps(engine)...)...)
	if code != 0 {
		t.Fatalf("switchover plan: exit %d\n%s", code, review)
	}
	golden(t, "fresh/plan.golden", l.scrubbed(review))

	// the run, up to verify
	dnsBefore := len(w.dns.changes())
	started := time.Now()
	run := filepath.Join(l.dir, "run")
	if err := os.Mkdir(run, 0o700); err != nil {
		t.Fatal(err)
	}
	args := append(append([]string{"switchover", "run", "--in", run, "--identity", rp.identity, "--bind", "sourceApi=" + source.Binding,
		"--bind", "targetApi=" + target.Binding}, plan...), l.steps(engine)...)
	code, output := rp.offline(args...)
	t.Log(output)
	if code != 0 {
		t.Fatalf("switchover run: exit %d", code)
	}
	j, err := switchover.ReadJournal(run)
	if err != nil {
		t.Fatal(err)
	}
	if j.Outcome != switchover.Succeeded {
		t.Fatalf("the run ended %s", j.Outcome)
	}
	if err := target.synced(ctx, revision, "cluster", "crossplane"); err != nil {
		t.Fatal(err)
	}
	if got := target.kubectl("", "get", "secret", "signing-key", "--namespace", "shop", "-o", "jsonpath={.metadata.labels.yoink-backup\\.org/switchover}"); got != j.ID {
		t.Fatalf("the restored signing key carries the stamp %q, not the run's %s", got, j.ID)
	}
	failOn(t, "the run",
		untouchedStamps(target, j.ID, started),
		noFights(target, started),
		noFights(source, started),
		untouchedBy(source, runUser, started),
		managersClean(source),
		managersClean(target),
		createdOnceEach(w.postgres.ddl(), clients, map[string]string{
			"DATABASE shop_source": "source", "ROLE shop_source": "source",
			"DATABASE shop_target": "target", "ROLE shop_target": "target",
		}),
		dnsStable(w.dns.changes(), dnsBefore, 1),
	)

	t.Run("the target's apps read what the source wrote", func(t *testing.T) {
		t.Skip("TODO: the data step (design step 11, data and backup steps) is not on main yet")
	})
	t.Run("activate moves the shop's alias in DNS once", func(t *testing.T) {
		t.Skip("TODO: the DNS switchover actions (dns-alias, dns-await) are not on main yet")
	})

	// the rollback: nothing to take back in the source, which never changed
	code, output = rp.offline(append(append([]string{"switchover", "rollback", "--in", run, "--identity", rp.identity,
		"--bind", "sourceApi=" + source.Binding, "--bind", "targetApi=" + target.Binding}, plan...), l.steps(engine)...)...)
	t.Log(output)
	if code != 0 {
		t.Fatalf("switchover rollback: exit %d", code)
	}
	if j, err = switchover.ReadJournal(run); err != nil || j.Outcome != switchover.RolledBack {
		t.Fatalf("after the rollback the run is %v (%v)", j.Outcome, err)
	}
	failOn(t, "the rollback", untouchedBy(source, runUser, started), managersClean(source), dnsStable(w.dns.changes(), dnsBefore, 1))

	t.Run("discard removes the target", func(t *testing.T) {
		t.Skip("TODO: switchover discard (design step 12, retire and discard) is not on main yet")
	})
}
