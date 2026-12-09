package coordinator

import (
	"crypto/ecdsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/enrollment"

	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	kt "k8s.io/client-go/testing"
)

// apiService is a RecoveryService of an API server beside its own store in a further container: a token and a
// certificate generated per Restore, a token file and the certificate's files made from them, and outputs that hand a
// step the address, the token and the certificate as its trust anchor.
func apiService() map[string]any {
	return map[string]any{
		"runtimeRef": map[string]any{"kind": "BackupRuntime", "name": "server"}, "port": int64(6443), "dataPath": "/data",
		"args":         []any{"--etcd-servers=http://127.0.0.1:2379", "--token-auth-file=/auth/tokens.csv"},
		"credentials":  []any{"token"},
		"certificates": []any{"tls"},
		"containers": []any{map[string]any{
			"name": "store", "runtimeRef": map[string]any{"kind": "BackupRuntime", "name": "store"},
			"args": []any{"--data-dir=/data/store", "--listen=127.0.0.1:2379"}, "writablePaths": []any{"/var/run/store"},
			"env": map[string]any{"STORE_TOKEN": "$(credentials.token)"},
		}},
		"files": []any{map[string]any{"path": "/auth", "credentials": map[string]any{"items": map[string]any{
			"tokens.csv": "$(credentials.token),restore,restore,system:masters",
			"tls.crt":    "$(credentials.tls.crt)", "tls.key": "$(credentials.tls.key)", "host": "$(service.host)",
		}}}},
		"readiness": map[string]any{"exec": []any{"server", "status"}, "timeout": "5m"},
		"outputs": map[string]any{
			"database":         map[string]any{"value": "https://$(service.host):6443"},
			"writerConnection": map[string]any{"binding": map[string]any{"host": "$(service.host)", "password": "$(credentials.token)", "ca": "$(credentials.tls.crt)"}},
		},
	}
}

// withStoreRuntime adds the further container's BackupRuntime to the point's catalog, as the capture froze it.
func withStoreRuntime(t *testing.T, cat catalogs) catalogs {
	t.Helper()
	var c enrollment.CaptureCatalog
	if err := json.Unmarshal(cat.raw, &c); err != nil {
		t.Fatal(err)
	}
	c.Runtimes = append(c.Runtimes, object(g, "BackupRuntime", "shop", "store", map[string]any{"image": map[string]any{
		"digest": "sha256:" + strings.Repeat("7", 64), "platform": "linux/amd64", "sources": []any{map[string]any{"registry": "registry.example/store"}},
	}}))
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	return catalogs{raw: raw, point: cat.point}
}

