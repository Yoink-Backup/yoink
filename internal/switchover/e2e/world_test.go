package e2e_test

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/s3"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// world is what lies outside both clusters.
type world struct {
	postgres *postgres
	objects  *objectStore
	dns      *dnsServer
	git      *gitServer
}

// startWorld starts the outside world and waits until every part of it serves.
func (l *lab) startWorld() *world {
	l.t.Helper()
	l.pull(postgresImage, objectStoreImage, awsCLIImage, dnsImage, gitImage)
	w := &world{postgres: l.startPostgres(), objects: l.startObjectStore(), dns: l.startDNS(), git: l.startGit()}
	ctx := l.t.Context()
	l.parallel(
		func() error { return w.postgres.ready(ctx) },
		func() error { return w.objects.ready(ctx) },
		func() error { return w.dns.ready(ctx) },
		func() error { return w.git.ready(ctx) },
	)
	w.objects.makeBucket(repositoryBucket)
	return w
}

// ---- PostgreSQL ----

// postgres is the PostgreSQL server whose databases and roles the clusters' SQL providers manage. It logs every
// schema change (log_statement=ddl) with the client's address, so that a test can tell which cluster made it.
type postgres struct {
	l         *lab
	container string
	IP        string
	Password  string
}

func (l *lab) startPostgres() *postgres {
	l.t.Helper()
	p := &postgres{l: l, Password: "pg-" + randomSuffix()}
	p.container = l.start("postgres", "--env", "POSTGRES_PASSWORD="+p.Password, postgresImage,
		"postgres", "-c", "log_statement=ddl", "-c", "log_line_prefix=%n|%r|%u|%d|")
	p.IP = l.ip(p.container)
	return p
}

func (p *postgres) ready(ctx context.Context) error {
	return waitFor(ctx, "PostgreSQL ready", 2*time.Minute, func() error {
		_, err := p.l.try("", "exec", p.container, "pg_isready", "-q", "-h", "127.0.0.1", "-U", "postgres")
		return err
	})
}

// ddlStatement is one schema change of PostgreSQL's statement log.
type ddlStatement struct {
	At      time.Time
	Client  string // the client's address, without its port
	User    string
	SQL     string
	Refused bool // PostgreSQL logged an error for it: it changed nothing
}

// ddlLine is a statement line of log_line_prefix=%n|%r|%u|%d|: the epoch, the client's host and port, user, database,
// and the statement as the simple or the extended protocol logs it.
var ddlLine = regexp.MustCompile(`^(\d+\.\d+)\|([^|(]*)(\(\d+\))?\|([^|]*)\|[^|]*\|\s*LOG:\s+(?:statement|execute [^:]*): (.*)$`)

// errorLine is an error of one connection, which refuses the statement that connection sent last.
var errorLine = regexp.MustCompile(`^\d+\.\d+\|([^|]*)\|[^|]*\|[^|]*\|\s*ERROR:`)

// ddl is every schema change since the server started, oldest first.
func (p *postgres) ddl() []ddlStatement {
	return schemaChanges(p.l.logs(p.container))
}

// schemaChanges are the schema changes of a statement log, oldest first, each marked refused when its connection
// logged an error for it.
func schemaChanges(log string) []ddlStatement {
	var out []ddlStatement
	last := map[string]int{} // host(port) -> its last statement in out
	for _, line := range strings.Split(log, "\n") {
		line = strings.TrimSpace(line)
		if m := errorLine.FindStringSubmatch(line); m != nil {
			if i, ok := last[m[1]]; ok {
				out[i].Refused = true
				delete(last, m[1])
			}
			continue
		}
		m := ddlLine.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		var sec, ms int64
		_, _ = fmt.Sscanf(m[1], "%d.%d", &sec, &ms)
		last[m[2]+m[3]] = len(out)
		out = append(out, ddlStatement{At: time.Unix(sec, ms*int64(time.Millisecond)), Client: m[2], User: m[4], SQL: m[5]})
	}
	return out
}

// ---- object store ----

// repositoryBucket is the bucket of the source's backup repository, in region-a.
const repositoryBucket = "repo-region-a"

// objectStore is the S3 object store, versitygw's POSIX gateway with its root key. It logs every request to its
// standard output, which is its access log.
type objectStore struct {
	l         *lab
	container string
	IP        string
	// Endpoint is the store's base URL as the workstation reaches it, on a published port of the loopback address.
	Endpoint string
	Key      store.Credentials
}

