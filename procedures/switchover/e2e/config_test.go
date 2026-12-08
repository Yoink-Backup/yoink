package e2e_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"text/template"
)

// The configuration repository's upstream parts: crossplane.io's chart, from the source archive of its release (by
// its SHA-256, vendored into the repository as a hosting vendors a chart), the images it and the clusters' workloads
// run, and the SQL provider's package, all by digest.
const (
	crossplaneSource       = "https://github.com/crossplane/crossplane/archive/refs/tags/v2.4.3.tar.gz"
	crossplaneSourceSHA256 = "4b0cfc9ef5a905f04dcea8bd981077c2377b2929735e773d41bfc5889b6a11f2"
	// crossplaneChart is the chart's directory in the source archive.
	crossplaneChart = "crossplane-2.4.3/cluster/charts/crossplane/"
	// crossplaneImage is crossplane v2.4.3.
	crossplaneImage = "ghcr.io/crossplane/crossplane@sha256:1c66261d805a73cade46e2ac94b665c73aebd4a00844de5fcae4bcadaa2be638"
	// sqlProviderPackage is crossplane-contrib's provider-sql v0.16.2.
	sqlProviderPackage = "ghcr.io/crossplane-contrib/provider-sql@sha256:1006cefbaebb14bfef380cf18f92494ff6087da1c14e132e1d108e08143fb4aa"
	// externalDNSImage is external-dns v0.24.0.
	externalDNSImage = "registry.k8s.io/external-dns/external-dns@sha256:a80a146d2540fa138565e404f0625157271071a06093021f27ae19d8316d10f9"
	// appImage is the shop's stand-in workload: pause 3.10.
	appImage = "registry.k8s.io/pause@sha256:ee6521f290b2168b6e0935a181d4cff9be1ac3f505666ef0e3c98fae8199917a"
)

// definition is what one cluster's directory of the configuration repository says: its own names in the outside
// world. A fresh target is a definition of its own; an adopt target takes the source's.
type definition struct {
	// Cluster names the directory, clusters/<Cluster>, and is external-dns's owner ID.
	Cluster string
	// Database is the external name of the shop's database and of its role.
	Database string
	// Host is the shop's name in DNS.
	Host string
}

// outside is where the configuration repository's objects reach the outside world.
type outside struct {
	RepoURL            string
	PostgresIP         string
	PostgresPassword   string
	DNSIP              string
	DNSKeyName, DNSKey string
}

