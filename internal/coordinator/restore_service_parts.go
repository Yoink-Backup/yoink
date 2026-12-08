package coordinator

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"net"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"

	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation"
)

// ServiceContainer is a further container of a RecoveryService's Pod: its runtime's image with the image's own
// entrypoint and literal arguments, an environment that may name one generated credential per variable, and writable
// directories of its own. It shares the Pod's network, the data volume and the file directories with the server.
type ServiceContainer struct {
	Name       string `json:"name"`
	RuntimeRef struct {
		Kind string `json:"kind"`
		Name string `json:"name"`
	} `json:"runtimeRef"`
	Args          []string          `json:"args"`
	Env           map[string]string `json:"env"`
	WritablePaths []string          `json:"writablePaths"`
	Resources     *api.Resources    `json:"resources"`
}

// CertificateValidity is how long a recovery service's generated certificate is valid: longer than any Restore runs.
const CertificateValidity = 7 * 24 * time.Hour

// credentialName is a generated credential's or certificate's name.
var credentialName = regexp.MustCompile(`^[a-z][a-zA-Z0-9]{0,31}$`)

// certificates are the self-signed certificates a recovery service gets per Restore: for each name an ECDSA P-256 key
// and a certificate of the service's hosts and the loopback address, its own trust anchor, stored beside the service's
// credentials as <name>.crt and <name>.key (PEM).
type certificates struct {
	names []string
	hosts []string
	now   time.Time
}

func (c certificates) keys() []string {
	var out []string
	for _, n := range c.names {
		out = append(out, n+".crt", n+".key")
	}
	return out
}

func (c certificates) generate(data map[string][]byte) error {
	generated, err := GenerateCertificates(c.names, c.hosts, c.now)
	if err != nil {
		return err
	}
	maps.Copy(data, generated)
	return nil
}

// GenerateCertificates makes a recovery service's certificates: for each name an ECDSA P-256 key and a self-signed
// certificate of the hosts (the first is its common name) and the loopback address, valid from now for
// CertificateValidity and its own trust anchor, as PEM under <name>.crt and <name>.key (PKCS 8).
func GenerateCertificates(names, hosts []string, now time.Time) (map[string][]byte, error) {
	if len(hosts) == 0 {
		return nil, errors.New("a certificate names at least one host")
	}
	data := map[string][]byte{}
	for _, n := range names {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return nil, err
		}
		serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
		if err != nil {
			return nil, err
		}
		template := &x509.Certificate{
			SerialNumber: serial, Subject: pkix.Name{CommonName: hosts[0]},
			NotBefore: now.Add(-time.Minute), NotAfter: now.Add(CertificateValidity),
			KeyUsage:    x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
			ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
			// its own trust anchor: a client trusts exactly this certificate
			IsCA: true, BasicConstraintsValid: true,
			DNSNames: slices.Clone(hosts), IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
		}
		der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
		if err != nil {
			return nil, err
		}
		pkcs8, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			return nil, err
		}
		data[n+".crt"] = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
		data[n+".key"] = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8})
	}
	return data, nil
}

// checkCertificates refuses more than 4 certificates, a name that is no credential's name, and one a credential or
// another certificate has already.
func checkCertificates(svc ServiceSpec) error {
	if len(svc.Certificates) > 4 {
		return errors.New("a recovery service has at most 4 certificates")
	}
	seen := map[string]bool{}
	for _, c := range svc.Credentials {
		seen[c] = true
	}
	for _, c := range svc.Certificates {
		if !credentialName.MatchString(c) || seen[c] {
			return fmt.Errorf("certificate %q is no distinct credential name", c)
		}
		seen[c] = true
	}
	return nil
}

// CheckServiceParts refuses, on a service of another kind than a RecoveryService of the namespace, the files of a
// ConfigMap, a Secret or the prepared secrets, which belong to one namespace; more than 4 further containers; and
// certificates whose names are no distinct credential names.
func CheckServiceParts(kind string, svc ServiceSpec) error {
	if kind != "RecoveryService" {
		for _, f := range svc.Files {
			if f.Credentials == nil {
				return fmt.Errorf("the %s declares the files %s of a ConfigMap, a Secret or the prepared secrets, which only a RecoveryService of the namespace may", kind, f.Path)
			}
		}
	}
	if len(svc.Containers) > 4 {
		return errors.New("a recovery service runs at most 4 further containers, each in its runtime's image")
	}
	return checkCertificates(svc)
}

// CredentialKeys are the keys of a service's credentials: its generated credentials and each certificate's
// certificate and key.
func CredentialKeys(svc ServiceSpec) []string {
	keys := slices.Clone(svc.Credentials)
	for _, c := range svc.Certificates {
		keys = append(keys, c+".crt", c+".key")
	}
	return keys
}

