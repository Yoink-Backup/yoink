package e2e_test

import (
	"errors"
	"flag"
	"os"
	"path/filepath"
	"regexp"
	"slices"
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
	"../../../procedures/switchover/dns/manifests.yaml",
	"../../../procedures/switchover/git/manifests.yaml",
	clusterStateManifests,
}

// planFiles writes a plan of testdata with the lab's network, the values for its other $(<name>)s and the rig's
// policy beside it, and returns the files every switchover command takes.
func (l *lab) planFiles(name string, values map[string]string) []string {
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
	text := strings.ReplaceAll(string(raw), "$(NETWORK)", l.network)
	for k, v := range values {
		text = strings.ReplaceAll(text, "$("+k+")", v)
	}
	plan := l.writeFile(filepath.Join("plans", name, "plan.yaml"), text)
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

// review splits the output of switchover plan into the review document, without what differs between runs (the
// classify replay's log before it, digests and the lab's network), and its object classes, whose counts of what the
// clusters' controllers made vary with their timing: class name to the fields of its line.
func (l *lab) review(out string) (string, map[string][]string) {
	l.t.Helper()
	start := strings.Index(out, "SwitchoverPlan ")
	if start < 0 {
		l.t.Fatalf("no review in the output:\n%s", out)
	}
	out = regexp.MustCompile(`sha256:[0-9a-f]{64}`).ReplaceAllString(out[start:], "sha256:<digest>")
	out = strings.ReplaceAll(out, l.network, "<network>")
	head, classes, found := strings.Cut(out, "object classes (classify):\n")
	if !found {
		l.t.Fatalf("no object classes in the review:\n%s", out)
	}
	byClass := map[string][]string{}
	for _, line := range strings.Split(classes, "\n") {
		if strings.HasPrefix(line, "    ") || strings.TrimSpace(line) == "" {
			continue
		}
		if !strings.HasPrefix(line, "  ") {
			break
		}
		f := strings.Fields(line)
		byClass[f[0]] = f[1:]
	}
	return head, byClass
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
// restores the signing key alone, finds no external name both clusters hold, moves the shop's alias to the target's
// name, verifies that nothing changed the restored objects, and rolls back, which moves the alias back; the source
// never changes. Its discard then removes the target's database and role through the target's own Argo CD.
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
	// the shop's alias, which no cluster publishes: the owner of the traffic switch points it at the source's name
	const alias = "shop." + zone
	w.dns.set(alias, "CNAME", sourceDef.Host+".")
	rp := l.newRepo(w.objects)
	rp.capture(source, "20261130t120000z")
	point := rp.restore()

	// the plan's review: what the restore takes and leaves to the target's own Argo CD
	plan := l.planFiles("fresh", map[string]string{"DNS": w.dns.IP})
	engine := filepath.Base(l.engine.Program)
	code, review := rp.offline(append(append([]string{"switchover", "plan", "--point", point}, plan...), l.steps(engine)...)...)
	if code != 0 {
		t.Fatalf("switchover plan: exit %d\n%s", code, review)
	}
	head, classes := l.review(review)
	golden(t, "fresh/plan.golden", head)
	// the restore takes the signing key alone, the source's database and role are bindings the target makes anew, and
	// the rig's policy leaves no object nobody's
	for class, want := range map[string]string{
		"carried":   "1 core/secrets=1",
		"binding":   "2 postgresql.sql.crossplane.io/databases=1 postgresql.sql.crossplane.io/roles=1",
		"identity":  "0",
		"unmatched": "0",
	} {
		if got := strings.Join(classes[class], " "); got != want {
			t.Errorf("class %s is %q, not %q\n%s", class, got, want, review)
		}
	}
	if t.Failed() {
		t.FailNow()
	}

	// the run, up to verify
	dnsBefore := len(w.dns.changes())
	started := time.Now()
	run := filepath.Join(l.dir, "run")
	if err := os.Mkdir(run, 0o700); err != nil {
		t.Fatal(err)
	}
	binds := []string{"--bind", "sourceApi=" + source.Binding, "--bind", "targetApi=" + target.Binding,
		"--bind", "dnsKey=" + w.dns.binding(), "--bind", "configRepository=" + w.git.binding()}
	command := func(verb string, extra ...string) []string {
		args := append([]string{"switchover", verb, "--in", run, "--identity", rp.identity}, binds...)
		return append(append(append(args, extra...), plan...), l.steps(engine)...)
	}
	code, output := rp.offline(command("run")...)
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
	afterRun := len(w.dns.changes())

	t.Run("the target's apps read what the source wrote", func(t *testing.T) {
		t.Skip("TODO: the data step (design step 11, data and backup steps) is not on main yet")
	})
	t.Run("activate moves the shop's alias in DNS once", func(t *testing.T) {
		if got := w.dns.records(alias, "CNAME"); !slices.Equal(got, []string{targetDef.Host + "."}) {
			t.Errorf("after the run %s is %v, not the target's name", alias, got)
		}
		failOn(t, "the run", changedOnce(w.dns.changes()[:afterRun], dnsBefore, alias, targetDef.Host+"."))
	})

	// the rollback: nothing to take back in the source, which never changed
	code, output = rp.offline(command("rollback")...)
	t.Log(output)
	if code != 0 {
		t.Fatalf("switchover rollback: exit %d", code)
	}
	if j, err = switchover.ReadJournal(run); err != nil || j.Outcome != switchover.RolledBack {
		t.Fatalf("after the rollback the run is %v (%v)", j.Outcome, err)
	}
	failOn(t, "the rollback", untouchedBy(source, runUser, started), managersClean(source),
		dnsStable(w.dns.changes(), afterRun, 1), changedOnce(w.dns.changes(), afterRun, alias, sourceDef.Host+"."))

	t.Run("discard removes the target", func(t *testing.T) {
		// the built-in confirmation before discard, given ahead with the run's ID
		code, output := rp.offline(command("discard", "--confirm", "discard.database="+j.ID)...)
		t.Log(output)
		if code != 0 {
			t.Fatalf("switchover discard: exit %d", code)
		}
		if j, err := switchover.ReadJournal(run); err != nil || j.Outcome != switchover.Discarded {
			t.Fatalf("after the discard the run is %v (%v)", j.Outcome, err)
		}
		// crossplane.io drops each once Argo CD pruned it
		err := waitFor(ctx, "the target's database and role dropped", 3*time.Minute, func() error {
			if v := droppedOnceBy(w.postgres.ddl(), clients, map[string]string{"DATABASE shop_target": "target", "ROLE shop_target": "target"}); len(v) > 0 {
				return errors.New(strings.Join(v, "; "))
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		failOn(t, "the discard",
			droppedOnceBy(w.postgres.ddl(), clients, map[string]string{"DATABASE shop_target": "target", "ROLE shop_target": "target"},
				"DATABASE shop_source", "ROLE shop_source"),
			untouchedBy(source, runUser, started),
			managersClean(source),
		)
	})
}
