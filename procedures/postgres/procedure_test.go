// Package postgres_test runs the procedures postgres-logical-v2 and -v1 (the chart's recipe postgres) as their steps' Jobs run them:
// each step in its own runtime's unchanged upstream image, as the step's user on a read-only root file system, with the
// runtime's files mounted read-only, the run's /point and /work, its binding's libpq variables and its declared stdin
// and stdout. A source PostgreSQL server and the recovery service's server (the image with its own entrypoint and the
// service's environment) run beside them on a private network.
//
// It needs a container engine with a docker-compatible CLI and pulls the images from their registries, so it runs only
// with YOINK_PROCEDURE_IMAGES=1 (the pipeline's procedures job); DOCKER names another CLI, such as podman.
package postgres_test

import (
	"bytes"
	"cmp"
	"crypto/rand"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/Yoink-Backup/yoink/procedures/internal/recipe"

	"github.com/Yoink-Backup/yoink/internal/containertest"
	"github.com/Yoink-Backup/yoink/internal/replay"
)

type image struct {
	Digest  string `json:"digest"`
	Sources []struct {
		Registry string `json:"registry"`
	} `json:"sources"`
}

func (i image) ref() string {
	for _, s := range i.Sources {
		if s.Registry != "" {
			return s.Registry + "@" + i.Digest
		}
	}
	return ""
}

type runtimeSpec struct {
	Image image `json:"image"`
	Files *struct {
		MountPath string            `json:"mountPath"`
		Items     map[string]string `json:"items"`
	} `json:"files"`
}

type ref struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
}

type action struct {
	Bind    string   `json:"bind"`
	Runtime *ref     `json:"runtimeRef"`
	Exec    []string `json:"exec"`
	Stdin   *struct {
		Artifact string `json:"artifact"`
	} `json:"stdin"`
	Stdout *struct {
		Artifact string `json:"artifact"`
		Discard  bool   `json:"discard"`
		File     string `json:"file"`
	} `json:"stdout"`
	Outputs map[string]struct {
		File string `json:"file"`
	} `json:"outputs"`
}

type procedureSpec struct {
	Runtime   ref `json:"runtimeRef"`
	Artifacts map[string]struct {
		Type string `json:"type"`
		Path string `json:"path"`
	} `json:"artifacts"`
	Actions map[string][]action `json:"actions"`
}

type serviceSpec struct {
	Runtime   ref               `json:"runtimeRef"`
	DataPath  string            `json:"dataPath"`
	Writable  []string          `json:"writablePaths"`
	Env       map[string]string `json:"env"`
	Readiness struct {
		Exec []string `json:"exec"`
	} `json:"readiness"`
}

type catalog struct {
	Runtimes   map[string]runtimeSpec   `json:"sharedRuntimes"`
	Procedures map[string]procedureSpec `json:"sharedProcedures"`
	Services   map[string]serviceSpec   `json:"sharedRecoveryServices"`
}

func readCatalog(t *testing.T) catalog {
	t.Helper()
	raw, err := os.ReadFile(recipe.Path("postgres"))
	if err != nil {
		t.Fatal(err)
	}
	var values struct {
		ProcedureCatalog catalog `json:"procedureCatalog"`
	}
	if err := yaml.Unmarshal(raw, &values); err != nil {
		t.Fatal(err)
	}
	return values.ProcedureCatalog
}

func dockerCLI() string { return cmp.Or(os.Getenv("DOCKER"), "docker") }

func docker(t *testing.T, args ...string) string {
	t.Helper()
	out, err := tryDocker(nil, args...)
	if err != nil {
		t.Fatalf("docker %s: %v", strings.Join(args, " "), err)
	}
	return out
}

func tryDocker(stdin io.Reader, args ...string) (string, error) {
	var stdout, stderr bytes.Buffer
	cmd := exec.Command(dockerCLI(), args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%w\n%s\n%s", err, stdout.String(), stderr.String())
	}
	return strings.TrimSpace(stdout.String()), nil
}

// lab is the procedure's runtimes and the servers its steps reach, on one private network.
type lab struct {
	t       *testing.T
	catalog catalog
	network string
	dir     string
	files   map[string]string // runtime name: the host directory its files are mounted from
	// platform runs the steps and the recovery service as the coordinator does (containertest)
	platform *containertest.Platform
	password string
}