func (l *lab) startObjectStore() *objectStore {
	l.t.Helper()
	o := &objectStore{l: l, Key: store.Credentials{AccessKey: "root", SecretKey: "root-" + randomSuffix()}}
	o.container = l.start("objects", "--tmpfs", "/data", "--tmpfs", "/versions", "--publish", "127.0.0.1::7070",
		"--env", "ROOT_ACCESS_KEY="+o.Key.AccessKey, "--env", "ROOT_SECRET_KEY="+o.Key.SecretKey, "--env", "VGW_BACKEND=posix",
		"--env", "VGW_BACKEND_ARG=/data", "--env", "VGW_VERSIONING_DIR=/versions", "--env", "VGW_PORT=:7070",
		"--env", "VGW_HEALTH=/health", "--env", "VGW_REGION=region-a", objectStoreImage)
	o.IP = l.ip(o.container)
	o.Endpoint = "http://" + strings.Fields(l.run("port", o.container, "7070"))[0]
	return o
}

func (o *objectStore) ready(ctx context.Context) error {
	return waitFor(ctx, "the object store ready", time.Minute, func() error {
		resp, err := http.Get(o.Endpoint + "/health")
		if err != nil {
			return err
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("health: %s", resp.Status)
		}
		return nil
	})
}

// makeBucket creates a bucket with the AWS command line's upstream image.
func (o *objectStore) makeBucket(name string) {
	o.l.t.Helper()
	o.l.run("run", "--rm", "--network", o.l.network, "--env", "AWS_ACCESS_KEY_ID="+o.Key.AccessKey, "--env", "AWS_SECRET_ACCESS_KEY="+o.Key.SecretKey,
		"--env", "AWS_DEFAULT_REGION=region-a", awsCLIImage, "--endpoint-url", "http://objects:7070", "s3api", "create-bucket", "--bucket", name,
		"--create-bucket-configuration", "LocationConstraint=region-a")
}

// client is a client of the store with key, buckets addressed by path.
func (o *objectStore) client(key store.Credentials) *s3.Client {
	return s3.New("region-a", func(bucket string) string { return o.Endpoint + "/" + bucket }, key)
}

// put writes one object into the repository bucket, as a seal does.
func (o *objectStore) put(ctx context.Context, key string, body []byte) error {
	return o.client(o.Key).Put(ctx, repositoryBucket, key, body, map[string]string{s3.HeaderChecksum: store.Checksum(body)})
}

// ---- DNS ----

// zone is the DNS zone the clusters' external-dns publish their names in.
const zone = "example.test"

// dnsServer is the zone's authoritative server, BIND, which takes updates signed with the TSIG key and logs each change
// with the client's address.
type dnsServer struct {
	l         *lab
	container string
	IP        string
	KeyName   string
	Secret    string
}

func (l *lab) startDNS() *dnsServer {
	l.t.Helper()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		l.t.Fatal(err)
	}
	d := &dnsServer{l: l, KeyName: "switchover", Secret: base64.StdEncoding.EncodeToString(key)}
	dir := filepath.Join(l.dir, "dns")
	if err := os.MkdirAll(dir, 0o777); err != nil {
		l.t.Fatal(err)
	}
	// named runs as its own user and writes the zone's journal next to it
	if err := os.Chmod(dir, 0o777); err != nil {
		l.t.Fatal(err)
	}
	conf := fmt.Sprintf(`key %q { algorithm hmac-sha256; secret %q; };
options { directory "/zones"; listen-on { any; }; listen-on-v6 { none; }; recursion no; allow-query { any; }; dnssec-validation no; };
zone %q { type primary; file "/zones/zone"; allow-update { key %q; }; allow-transfer { key %q; }; };
`, d.KeyName, d.Secret, zone, d.KeyName, d.KeyName)
	zoneFile := fmt.Sprintf("$TTL 30\n@ IN SOA ns.%s. admin.%s. 1 30 30 300 30\n@ IN NS ns.%s.\nns IN A 127.0.0.1\n", zone, zone, zone)
	for name, content := range map[string]string{"named.conf": conf, "zone": zoneFile} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o666); err != nil {
			l.t.Fatal(err)
		}
		if err := os.Chmod(filepath.Join(dir, name), 0o666); err != nil {
			l.t.Fatal(err)
		}
	}
	d.container = l.start("dns", "--volume", dir+":/zones", "--entrypoint", "named", dnsImage, "-g", "-c", "/zones/named.conf", "-u", "bind")
	d.IP = l.ip(d.container)
	l.t.Cleanup(func() {
		if l.t.Failed() {
			l.t.Logf("dns's last log lines without zone transfers:\n%s", lastLines(withoutTransfers(l.logs(d.container)), 40))
		}
	})
	return d
}