// A RecoveryService runs its further containers in the server's Pod, each in its own frozen runtime's image with the
// data volume, the file directories and writable paths of its own and the same restrictions; it gets a self-signed
// certificate of the service's host per Restore, and files rendered from its credentials, which its outputs can hand on.
func TestARecoveryServiceRunsFurtherContainersWithACertificateAndCredentialFiles(t *testing.T) {
	e, restore, cat := restoreEnv(t)
	d := serviceDrill{t: t, e: e, restore: restore, cat: withStoreRuntime(t, withTarget(t, cat, apiService()))}
	d.fetched()
	base := shortName(string(restore.GetUID()), "target-store")
	host := base + ".shop.svc"
	pod, err := e.kube.CoreV1().Pods("shop").Get(t.Context(), base, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("%v: %+v", err, d.status().Steps)
	}
	if len(pod.Spec.Containers) != 2 || pod.Spec.Containers[0].Name != "service" || pod.Spec.Containers[1].Name != "store" {
		t.Fatalf("containers %+v", pod.Spec.Containers)
	}
	server, store := pod.Spec.Containers[0], pod.Spec.Containers[1]
	if store.Image != "registry.example/store@sha256:"+strings.Repeat("7", 64) || strings.Join(store.Args, " ") != "--data-dir=/data/store --listen=127.0.0.1:2379" {
		t.Fatalf("store container %s %v", store.Image, store.Args)
	}
	if store.ReadinessProbe != nil || len(store.Ports) != 0 || *store.SecurityContext.ReadOnlyRootFilesystem != *server.SecurityContext.ReadOnlyRootFilesystem ||
		*store.SecurityContext.AllowPrivilegeEscalation {
		t.Fatalf("store container probe %+v ports %+v security %+v", store.ReadinessProbe, store.Ports, store.SecurityContext)
	}
	mounts := func(c core.Container) map[string]core.VolumeMount {
		out := map[string]core.VolumeMount{}
		for _, m := range c.VolumeMounts {
			out[m.MountPath] = m
		}
		return out
	}
	sm, cm := mounts(server), mounts(store)
	if cm["/data"].Name != sm["/data"].Name || cm["/auth"].Name != sm["/auth"].Name || !cm["/auth"].ReadOnly {
		t.Fatalf("the store container shares no data volume or files: %+v", cm)
	}
	if _, ok := cm["/var/run/store"]; !ok {
		t.Fatal("the store container has no writable path of its own")
	}
	if _, ok := sm["/var/run/store"]; ok {
		t.Fatal("the server mounts the store container's writable path")
	}
	if env := store.Env; len(env) != 1 || env[0].ValueFrom.SecretKeyRef.Name != base+"-credentials" || env[0].ValueFrom.SecretKeyRef.Key != "token" {
		t.Fatalf("store env %+v", env)
	}
	creds, err := e.kube.CoreV1().Secrets("shop").Get(t.Context(), base+"-credentials", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(creds.Data["tls.crt"])
	if block == nil {
		t.Fatal("no certificate")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if !cert.IsCA || cert.VerifyHostname(host) != nil || cert.VerifyHostname("localhost") != nil || cert.VerifyHostname("127.0.0.1") != nil {
		t.Fatalf("certificate CA %v names %v %v", cert.IsCA, cert.DNSNames, cert.IPAddresses)
	}
	if cert.NotAfter.Sub(cert.NotBefore).Hours() > 7*24+1 {
		t.Fatalf("certificate valid from %s to %s", cert.NotBefore, cert.NotAfter)
	}
	keyBlock, _ := pem.Decode(creds.Data["tls.key"])
	key, err := x509.ParsePKCS8PrivateKey(keyBlock.Bytes)
	if err != nil || !key.(*ecdsa.PrivateKey).PublicKey.Equal(cert.PublicKey) {
		t.Fatalf("key %v", err)
	}
	files, err := e.kube.CoreV1().Secrets("shop").Get(t.Context(), base+"-files", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !*files.Immutable || files.OwnerReferences[0].UID != restore.GetUID() {
		t.Fatalf("files Secret %+v", files.ObjectMeta)
	}
	var auth *core.Volume
	for i, v := range pod.Spec.Volumes {
		if v.Name == sm["/auth"].Name {
			auth = &pod.Spec.Volumes[i]
		}
	}
	if auth == nil || auth.Secret == nil || auth.Secret.SecretName != base+"-files" || *auth.Secret.DefaultMode != 0o440 {
		t.Fatalf("auth volume %+v", auth)
	}
	byPath := map[string]string{}
	for _, item := range auth.Secret.Items {
		byPath[item.Path] = string(files.Data[item.Key])
	}
	if byPath["tokens.csv"] != string(creds.Data["token"])+",restore,restore,system:masters" || byPath["tls.crt"] != string(creds.Data["tls.crt"]) ||
		byPath["tls.key"] != string(creds.Data["tls.key"]) || byPath["host"] != host {
		t.Fatalf("rendered files %v", slices.Sorted(func(yield func(string) bool) {
			for k := range byPath {
				if !yield(k) {
					return
				}
			}
		}))
	}
	// once ready, the outputs hand on the certificate as the steps' trust anchor
	serviceUp(t, pod)
	if _, err := e.kube.CoreV1().Pods("shop").UpdateStatus(t.Context(), pod, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := d.reconcile(); err != nil {
		t.Fatal(err)
	}
	// the output Secret as the coordinator created it (the target may be gone again once the restore ran)
	var out *core.Secret
	for _, a := range e.kube.Actions() {
		if c, ok := a.(kt.CreateAction); ok && a.GetResource().Resource == "secrets" {
			if sec, ok := c.GetObject().(*core.Secret); ok && sec.Name == base+"-writerconnection" {
				out = sec
			}
		}
	}
	if out == nil || string(out.Data["ca"]) != string(creds.Data["tls.crt"]) || string(out.Data["password"]) != string(creds.Data["token"]) {
		t.Fatalf("binding output %+v: %v", out, d.status().Steps)
	}
}

// A ClusterRecoveryService runs further containers in cluster runtimes, with a certificate and files rendered from its
// credentials, as a RecoveryService does: an API server with its own store is a cluster-wide service too.
func TestAClusterRecoveryServiceRunsFurtherContainersWithACertificateAndCredentialFiles(t *testing.T) {
	e, restore, cat := restoreEnv(t)
	service := apiService()
	service["runtimeRef"] = map[string]any{"kind": "ClusterBackupRuntime", "name": "server"}
	service["containers"].([]any)[0].(map[string]any)["runtimeRef"] = map[string]any{"kind": "ClusterBackupRuntime", "name": "store"}
	cat = withTarget(t, cat, service)
	var c enrollment.CaptureCatalog
	if err := json.Unmarshal(cat.raw, &c); err != nil {
		t.Fatal(err)
	}
	_ = unstructured.SetNestedField(c.Profile.Object, "ClusterRecoveryService", "spec", "services", "store", "kind")
	c.RecoveryServices = []*unstructured.Unstructured{object(g, "ClusterRecoveryService", "", "server", service)}
	for name, digit := range map[string]string{"server": "8", "store": "7"} {
		c.Runtimes = append(c.Runtimes, object(g, "ClusterBackupRuntime", "", name, map[string]any{"image": map[string]any{
			"digest": "sha256:" + strings.Repeat(digit, 64), "platform": "linux/amd64", "sources": []any{map[string]any{"registry": "registry.example/" + name}},
		}}))
	}
	cat.raw, _ = json.Marshal(c)
	d := serviceDrill{t: t, e: e, restore: restore, cat: cat}
	d.fetched()
	base := shortName(string(restore.GetUID()), "target-store")
	pod, err := e.kube.CoreV1().Pods("shop").Get(t.Context(), base, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("%v: %+v", err, d.status().Steps)
	}
	if len(pod.Spec.Containers) != 2 || pod.Spec.Containers[1].Image != "registry.example/store@sha256:"+strings.Repeat("7", 64) ||
		strings.Join(pod.Spec.Containers[0].Args, " ") != "--etcd-servers=http://127.0.0.1:2379 --token-auth-file=/auth/tokens.csv" {
		t.Fatalf("containers %+v", pod.Spec.Containers)
	}
	if _, err := e.kube.CoreV1().Secrets("shop").Get(t.Context(), base+"-files", metav1.GetOptions{}); err != nil {
		t.Fatalf("no credential files: %v", err)
	}
}

// A ClusterRecoveryService takes no files of a ConfigMap, a Secret or the prepared secrets: they belong to one
// namespace, and a RecoveryService of that namespace declares them.
func TestAClusterRecoveryServiceTakesNoFilesOfANamespace(t *testing.T) {
	for name, file := range map[string]map[string]any{
		"configMap": {"path": "/config", "configMap": map[string]any{"name": "c", "keys": []any{"a"}}},
		"secret":    {"path": "/config", "secret": map[string]any{"name": "s", "keys": []any{"a"}}},
		"prepared":  {"path": "/config", "prepared": map[string]any{"keys": []any{"a"}}},
	} {
		var svc ServiceSpec
		raw, _ := json.Marshal(map[string]any{"files": []any{file}})
		if err := json.Unmarshal(raw, &svc); err != nil {
			t.Fatal(err)
		}
		if err := CheckServiceParts("ClusterRecoveryService", svc); err == nil {
			t.Errorf("a ClusterRecoveryService takes a file of a %s", name)
		}
		if err := CheckServiceParts("RecoveryService", svc); err != nil {
			t.Errorf("a RecoveryService takes no file of a %s: %v", name, err)
		}
	}
}

// A file of the namespace belongs to a RecoveryService of the namespace; a reference to
// a credential the service does not declare, and a further container whose runtime the point did not freeze, fail the
// restore test as a declaration of the point.
func TestADrillRefusesFurtherContainersAndCredentialsAServiceMayNotHave(t *testing.T) {
	for name, change := range map[string]func(service map[string]any, profile *unstructured.Unstructured){
		"a cluster service with a file of its namespace": func(service map[string]any, profile *unstructured.Unstructured) {
			_ = unstructured.SetNestedField(profile.Object, "ClusterRecoveryService", "spec", "services", "store", "kind")
			service["files"] = []any{map[string]any{"path": "/config", "configMap": map[string]any{"name": "c", "keys": []any{"a"}}}}
		},
		"an undeclared credential in a file": func(service map[string]any, _ *unstructured.Unstructured) {
			service["files"] = []any{map[string]any{"path": "/auth", "credentials": map[string]any{"items": map[string]any{"a": "$(credentials.other)"}}}}
		},
		"an undeclared credential of a container": func(service map[string]any, _ *unstructured.Unstructured) {
			service["containers"].([]any)[0].(map[string]any)["env"] = map[string]any{"A": "$(credentials.other)"}
		},
		"an undeclared certificate in an output": func(service map[string]any, _ *unstructured.Unstructured) {
			service["outputs"].(map[string]any)["database"] = map[string]any{"value": "$(credentials.other.crt)"}
		},
		"a container's runtime the point did not freeze": func(service map[string]any, _ *unstructured.Unstructured) {
			service["containers"].([]any)[0].(map[string]any)["runtimeRef"] = map[string]any{"kind": "BackupRuntime", "name": "missing"}
		},
		"a container named service": func(service map[string]any, _ *unstructured.Unstructured) {
			service["containers"].([]any)[0].(map[string]any)["name"] = "service"
		},
	} {
		t.Run(name, func(t *testing.T) {
			e, restore, cat := restoreEnv(t)
			service := apiService()
			cat = withStoreRuntime(t, withTarget(t, cat, service))
			var c enrollment.CaptureCatalog
			if err := json.Unmarshal(cat.raw, &c); err != nil {
				t.Fatal(err)
			}
			change(service, c.Profile)
			if kind, _, _ := unstructured.NestedString(c.Profile.Object, "spec", "services", "store", "kind"); kind == "ClusterRecoveryService" {
				c.RecoveryServices = []*unstructured.Unstructured{object(g, "ClusterRecoveryService", "", "server", service)}
			} else {
				c.RecoveryServices = []*unstructured.Unstructured{object(g, "RecoveryService", "shop", "server", service)}
			}
			cat.raw, _ = json.Marshal(c)
			d := serviceDrill{t: t, e: e, restore: restore, cat: cat}
			d.fetched()
			// an output's reference fails once the service is ready
			base := shortName(string(restore.GetUID()), "target-store")
			if pod, err := e.kube.CoreV1().Pods("shop").Get(t.Context(), base, metav1.GetOptions{}); err == nil {
				serviceUp(t, pod)
				if _, err := e.kube.CoreV1().Pods("shop").UpdateStatus(t.Context(), pod, metav1.UpdateOptions{}); err != nil {
					t.Fatal(err)
				}
				_ = d.reconcile()
			}
			s := d.status()
			if s.Phase != api.Failed || stepReasonOf(s, "target") != "InvalidDeclaration" {
				t.Fatalf("phase %s, target %q: %+v", s.Phase, stepReasonOf(s, "target"), s.Steps)
			}
		})
	}
}

// The service parts a program outside the cluster (an offline replay) uses resolve as the coordinator's do: the
// environment by value, the credential files per directory, and certificates of the given hosts.
func TestAServicesEnvironmentFilesAndCertificatesResolveOutsideTheCluster(t *testing.T) {
	var svc ServiceSpec
	raw, _ := json.Marshal(apiService())
	if err := json.Unmarshal(raw, &svc); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(CredentialKeys(svc), ","); got != "token,tls.crt,tls.key" {
		t.Fatalf("keys %s", got)
	}
	certs, err := GenerateCertificates(svc.Certificates, []string{"target-store", "localhost"}, time.Now())
	if err != nil || len(certs) != 2 {
		t.Fatalf("certificates %v %v", certs, err)
	}
	creds := map[string]string{"token": "t0", "tls.crt": string(certs["tls.crt"]), "tls.key": string(certs["tls.key"])}
	env, err := ResolveEnv(svc.Containers[0].Env, creds, CredentialKeys(svc))
	if err != nil || env["STORE_TOKEN"] != "t0" {
		t.Fatalf("env %v %v", env, err)
	}
	if _, err := ResolveEnv(map[string]string{"A": "$(credentials.other)"}, creds, CredentialKeys(svc)); err == nil {
		t.Fatal("an undeclared credential resolved")
	}
	values := map[string]string{"service.host": "target-store"}
	for k, v := range creds {
		values["credentials."+k] = v
	}
	files, err := CredentialFiles(svc, values)
	if err != nil || len(files) != 1 || string(files[0]["tokens.csv"]) != "t0,restore,restore,system:masters" || string(files[0]["host"]) != "target-store" {
		t.Fatalf("files %v %v", files, err)
	}
}