func newLab(t *testing.T) *lab {
	t.Helper()
	l := &lab{t: t, catalog: readCatalog(t), dir: t.TempDir(), files: map[string]string{}, password: rand.Text(), platform: containertest.New(t)}
	for name, rt := range l.catalog.Runtimes {
		if rt.Image.ref() == "" {
			t.Fatalf("runtime %s names no registry", name)
		}
		docker(t, "pull", "--quiet", rt.Image.ref())
		if rt.Files == nil {
			continue
		}
		dir := filepath.Join(l.dir, "files", name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		for file, content := range rt.Files.Items {
			if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0o444); err != nil {
				t.Fatal(err)
			}
		}
		l.files[name] = dir
	}
	l.network = "yoink-procedure-" + strings.ToLower(rand.Text()[:10])
	docker(t, "network", "create", l.network)
	t.Cleanup(func() { _, _ = tryDocker(nil, "network", "rm", "-f", l.network) })
	return l
}

// scratch is a directory of the run's volume, as the step's user may write it; whatever a container wrote there, a
// container removes.
func (l *lab) scratch(name string) string {
	dir := filepath.Join(l.dir, name)
	if err := os.Mkdir(dir, 0o777); err != nil {
		l.t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o777); err != nil {
		l.t.Fatal(err)
	}
	server := l.catalog.Runtimes["postgres-17"].Image.ref()
	l.t.Cleanup(func() {
		_, _ = tryDocker(nil, "run", "--rm", "--network", "none", "-v", dir+":/d", "--entrypoint", "find", server, "/d", "-mindepth", "1", "-delete")
	})
	return dir
}

// server starts a PostgreSQL container of the runtime's image on the lab's network and waits until it is ready.
func (l *lab) server(name string, user string, env map[string]string, readiness []string, tmpfs ...string) string {
	host := name + "-" + strings.ToLower(rand.Text()[:6])
	args := []string{"run", "-d", "--name", host, "--network", l.network}
	if user != "" {
		args = append(args, "--read-only", "--user", user)
	}
	for _, p := range tmpfs {
		args = append(args, "--tmpfs", p+":mode=1777")
	}
	for _, k := range slices.Sorted(maps.Keys(env)) {
		args = append(args, "-e", k+"="+env[k])
	}
	docker(l.t, append(args, l.catalog.Runtimes["postgres-17-server"].Image.ref())...)
	l.t.Cleanup(func() { _, _ = tryDocker(nil, "rm", "-f", "-v", host) })
	deadline := time.Now().Add(2 * time.Minute)
	for {
		// the readiness command, then a query: the image's entrypoint restarts the server once after initdb
		_, err := tryDocker(nil, append([]string{"exec", host}, readiness...)...)
		if err == nil {
			time.Sleep(time.Second)
			if _, err = tryDocker(nil, append([]string{"exec", host}, readiness...)...); err == nil {
				return host
			}
		}
		if time.Now().After(deadline) {
			logs, _ := tryDocker(nil, "logs", host)
			l.t.Fatalf("server %s did not become ready: %v\n%s", host, err, logs)
		}
		time.Sleep(time.Second)
	}
}

// recoveryService starts the server of ClusterRecoveryService source-compatible-postgres as its runtime's image runs
// it: its own entrypoint as the step's user on a read-only root file system, the service's environment with its
// credential, its data and writable paths on private scratch. It returns the binding's libpq variables.
func (l *lab) recoveryService() map[string]string {
	svc := l.catalog.Services["source-compatible-postgres"]
	env := map[string]string{}
	for k, v := range svc.Env {
		env[k] = strings.ReplaceAll(v, "$(credentials.password)", l.password)
	}
	host := "target-" + strings.ToLower(rand.Text()[:6])
	name := l.platform.Start(replay.Container{Image: l.catalog.Runtimes["postgres-17-server"].Image.ref(), Network: l.network, Alias: host,
		Tmpfs: append([]string{svc.DataPath}, svc.Writable...), Secrets: env})
	l.platform.Ready(name, svc.Readiness.Exec, 2*time.Minute)
	return map[string]string{"PGHOST": host, "PGPORT": "5432", "PGDATABASE": "restored", "PGUSER": "restore", "PGPASSWORD": l.password, "PGSSLMODE": "disable"}
}