// withoutTransfers drops the zone transfers external-dns asks for at every interval from a log of the DNS server.
func withoutTransfers(log string) string {
	var kept []string
	for _, line := range strings.Split(log, "\n") {
		if !strings.Contains(line, "transfer of ") {
			kept = append(kept, line)
		}
	}
	return strings.Join(kept, "\n")
}

func (d *dnsServer) ready(ctx context.Context) error {
	return waitFor(ctx, "the DNS server ready", time.Minute, func() error {
		out, err := d.l.try("", "exec", d.container, "dig", "+short", "@127.0.0.1", "ns."+zone)
		if err == nil && strings.TrimSpace(out) != "127.0.0.1" {
			err = fmt.Errorf("ns.%s is %q", zone, out)
		}
		return err
	})
}

// resolve is a name's A records, as the server answers them now.
func (d *dnsServer) resolve(name string) []string {
	d.l.t.Helper()
	return d.records(name, "A")
}

// records is a name's records of one type, as the server answers them now.
func (d *dnsServer) records(name, rtype string) []string {
	d.l.t.Helper()
	out, err := d.l.try("", "exec", d.container, "dig", "+short", "@127.0.0.1", name, rtype)
	if err != nil {
		d.l.t.Fatal(err)
	}
	return strings.Fields(out)
}

// set replaces a name's record set of one type by one value with a signed update, as the owner of a record that no
// cluster publishes does.
func (d *dnsServer) set(name, rtype, value string) {
	d.l.t.Helper()
	update := fmt.Sprintf("server 127.0.0.1\nzone %s\nupdate delete %s %s\nupdate add %s 30 %s %s\nsend\n", zone, name, rtype, name, rtype, value)
	if _, err := d.l.try(update, "exec", "-i", d.container, "nsupdate", "-y", "hmac-sha256:"+d.KeyName+":"+d.Secret); err != nil {
		d.l.t.Fatal(err)
	}
}

// binding is a directory of the binding format dns-tsig with the zone's key.
func (d *dnsServer) binding() string {
	d.l.t.Helper()
	dir := filepath.Join(d.l.dir, "dns-binding")
	for name, content := range map[string]string{"name": d.KeyName, "algorithm": "hmac-sha256", "secret": d.Secret} {
		d.l.writeFile(filepath.Join("dns-binding", name), content)
	}
	return dir
}

// dnsChange is one RR change of the update log.
type dnsChange struct {
	Message string // the update message that made the change, the same for every change one message makes
	Client  string // the client's address
	Name    string
	Type    string
	Op      string // "add" or "delete"
	Value   string
}

// BIND's log lines of one signed update message: the approval of its signature, then a line per change it makes:
//
//	client @0x... 192.0.2.5#4711/key switchover: signer "switchover" approved
//	client @0x... 192.0.2.5#4711/key switchover: updating zone 'example.test/IN': adding an RR at 'a.example.test' A 192.0.2.1
//	client @0x... 192.0.2.5#4711/key switchover: updating zone 'example.test/IN': deleting rrset at 'a.example.test' A
var (
	updateClient = regexp.MustCompile(`^(\S+ \S+) client (@0x[0-9a-f]+) (([0-9.]+)#\d+)\S* \S+: (.*)$`)
	updateChange = regexp.MustCompile(`^updating zone '[^']*': (adding an RR|deleting an RR|deleting rrset) at '([^']+)' (\S+)\s*(.*)$`)
)

// changes is every change the zone took since the server started, oldest first.
func (d *dnsServer) changes() []dnsChange {
	return parseChanges(d.l.logs(d.container))
}

// parseChanges is every change of a DNS server's log, oldest first, each with the update message that made it. The
// server logs each change on a line of its own with the time it logged that line, and reuses a client's handle for
// later connections, so neither tells one message from the next: a message starts at the approval of its signature,
// and the changes logged for that connection (handle, address and port) after it are its own.
func parseChanges(log string) []dnsChange {
	var out []dnsChange
	messages := map[string]string{} // connection -> its current message
	count := 0
	for _, line := range strings.Split(log, "\n") {
		m := updateClient.FindStringSubmatch(strings.TrimSpace(line))
		if m == nil {
			continue
		}
		connection := m[2] + " " + m[3]
		start := func() { count++; messages[connection] = fmt.Sprintf("update %d, %s %s", count, m[1], m[2]) }
		if strings.HasPrefix(m[5], "signer ") && strings.HasSuffix(m[5], " approved") {
			start()
			continue
		}
		c := updateChange.FindStringSubmatch(m[5])
		if c == nil {
			continue
		}
		if messages[connection] == "" { // an unsigned message, which the rig's server refuses
			start()
		}
		op := "delete"
		if c[1] == "adding an RR" {
			op = "add"
		}
		out = append(out, dnsChange{Message: messages[connection], Client: m[4], Name: strings.TrimSuffix(c[2], "."), Type: c[3], Op: op,
			Value: strings.TrimSpace(c[4])})
	}
	return out
}