// envCredential is the credential a variable's value names: the key of exactly one $(credentials.<key>) reference,
// which must be declared, or "" for a literal value. Anything else is refused.
func envCredential(name, value string, declared []string) (string, error) {
	if cred, ok := strings.CutPrefix(value, "$(credentials."); ok && strings.HasSuffix(cred, ")") && !strings.Contains(cred[:len(cred)-1], "$(") {
		key := strings.TrimSuffix(cred, ")")
		if !slices.Contains(declared, key) {
			return "", fmt.Errorf("environment %s names the undeclared credential %s", name, key)
		}
		return key, nil
	}
	if strings.Contains(value, "$(") {
		return "", fmt.Errorf("environment %s may name one credential or none", name)
	}
	return "", nil
}

// serviceEnv is a container's environment: literal values, and values that are exactly one declared credential's
// reference, which the kubelet reads from the service's credentials Secret.
func serviceEnv(vars map[string]string, secret string, declared []string) ([]core.EnvVar, error) {
	var env []core.EnvVar
	for _, k := range slices.Sorted(maps.Keys(vars)) {
		key, err := envCredential(k, vars[k], declared)
		if err != nil {
			return nil, err
		}
		if key == "" {
			env = append(env, core.EnvVar{Name: k, Value: vars[k]})
			continue
		}
		env = append(env, core.EnvVar{Name: k, ValueFrom: &core.EnvVarSource{SecretKeyRef: &core.SecretKeySelector{
			LocalObjectReference: core.LocalObjectReference{Name: secret}, Key: key,
		}}})
	}
	return env, nil
}

// ResolveEnv is a container's environment by value, as a program outside the cluster passes it: literal values, and
// each declared credential's reference replaced by its value from credentials (by key, as CredentialKeys names them).
func ResolveEnv(vars, credentials map[string]string, declared []string) (map[string]string, error) {
	out := map[string]string{}
	for _, k := range slices.Sorted(maps.Keys(vars)) {
		key, err := envCredential(k, vars[k], declared)
		if err != nil {
			return nil, err
		}
		if key == "" {
			out[k] = vars[k]
			continue
		}
		v, ok := credentials[key]
		if !ok {
			return nil, fmt.Errorf("environment %s names the credential %s, which has no value", k, key)
		}
		out[k] = v
	}
	return out, nil
}

// credentialFileKey is a rendered credential file's key in the service's files Secret.
func credentialFileKey(index int, file string) string { return fmt.Sprintf("%d.%s", index, file) }

// CredentialFiles renders a service's credential files from its values ($(service.host) and its credentials, as
// credentials.<key>): per entry of svc.Files, its files' contents by file name, nil for a directory of another source.
// A reference to anything else fails.
func CredentialFiles(svc ServiceSpec, values map[string]string) ([]map[string][]byte, error) {
	out := make([]map[string][]byte, len(svc.Files))
	for i, f := range svc.Files {
		if f.Credentials == nil {
			continue
		}
		if len(f.Credentials.Items) == 0 || len(f.Credentials.Items) > 8 {
			return nil, fmt.Errorf("file directory %s renders between 1 and 8 files", f.Path)
		}
		out[i] = map[string][]byte{}
		for _, name := range slices.Sorted(maps.Keys(f.Credentials.Items)) {
			if len(validation.IsConfigMapKey(name)) != 0 || name == "." || name == ".." {
				return nil, fmt.Errorf("file directory %s: %q names no file", f.Path, name)
			}
			text, err := ExpandTemplate(f.Credentials.Items[name], values)
			if err != nil {
				return nil, fmt.Errorf("file directory %s, file %s: %w", f.Path, name, err)
			}
			out[i][name] = []byte(text)
		}
	}
	return out, nil
}

// credentialFiles are a service's rendered credential files by their keys in its files Secret <service>-files.
func credentialFiles(svc ServiceSpec, values map[string]string) (map[string][]byte, error) {
	dirs, err := CredentialFiles(svc, values)
	if err != nil {
		return nil, err
	}
	out := map[string][]byte{}
	for i, files := range dirs {
		for name, content := range files {
			out[credentialFileKey(i, name)] = content
		}
	}
	return out, nil
}

// credentialFileSource mounts a directory's rendered credential files from the service's files Secret.
func credentialFileSource(f ServiceFile, index int, service string) (core.VolumeSource, error) {
	if len(f.Credentials.Items) == 0 || len(f.Credentials.Items) > 8 {
		return core.VolumeSource{}, errors.New("renders between 1 and 8 files")
	}
	items := make([]core.KeyToPath, 0, len(f.Credentials.Items))
	for _, name := range slices.Sorted(maps.Keys(f.Credentials.Items)) {
		items = append(items, core.KeyToPath{Key: credentialFileKey(index, name), Path: name})
	}
	mode, no := int32(0o440), false
	return core.VolumeSource{Secret: &core.SecretVolumeSource{SecretName: service + "-files", Items: items, DefaultMode: &mode, Optional: &no}}, nil
}