// sql runs statements as the source server's superuser in one session, psql variables set from vars.
func (l *lab) sql(host, database, statements string, vars ...string) string {
	args := []string{"exec", "-i", host, "psql", "-X", "-At", "-v", "ON_ERROR_STOP=1", "-U", "postgres", "-d", database}
	for i := 0; i+1 < len(vars); i += 2 {
		args = append(args, "--set", vars[i]+"="+vars[i+1])
	}
	out, err := tryDocker(strings.NewReader(statements), args...)
	if err != nil {
		l.t.Fatalf("sql on %s/%s: %v", host, database, err)
	}
	return out
}

// query runs one query through libpq's variables from a client container, as a binding's login.
func (l *lab) query(binding map[string]string, query string) string {
	args := []string{"run", "--rm", "--network", l.network}
	for _, k := range slices.Sorted(maps.Keys(binding)) {
		args = append(args, "-e", k+"="+binding[k])
	}
	args = append(args, "--entrypoint", "psql", l.catalog.Runtimes["postgres-17"].Image.ref(), "-X", "-At", "-v", "ON_ERROR_STOP=1", "-c", query)
	return docker(l.t, args...)
}

// run is a step's run: its /point and /work and its target's database name.
type run struct {
	point, work string
	scalars     map[string]string
}

// step runs one action as its Job runs it: in its runtime's image, as user 65532 on a read-only root file system, the
// runtime's files read-only at their mount path, the run's /point and /work, a private /tmp, the binding's libpq
// variables, its declared stdin and stdout; the image's PATH finds the command.
func (l *lab) step(proc procedureSpec, a action, r run, binding map[string]string) error {
	rtName := proc.Runtime.Name
	if a.Runtime != nil {
		rtName = a.Runtime.Name
	}
	rt, ok := l.catalog.Runtimes[rtName]
	if !ok {
		l.t.Fatalf("no runtime %s", rtName)
	}
	c := replay.Container{Image: rt.Image.ref(), Network: l.network, Tmpfs: []string{"/tmp"}, Workdir: "/work",
		Mounts: []replay.Mount{{Source: r.point, Target: "/point"}, {Source: r.work, Target: "/work"}}}
	if rt.Files != nil {
		c.Mounts = append(c.Mounts, replay.Mount{Source: l.files[rtName], Target: rt.Files.MountPath, ReadOnly: true})
	}
	if a.Bind != "" {
		if binding == nil {
			l.t.Fatalf("step %v binds %s, which the test gives no login", a.Exec, a.Bind)
		}
		c.Secrets = binding
	}
	argv := make([]string, len(a.Exec))
	for i, arg := range a.Exec {
		for k, v := range r.scalars {
			arg = strings.ReplaceAll(arg, "$("+k+")", v)
		}
		argv[i] = arg
	}
	c.Entrypoint, c.Args = argv[0], argv[1:]
	var stdin []byte
	if a.Stdin != nil {
		var err error
		if stdin, err = os.ReadFile(l.hostPath(r, proc.Artifacts[a.Stdin.Artifact].Path)); err != nil {
			return err
		}
	}
	stdout, err := l.platform.Run(c, stdin)
	if err != nil {
		return fmt.Errorf("%v: %w", a.Exec, err)
	}
	if a.Stdout != nil && !a.Stdout.Discard {
		target := a.Stdout.File
		if a.Stdout.Artifact != "" {
			target = proc.Artifacts[a.Stdout.Artifact].Path
		}
		if err := os.WriteFile(l.hostPath(r, target), []byte(stdout), 0o644); err != nil {
			return err
		}
	}
	return nil
}

func (l *lab) hostPath(r run, p string) string {
	if rest, ok := strings.CutPrefix(p, "/point/"); ok {
		return filepath.Join(r.point, rest)
	}
	if rest, ok := strings.CutPrefix(p, "/work/"); ok {
		return filepath.Join(r.work, rest)
	}
	l.t.Fatalf("%s is neither in /point nor in /work", p)
	return ""
}