// ---- Git ----

// gitServer is the Git server with the configuration repository, Gitea; its one user owns the repository, which anyone
// reads.
type gitServer struct {
	l         *lab
	container string
	IP        string
	user      string
	password  string
}

func (l *lab) startGit() *gitServer {
	l.t.Helper()
	g := &gitServer{l: l, user: "config", password: "git-" + randomSuffix()}
	g.container = l.start("git", "--env", "GITEA__security__INSTALL_LOCK=true", "--env", "GITEA__database__DB_TYPE=sqlite3",
		"--env", "GITEA__repository__ENABLE_PUSH_CREATE_USER=true", "--env", "GITEA__repository__DEFAULT_PUSH_CREATE_PRIVATE=false",
		"--env", "GITEA__service__DISABLE_REGISTRATION=true", "--env", "GITEA__server__ROOT_URL=http://git:3000/", gitImage)
	g.IP = l.ip(g.container)
	return g
}

func (g *gitServer) ready(ctx context.Context) error {
	err := waitFor(ctx, "the Git server ready", 2*time.Minute, func() error {
		_, err := g.l.try("", "exec", g.container, "wget", "-q", "-O", "/dev/null", "http://127.0.0.1:3000/api/healthz")
		return err
	})
	if err != nil {
		return err
	}
	_, err = g.l.try("", "exec", g.container, "gitea", "admin", "user", "create", "--admin", "--username", g.user, "--password", g.password,
		"--email", g.user+"@example.com", "--must-change-password=false")
	return err
}

// RepoURL is the configuration repository's URL as the clusters' Pods reach it.
func (g *gitServer) RepoURL() string { return "http://" + g.IP + ":3000/" + g.user + "/config.git" }

// binding is a directory of the binding format git-https with the account that pushes the configuration repository.
func (g *gitServer) binding() string {
	g.l.t.Helper()
	for name, content := range map[string]string{"url": g.RepoURL(), "username": g.user, "password": g.password} {
		g.l.writeFile(filepath.Join("git-binding", name), content)
	}
	return filepath.Join(g.l.dir, "git-binding")
}

// push commits the directory's tree as the repository's next commit on main and returns the commit.
func (g *gitServer) push(dir, message string) string {
	g.l.t.Helper()
	const work = "/tmp/config"
	g.l.run("exec", g.container, "sh", "-c", "rm -rf "+work+" && mkdir -p "+work)
	// a tar on standard input, so that the files belong to the server's user, who commits them
	if _, err := g.l.try(tarOf(g.l.t, dir), "exec", "-i", g.container, "tar", "-x", "-C", work); err != nil {
		g.l.t.Fatal(err)
	}
	script := `set -e
cd ` + work + `
export HOME=/tmp
git init -q -b main
git remote add origin "http://$GIT_USER:$GIT_PASSWORD@127.0.0.1:3000/$GIT_USER/config.git"
if git fetch -q origin main 2>/dev/null; then git reset -q --soft FETCH_HEAD; fi
git add -A
git -c user.name=config -c user.email=config@example.com commit -q --allow-empty -m "$MESSAGE"
git push -q origin HEAD:main
git rev-parse HEAD`
	out := g.l.run("exec", "--env", "GIT_USER="+g.user, "--env", "GIT_PASSWORD="+g.password, "--env", "MESSAGE="+message, g.container, "sh", "-c", script)
	return strings.TrimSpace(lastLines(out, 1))
}

// tarOf is a tar of the directory's files, by their paths below it.
func tarOf(t *testing.T, dir string) string {
	t.Helper()
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		body, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		if err := tw.WriteHeader(&tar.Header{Name: filepath.ToSlash(rel), Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
			return err
		}
		_, err = tw.Write(body)
		return err
	})
	if err != nil || tw.Close() != nil {
		t.Fatal(err)
	}
	return b.String()
}