// configRepository writes the configuration repository into a new directory: crossplane.io's chart and one directory
// per definition.
func configRepository(t *testing.T, dir string, o outside, defs ...definition) string {
	t.Helper()
	if err := untar(download(t, crossplaneSource, crossplaneSourceSHA256), crossplaneChart, filepath.Join(dir, "charts", "crossplane")); err != nil {
		t.Fatal(err)
	}
	tmpl := template.Must(template.New("cluster").Parse(clusterTemplate))
	for _, d := range defs {
		var b bytes.Buffer
		err := tmpl.Execute(&b, map[string]any{
			"Def": d, "Out": o, "CrossplaneImage": crossplaneImage, "SQLProvider": sqlProviderPackage,
			"ExternalDNS": externalDNSImage, "App": appImage, "Zone": zone,
		})
		if err != nil {
			t.Fatal(err)
		}
		// one file per document, so that each change shows as its own file in the repository's history
		for _, doc := range strings.Split(b.String(), "\n---\n") {
			doc = strings.TrimSpace(doc)
			if doc == "" {
				continue
			}
			name, body, _ := strings.Cut(doc, "\n")
			path := filepath.Join(dir, "clusters", d.Cluster, strings.TrimSpace(strings.TrimPrefix(name, "#"))+".yaml")
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(body+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	return dir
}

// untar unpacks the files below prefix of a gzipped tar into dir.
func untar(tgz []byte, prefix, dir string) error {
	gz, err := gzip.NewReader(bytes.NewReader(tgz))
	if err != nil {
		return err
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		name, ok := strings.CutPrefix(h.Name, prefix)
		if h.Typeflag != tar.TypeReg || !ok {
			continue
		}
		path := filepath.Join(dir, filepath.FromSlash(name))
		if !strings.HasPrefix(path, dir+string(filepath.Separator)) {
			return errors.New("the archive names a file outside its directory: " + h.Name)
		}
		body, err := io.ReadAll(tr)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(path, body, 0o644); err != nil {
			return err
		}
	}
}

// clusterTemplate is one cluster's directory: each document begins with a comment line that names its file. Objects
// whose definitions crossplane.io installs later skip Argo CD's dry run; the root Application retries until they exist.
const clusterTemplate = `# namespaces
apiVersion: v1
kind: Namespace
metadata: {name: crossplane-system}
---
# namespace-shop
apiVersion: v1
kind: Namespace
metadata: {name: shop}
---
# namespace-external-dns
apiVersion: v1
kind: Namespace
metadata: {name: external-dns}
---
# crossplane
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata: {name: crossplane, namespace: argocd}
spec:
  project: default
  source:
    repoURL: {{.Out.RepoURL}}
    targetRevision: main
    path: charts/crossplane
    helm:
      releaseName: crossplane
      valuesObject:
        image: {repository: "{{.CrossplaneImage}}", ignoreTag: true}
  destination: {server: https://kubernetes.default.svc, namespace: crossplane-system}
  syncPolicy:
    automated: {prune: true, selfHeal: true}
    syncOptions: [ServerSideApply=true]
    retry: {limit: -1, backoff: {duration: 5s, factor: 1, maxDuration: 10s}}
---
# provider-sql
apiVersion: pkg.crossplane.io/v1
kind: Provider
metadata:
  name: provider-sql
  annotations: {argocd.argoproj.io/sync-options: SkipDryRunOnMissingResource=true}
spec:
  package: {{.SQLProvider}}
---
# database-admin
apiVersion: v1
kind: Secret
metadata: {name: database-admin, namespace: crossplane-system}
stringData:
  username: postgres
  password: "{{.Out.PostgresPassword}}"
  endpoint: "{{.Out.PostgresIP}}"
  port: "5432"
---
# database-provider-config
apiVersion: postgresql.sql.crossplane.io/v1alpha1
kind: ProviderConfig
metadata:
  name: default
  annotations: {argocd.argoproj.io/sync-options: SkipDryRunOnMissingResource=true}
spec:
  sslMode: disable
  credentials:
    source: PostgreSQLConnectionSecret
    connectionSecretRef: {namespace: crossplane-system, name: database-admin}
---
# database-role
apiVersion: postgresql.sql.crossplane.io/v1alpha1
kind: Role
metadata:
  name: shop
  annotations:
    argocd.argoproj.io/sync-options: SkipDryRunOnMissingResource=true
    crossplane.io/external-name: {{.Def.Database}}
spec:
  forProvider:
    privileges: {login: true}
  writeConnectionSecretToRef: {name: shop-database, namespace: shop}
---
# database
apiVersion: postgresql.sql.crossplane.io/v1alpha1
kind: Database
metadata:
  name: shop
  annotations:
    argocd.argoproj.io/sync-options: SkipDryRunOnMissingResource=true
    crossplane.io/external-name: {{.Def.Database}}
spec:
  forProvider:
    ownerRef: {name: shop}
---
# shop
apiVersion: apps/v1
kind: Deployment
metadata: {name: shop, namespace: shop}
spec:
  replicas: 1
  selector: {matchLabels: {app: shop}}
  template:
    metadata: {labels: {app: shop}}
    spec:
      containers:
        - name: shop
          image: {{.App}}
          resources: {requests: {cpu: 10m, memory: 16Mi}}
---
# shop-service
apiVersion: v1
kind: Service
metadata:
  name: shop
  namespace: shop
  # external-dns reads only external-dns.kubernetes.io/ since v0.24 (--annotation-prefix)
  annotations: {external-dns.kubernetes.io/hostname: {{.Def.Host}}}
spec:
  selector: {app: shop}
  ports: [{name: http, port: 80, targetPort: 8080}]
---
# external-dns-account
apiVersion: v1
kind: ServiceAccount
metadata: {name: external-dns, namespace: external-dns}
---
# external-dns-role
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata: {name: external-dns}
rules:
  - apiGroups: [""]
    resources: [services, endpoints, pods, nodes, namespaces]
    verbs: [get, watch, list]
  - apiGroups: [discovery.k8s.io]
    resources: [endpointslices]
    verbs: [get, watch, list]
---
# external-dns-role-binding
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata: {name: external-dns}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: external-dns}
subjects: [{kind: ServiceAccount, name: external-dns, namespace: external-dns}]
---
# external-dns
apiVersion: apps/v1
kind: Deployment
metadata: {name: external-dns, namespace: external-dns}
spec:
  replicas: 1
  strategy: {type: Recreate}
  selector: {matchLabels: {app: external-dns}}
  template:
    metadata: {labels: {app: external-dns}}
    spec:
      serviceAccountName: external-dns
      containers:
        - name: external-dns
          image: {{.ExternalDNS}}
          args:
            - --source=service
            - --publish-internal-services
            - --provider=rfc2136
            - --rfc2136-host={{.Out.DNSIP}}
            - --rfc2136-port=53
            - --rfc2136-zone={{.Zone}}
            - --rfc2136-tsig-keyname={{.Out.DNSKeyName}}
            - --rfc2136-tsig-secret={{.Out.DNSKey}}
            - --rfc2136-tsig-secret-alg=hmac-sha256
            - --rfc2136-axfr
            - --domain-filter={{.Zone}}
            - --registry=txt
            - --txt-owner-id={{.Def.Cluster}}
            - --policy=sync
            - --interval=10s
          resources: {requests: {cpu: 10m, memory: 32Mi}}
`