// phase runs a procedure's phase step by step, each binding's login from bindings; the first failure ends it.
func (l *lab) phase(proc procedureSpec, name string, r run, bindings map[string]map[string]string) error {
	steps := proc.Actions[name]
	if len(steps) == 0 {
		l.t.Fatalf("the procedure has no %s steps", name)
	}
	for i, a := range steps {
		if err := l.step(proc, a, r, bindings[a.Bind]); err != nil {
			return fmt.Errorf("%s step %d: %w", name, i+1, err)
		}
	}
	return nil
}

func (l *lab) newRun(name string) run {
	return run{point: l.scratch(name + "-point"), work: l.scratch(name + "-work"), scalars: map[string]string{"target.database": "restored"}}
}

// intoRun is an into's run of point for the Restore namespace/name, with that Restore's scalars: one that replaces
// nothing.
func intoRun(point run, namespace, name string) run {
	scalars := maps.Clone(point.scalars)
	scalars["restore.namespace"], scalars["restore.name"], scalars["restore.replace"] = namespace, name, "false"
	return run{point: point.point, scalars: scalars}
}

func expect(t *testing.T, found, wanted string) {
	t.Helper()
	if found != wanted {
		t.Fatalf("expected %q, found %q", wanted, found)
	}
}

// the source database's owner: quotes, a semicolon and a comment, which only quoting keeps out of SQL; the store's
// read-only login, which captures it, and another role with a column grant and default privileges
const (
	owner   = `own'er"; DROP DATABASE postgres; --`
	reader  = "shop_readonly"
	auditor = "audit'or"
)

func TestTheProceduresRunEachStepInItsUpstreamImage(t *testing.T) {
	if os.Getenv("YOINK_PROCEDURE_IMAGES") != "1" {
		t.Skip("set YOINK_PROCEDURE_IMAGES=1 to run the procedure in its images")
	}
	l := newLab(t)
	v2, v1 := l.catalog.Procedures["postgres-logical-v2"], l.catalog.Procedures["postgres-logical-v1"]
	// every step runs in the PostgreSQL image or, reading and writing files only, in the Python image
	for name, proc := range map[string]procedureSpec{"v2": v2, "v1": v1} {
		for phase, steps := range proc.Actions {
			for i, a := range steps {
				rt := cmp.Or(a.Runtime, &proc.Runtime).Name
				if rt != "postgres-17" && rt != "python-3" || rt == "python-3" && (a.Bind != "" || a.Stdin != nil) {
					t.Errorf("%s %s step %d runs in %s with binding %q", name, phase, i+1, rt, a.Bind)
				}
			}
		}
	}

	source := l.server("source", "", map[string]string{"POSTGRES_PASSWORD": l.password}, []string{"pg_isready", "-U", "postgres", "-h", "127.0.0.1"})
	l.sql(source, "postgres", `
CREATE ROLE :"owner" LOGIN;
CREATE ROLE :"reader" LOGIN PASSWORD :'password';
CREATE ROLE :"auditor" NOLOGIN;
GRANT pg_read_all_data TO :"reader";
CREATE DATABASE shop OWNER :"owner";
GRANT CONNECT ON DATABASE shop TO :"reader";
-- a chain of grant options against name order: the owner gives zed, zed amy, amy the auditor
CREATE ROLE zed NOLOGIN;
CREATE ROLE amy NOLOGIN;
SET ROLE :"owner";
GRANT CONNECT ON DATABASE shop TO zed WITH GRANT OPTION;
SET ROLE zed;
GRANT CONNECT ON DATABASE shop TO amy WITH GRANT OPTION;
SET ROLE amy;
GRANT CONNECT ON DATABASE shop TO :"auditor";
RESET ROLE;
CREATE ROLE "web owner" LOGIN PASSWORD :'password';
-- the web store's reader, whose default privileges the store's provisioner gives as the owner login
CREATE ROLE web_reader NOLOGIN;
CREATE DATABASE web OWNER "web owner";
REVOKE ALL ON DATABASE web FROM PUBLIC;
CREATE ROLE restore LOGIN;
CREATE DATABASE legacy OWNER restore;
`, "owner", owner, "reader", reader, "auditor", auditor, "password", l.password)
	l.sql(source, "shop", `
SET ROLE :"owner";
CREATE EXTENSION hstore VERSION '1.7';
CREATE TABLE items (id serial PRIMARY KEY, tags hstore, note text);
INSERT INTO items (tags, note) VALUES ('colour => blue', 'first'), ('colour => red', E'tab\tand newline\n');
GRANT SELECT (id) ON items TO :"auditor";
ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT SELECT ON TABLES TO :"auditor";
RESET ROLE;
CREATE TABLE migrations (version integer PRIMARY KEY);
INSERT INTO migrations VALUES (1), (2);
`, "owner", owner, "auditor", auditor)
	l.sql(source, "legacy", `SET ROLE restore; CREATE TABLE notes (id integer PRIMARY KEY, body text); INSERT INTO notes VALUES (1, 'kept');`)
	login := func(database, user string) map[string]string {
		return map[string]string{"PGHOST": source, "PGPORT": "5432", "PGDATABASE": database, "PGUSER": user, "PGPASSWORD": l.password, "PGSSLMODE": "disable"}
	}

	// v2: capture by the read-only login, restore into the recovery service's empty server, verify
	point := l.newRun("capture")
	if err := l.phase(v2, "capture", point, map[string]map[string]string{"sourceReader": login("shop", reader)}); err != nil {
		t.Fatal(err)
	}
	for _, artifact := range v2.Artifacts {
		if info, err := os.Stat(l.hostPath(point, artifact.Path)); err != nil || info.Size() == 0 {
			t.Fatalf("the capture left no %s: %v", artifact.Path, err)
		}
	}
	target := l.recoveryService()
	target2 := map[string]map[string]string{"targetWriter": target, "targetReader": target}
	restore := run{point: point.point, work: l.scratch("restore-work"), scalars: point.scalars}
	if err := l.phase(v2, "restore", restore, target2); err != nil {
		t.Fatal(err)
	}
	if err := l.phase(v2, "verify", restore, target2); err != nil {
		t.Fatal(err)
	}
	expect(t, l.query(target, "SELECT tags -> 'colour' FROM items ORDER BY id"), "blue\nred")
	expect(t, l.query(target, "SELECT pg_get_userbyid(datdba) FROM pg_database WHERE datname = 'restored'"), owner)
	expect(t, l.query(target, "SELECT extversion FROM pg_extension WHERE extname = 'hstore'"), "1.7")
	expect(t, l.query(target, "SELECT count(*) FROM pg_roles WHERE rolname IN ('shop_readonly', 'audit''or') AND NOT rolcanlogin"), "2")
	// a copy whose privileges differ from the point's fails the verify
	l.query(target, `GRANT SELECT (note) ON items TO "audit'or"`)
	if err := l.phase(v2, "verify", run{point: point.point, work: l.scratch("verify-work"), scalars: point.scalars}, target2); err == nil {
		t.Fatal("the verify passed a copy with another column grant")
	}

	// into: the point into another existing, empty store as its owner login; then the check of its contents
	web := login("web", "web owner")
	owned := map[string]map[string]string{"targetOwner": web}
	// a function the store's owner made before: no relation, so the store counts as empty, and not the Restore's to remove
	l.query(web, "CREATE FUNCTION kept() RETURNS integer LANGUAGE sql AS 'SELECT 1'")
	// the provisioner's default privileges for the store's reader, owned by the owner login: a default ACL, which no
	// restore writes and none may drop
	l.query(web, "ALTER DEFAULT PRIVILEGES GRANT SELECT ON TABLES TO web_reader")
	first, second := intoRun(point, "shop", "move"), intoRun(point, "shop", "move-2")
	// an attempt that ends after its restore, as when a later check fails, leaves the store full
	first.work = l.scratch("into-attempt")
	for i, a := range v2.Actions["into"][:2] {
		if err := l.step(v2, a, first, web); err != nil {
			t.Fatalf("into step %d: %v", i+1, err)
		}
	}
	// another Restore is refused before it writes anything
	second.work = l.scratch("into-other")
	if err := l.step(v2, v2.Actions["into"][0], second, web); err == nil {
		t.Fatal("the into's first step accepted a store another Restore wrote")
	}
	expect(t, l.query(web, "SELECT count(*) FROM items"), "2")
	// the same Restore, made anew, empties what its earlier attempt wrote and restores again
	into := intoRun(point, "shop", "move")
	into.work = l.scratch("into-work")
	if err := l.phase(v2, "into", into, owned); err != nil {
		t.Fatal(err)
	}
	checked := []string{}
	for _, name := range []string{"tables", "rows", "sequences"} {
		b, err := os.ReadFile(filepath.Join(into.work, name))
		if err != nil {
			t.Fatal(err)
		}
		checked = append(checked, string(b))
	}
	expect(t, strings.Join(checked, " "), "2 4 1")
	expect(t, l.query(web, "SELECT pg_get_userbyid(relowner) FROM pg_class WHERE relname = 'items'"), "web owner")
	// what the owner made before stays, and the Restore's claim on the store goes once its contents are checked
	expect(t, l.query(web, "SELECT kept(), to_regnamespace('yoink_into') IS NULL"), "1|t")
	// a store that holds relations is refused before anything is written, also by the Restore that wrote them
	again := intoRun(point, "shop", "move")
	again.work = l.scratch("into-again")
	if err := l.step(v2, v2.Actions["into"][0], again, web); err == nil {
		t.Fatal("the into's first step accepted a store with relations")
	}
	// a Restore that replaces what the store holds, as a switchover's rerun makes, drops every object the owner login
	// owns there, also what the store's app wrote after the earlier restore, and restores again
	l.query(web, "CREATE TABLE written_by_the_app (id integer); INSERT INTO items (id) SELECT max(id) + 1 FROM items")
	replacing := intoRun(point, "shop", "rerun")
	replacing.scalars["restore.replace"] = "true"
	replacing.work = l.scratch("into-replace")
	if err := l.phase(v2, "into", replacing, owned); err != nil {
		t.Fatal(err)
	}
	expect(t, l.query(web, "SELECT count(*), to_regclass('written_by_the_app') IS NULL, to_regnamespace('yoink_into') IS NULL FROM items"), "2|t|t")
	// the provisioner's default privileges for the reader stay, a kind of object no restore writes; the owner's function,
	// which a restore could have written, goes with what the restores wrote
	expect(t, l.query(web, "SELECT (SELECT count(*) FROM pg_default_acl WHERE pg_get_userbyid(defaclrole) = 'web owner'), to_regproc('kept') IS NULL"), "1|t")
	// a replacing Restore stopped after its restore is replaced alike by the next one
	interrupted := intoRun(point, "shop", "rerun-2")
	interrupted.scalars["restore.replace"] = "true"
	interrupted.work = l.scratch("into-replace-interrupted")
	for i, a := range v2.Actions["into"][:2] {
		if err := l.step(v2, a, interrupted, web); err != nil {
			t.Fatalf("replacing into step %d: %v", i+1, err)
		}
	}
	last := intoRun(point, "shop", "rerun-3")
	last.scalars["restore.replace"] = "true"
	last.work = l.scratch("into-replace-last")
	if err := l.phase(v2, "into", last, owned); err != nil {
		t.Fatal(err)
	}
	expect(t, l.query(web, "SELECT count(*), to_regnamespace('yoink_into') IS NULL FROM items"), "2|t")

	// every kind of object a restore can write as its login, a publication and a language among them, in a point an into
	// writes twice into one store, retried and replaced: a superuser login restores it, as only a superuser creates a
	// language, one that is not the bootstrap superuser, whose objects PostgreSQL records no owner of
	l.sql(source, "postgres", `
CREATE ROLE "extras owner" SUPERUSER LOGIN PASSWORD :'password';
CREATE DATABASE extras;
CREATE DATABASE extras_target OWNER "extras owner";
`, "password", l.password)
	l.sql(source, "extras", `
CREATE TABLE things (id integer PRIMARY KEY);
INSERT INTO things VALUES (1);
CREATE PUBLICATION things_published FOR TABLE things;
CREATE FUNCTION sample_handler() RETURNS language_handler LANGUAGE C AS '$libdir/plpgsql', 'plpgsql_call_handler';
CREATE TRUSTED LANGUAGE plsample HANDLER sample_handler;
CREATE FUNCTION one() RETURNS integer LANGUAGE plsample AS 'begin return 1; end';
`)
	extras := l.newRun("extras-capture")
	if err := l.phase(v2, "capture", extras, map[string]map[string]string{"sourceReader": login("extras", "postgres")}); err != nil {
		t.Fatal(err)
	}
	superuser := login("extras_target", "extras owner")
	interruptedExtras := intoRun(extras, "shop", "extras")
	interruptedExtras.work = l.scratch("extras-attempt")
	for i, a := range v2.Actions["into"][:2] {
		if err := l.step(v2, a, interruptedExtras, superuser); err != nil {
			t.Fatalf("extras into step %d: %v", i+1, err)
		}
	}
	// in this order: the into without replace needs the database the interrupted attempt left, which the replacing one
	// fills
	for _, into := range []struct{ name, replace string }{{"extras", "false"}, {"extras-replaced", "true"}} {
		name, replace := into.name, into.replace
		again := intoRun(extras, "shop", name)
		again.scalars["restore.replace"] = replace
		again.work = l.scratch(name + "-into")
		if err := l.phase(v2, "into", again, map[string]map[string]string{"targetOwner": superuser}); err != nil {
			t.Fatalf("the into %s (replace %s): %v", name, replace, err)
		}
		expect(t, l.query(superuser, "SELECT one(), (SELECT count(*) FROM pg_publication), (SELECT count(*) FROM things)"), "1|1|1")
	}
	// the drop knows every kind of object of a database that has an owner: each catalog with an owner column, a large
	// object's owner in its metadata and its dependencies under pg_largeobject
	raw, err := os.ReadFile("into.sql")
	if err != nil {
		t.Fatal(err)
	}
	listed := regexp.MustCompile(`'pg_catalog\.(pg_[a-z_]+)'`).FindAllStringSubmatch(strings.SplitN(strings.SplitN(string(raw), "droppable regclass[]", 2)[1], "]::regclass[]", 2)[0], -1)
	var droppable []string
	for _, m := range listed {
		droppable = append(droppable, m[1])
	}
	slices.Sort(droppable)
	owners := strings.Split(l.query(superuser, `SELECT string_agg(CASE c.relname WHEN 'pg_largeobject_metadata' THEN 'pg_largeobject' ELSE c.relname::text END, ',' ORDER BY 1)
FROM pg_class c WHERE c.relnamespace = 'pg_catalog'::regnamespace AND c.relkind = 'r' AND NOT c.relisshared
AND EXISTS (SELECT FROM pg_attribute a WHERE a.attrelid = c.oid AND a.attnum > 0 AND a.attname LIKE '%owner')`), ",")
	slices.Sort(owners)
	if !slices.Equal(droppable, owners) {
		t.Errorf("into.sql drops the kinds %v, the catalogs with an owner are %v", droppable, owners)
	}

	// v1: a point of the archive alone restores without a bootstrap and verifies without metadata
	legacy := l.newRun("legacy")
	if err := l.phase(v1, "capture", legacy, map[string]map[string]string{"sourceReader": login("legacy", reader)}); err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(legacy.point); len(entries) != 1 {
		t.Fatalf("a v1 point holds the archive alone: %v", entries)
	}
	old := l.recoveryService()
	oldReader := maps.Clone(old)
	oldReader["PGDATABASE"] = "unused_default"
	oldTarget := map[string]map[string]string{"targetWriter": old, "targetReader": oldReader}
	legacy.work = l.scratch("legacy-restore")
	if err := l.phase(v1, "restore", legacy, oldTarget); err != nil {
		t.Fatal(err)
	}
	if err := l.phase(v1, "verify", legacy, oldTarget); err != nil {
		t.Fatal(err)
	}
	expect(t, l.query(old, "SELECT body FROM notes"), "kept")
	l.query(old, "ALTER TABLE notes RENAME TO inventory;")
	if err := l.phase(v1, "restore", legacy, oldTarget); err == nil {
		t.Error("legacy restore accepted an occupied target")
	}
	expect(t, l.query(old, "SELECT body, to_regclass('notes') IS NULL FROM inventory"), "kept|t")
}
