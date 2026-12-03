// Package deploycheck checks a deployment's rendered manifests against this build, before the deployment runs it: every
// container of the build's image must run one of its in-cluster commands, with flags its flag set takes and values they
// parse and that pass the checks the command runs on them at start, and every file a command reads at start must be in
// the render and pass the check the command runs on it, and what the render declares for the build beside its
// containers, such as its procedures and policies, must pass the checks the build runs when it reads them, and the CRDs
// the render carries must take every field of the build's own CRDs in each version the build serves. A
// deployment runs it with the binary of exactly the image it pins (`yoink check-deployment`), so a render that does
// not fit that build fails there instead of crash-looping in the cluster.
package deploycheck

import (
	"bytes"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/Yoink-Backup/yoink/internal/contentdigest"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
)

// Entrypoint is the program's path in its image, which a container runs when it names no command.
const Entrypoint = "/yoink"

// Program is what the build runs in a cluster.
type Program struct {
	Commands    []string            // the in-cluster commands
	Subcommands map[string][]string // the commands whose first argument names what they do
	Flagless    []string            // the commands that take arguments alone and are never asked for their flags
	// Flags returns the flag set that a command line (the command, and the subcommand if it has them) parses
	Flags func(line []string) (*flag.FlagSet, error)
	// Files are, per command, the flags that name a file the command reads at start, with the check it runs on it: the
	// file's path, and the path of the whole render, for a check that reads what else the deployment declares
	Files map[string]map[string]func(path, render string) error
	// Validate, if set, runs a command line (the command, its subcommand and its expanded arguments) through the
	// build's own checks of its arguments, without a cluster, keys or files: what the command refuses at start
	Validate func(line []string) error
	// Declarations, if set, runs the render's objects through the build's own checks of what a deployment declares
	// for it beside its containers, such as its procedures and policies: what the build refuses when it reads them
	Declarations func(objects []map[string]any) error
	// CRDs, if set, are the build's generated CustomResourceDefinitions, one YAML file each, whose schemas the CRDs the
	// render carries must take: a field the build's components write or read that the render's schema lacks, the API
	// server prunes without a word
	CRDs fs.FS
}

// Check reads the rendered manifests and checks every container that runs image. It returns one line per container
// that fits, and an error that names each container that does not, and what does not fit.
func Check(manifests io.Reader, image string, p Program) ([]string, error) {
	raw, err := io.ReadAll(manifests)
	if err != nil {
		return nil, fmt.Errorf("the render: %w", err)
	}
	objects, err := decode(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "check-deployment-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	render := filepath.Join(dir, "render.yaml")
	if err := os.WriteFile(render, raw, 0o600); err != nil {
		return nil, err
	}
	var lines []string
	var errs []error
	for _, o := range objects {
		spec, err := podSpec(o)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", o.name(), err))
			continue
		}
		if spec == nil {
			continue
		}
		for _, c := range slices.Concat(spec.InitContainers, spec.Containers) {
			if c.Image != image {
				continue
			}
			where := fmt.Sprintf("%s container %s", o.name(), c.Name)
			line, err := p.container(objects, render, o.namespace(), spec, c)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", where, err))
				continue
			}
			lines = append(lines, "ok "+where+": "+line)
		}
	}
	if len(lines) == 0 && len(errs) == 0 {
		return nil, fmt.Errorf("no container runs %s", image)
	}
	if checked, err := contentDigests(objects, image); err != nil {
		errs = append(errs, err)
	} else if checked > 0 {
		lines = append(lines, fmt.Sprintf("ok the content digests of %d procedures", checked))
	}
	if p.Declarations != nil {
		all := make([]map[string]any, 0, len(objects))
		for _, o := range objects {
			all = append(all, o)
		}
		if err := p.Declarations(all); err != nil {
			errs = append(errs, fmt.Errorf("the render's declarations: %w", err))
		} else {
			lines = append(lines, "ok the render's declarations")
		}
	}
	if p.CRDs != nil {
		if compared, err := crdSchemas(objects, p.CRDs); err != nil {
			errs = append(errs, err)
		} else if compared > 0 {
			lines = append(lines, fmt.Sprintf("ok the schemas of the render's CRDs in the %d versions the build serves", compared))
		}
	}
	return lines, errors.Join(errs...)
}

// ChangeTestImageFlag is the coordinator's flag that names the platform image its change tests' steps run with.
const ChangeTestImageFlag = "change-test-platform-image"

// contentDigests checks every procedure of the render that carries the annotation contentdigest.Annotation against
// the digest this build computes from the render's runtimes and the platform image the change tests run with: the
// value of a container's --change-test-platform-image among those that run image, else image. It returns how many it
// checked.
func contentDigests(objects []object, image string) (int, error) {
	step := image
	for _, o := range objects {
		spec, _ := podSpec(o)
		if spec == nil {
			continue
		}
		for _, c := range slices.Concat(spec.InitContainers, spec.Containers) {
			for i, a := range c.Args {
				if c.Image != image {
					break
				}
				switch {
				case strings.HasPrefix(a, "--"+ChangeTestImageFlag+"="):
					step = strings.TrimPrefix(a, "--"+ChangeTestImageFlag+"=")
				case a == "--"+ChangeTestImageFlag && i+1 < len(c.Args):
					step = c.Args[i+1]
				}
			}
		}
	}
	var runtimes []contentdigest.Object
	for _, o := range objects {
		if k := o.kind(); k == "ClusterBackupRuntime" || k == "BackupRuntime" {
			spec, _ := o["spec"].(map[string]any)
			runtimes = append(runtimes, contentdigest.Object{Kind: k, Namespace: o.metadata("namespace"), Name: o.metadata("name"), Spec: spec})
		}
	}
	checked := 0
	var errs []error
	for _, o := range objects {
		k := o.kind()
		if k != "ClusterBackupProcedure" && k != "BackupProcedure" {
			continue
		}
		meta, _ := o["metadata"].(map[string]any)
		annotations, _ := meta["annotations"].(map[string]any)
		declared, ok := annotations[contentdigest.Annotation].(string)
		if !ok {
			continue
		}
		spec, _ := o["spec"].(map[string]any)
		namespace := o.metadata("namespace")
		// a namespaced procedure's runtimes are its namespace's; a cluster one's BackupRuntimes are its data sets'
		own := slices.DeleteFunc(slices.Clone(runtimes), func(r contentdigest.Object) bool { return r.Namespace != "" && r.Namespace != namespace })
		want, err := contentdigest.Of(contentdigest.Object{Kind: k, Namespace: namespace, Name: o.metadata("name"), Spec: spec}, own, step)
		switch {
		case err != nil:
			errs = append(errs, fmt.Errorf("%s %s: content digest: %w", k, o.metadata("name"), err))
		case declared != want:
			errs = append(errs, fmt.Errorf("%s %s: annotation %s is %s, the build computes %s with platform image %s", k, o.metadata("name"), contentdigest.Annotation, declared, want, step))
		default:
			checked++
		}
	}
	return checked, errors.Join(errs...)
}

// container checks one container of the build and returns its command line.
func (p Program) container(objects []object, render, namespace string, spec *corev1.PodSpec, c corev1.Container) (string, error) {
	if len(c.Command) > 0 && !slices.Equal(c.Command, []string{Entrypoint}) {
		return "", fmt.Errorf("runs %v, not the program %s", c.Command, Entrypoint)
	}
	args := expand(c.Args, c.Env)
	if len(args) == 0 {
		return "", errors.New("names no command")
	}
	if !slices.Contains(p.Commands, args[0]) {
		return "", fmt.Errorf("unknown command %q", args[0])
	}
	line := args[:1]
	if subs := p.Subcommands[args[0]]; subs != nil {
		if len(args) < 2 || !slices.Contains(subs, args[1]) {
			return "", fmt.Errorf("unknown subcommand %q, want one of %v", strings.Join(args[:min(2, len(args))], " "), subs)
		}
		line = args[:2]
	}
	command := strings.Join(line, " ")
	if slices.Contains(p.Flagless, args[0]) {
		return command, nil
	}
	fs, err := p.Flags(slices.Clone(line))
	if err != nil {
		return "", fmt.Errorf("%s: %w", command, err)
	}
	fs.SetOutput(io.Discard)
	if err := fs.Parse(args[len(line):]); err != nil {
		return "", fmt.Errorf("%s: %w", command, err)
	}
	if fs.NArg() > 0 {
		return "", fmt.Errorf("%s takes no arguments: %v", command, fs.Args())
	}
	if p.Validate != nil {
		if err := p.Validate(slices.Clone(args)); err != nil {
			return "", fmt.Errorf("%s: %w", command, err)
		}
	}
	var errs []error
	for _, name := range slices.Sorted(maps.Keys(p.Files[args[0]])) {
		f := fs.Lookup(name)
		if f == nil {
			errs = append(errs, fmt.Errorf("%s has no flag --%s", command, name))
			continue
		}
		file := f.Value.String()
		if file == "" {
			continue
		}
		if err := checkFile(objects, render, namespace, spec, c, file, p.Files[args[0]][name]); err != nil {
			errs = append(errs, fmt.Errorf("%s --%s %s: %w", command, name, file, err))
		}
	}
	return command, errors.Join(errs...)
}

// checkFile runs a command's check on the file the container finds at file: the render's content when a mount gives
// it, else no file at all, which a command that needs the file refuses.
func checkFile(objects []object, render, namespace string, spec *corev1.PodSpec, c corev1.Container, file string, check func(path, render string) error) error {
	content, found, err := mounted(objects, namespace, spec, c, file)
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "check-deployment-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	local := filepath.Join(dir, path.Base(file))
	if found {
		if err := os.WriteFile(local, content, 0o600); err != nil {
			return err
		}
	}
	if err := check(local, render); err != nil {
		if !found {
			return fmt.Errorf("no volume of the render gives the file: %w", err)
		}
		return errors.New(strings.ReplaceAll(err.Error(), local, file))
	}
	return nil
}

// mounted is the content a container finds at file through its volume mounts, from a ConfigMap or Secret of the render.
func mounted(objects []object, namespace string, spec *corev1.PodSpec, c corev1.Container, file string) ([]byte, bool, error) {
	for _, m := range c.VolumeMounts {
		var inVolume string
		switch {
		case m.SubPath != "" && m.MountPath == file:
			inVolume = m.SubPath
		case m.SubPath == "" && strings.HasPrefix(file, strings.TrimSuffix(m.MountPath, "/")+"/"):
			inVolume = strings.TrimPrefix(file, strings.TrimSuffix(m.MountPath, "/")+"/")
		default:
			continue
		}
		i := slices.IndexFunc(spec.Volumes, func(v corev1.Volume) bool { return v.Name == m.Name })
		if i < 0 {
			return nil, false, fmt.Errorf("mount %s names no volume", m.Name)
		}
		return volumeFile(objects, namespace, spec.Volumes[i].VolumeSource, inVolume)
	}
	return nil, false, nil
}

// volumeFile is the file at a path in a volume made of ConfigMaps and Secrets of the render.
func volumeFile(objects []object, namespace string, v corev1.VolumeSource, file string) ([]byte, bool, error) {
	type source struct {
		kind, name string
		items      []corev1.KeyToPath
	}
	var sources []source
	switch {
	case v.ConfigMap != nil:
		sources = append(sources, source{"ConfigMap", v.ConfigMap.Name, v.ConfigMap.Items})
	case v.Secret != nil:
		sources = append(sources, source{"Secret", v.Secret.SecretName, v.Secret.Items})
	case v.Projected != nil:
		for _, s := range v.Projected.Sources {
			if s.ConfigMap != nil {
				sources = append(sources, source{"ConfigMap", s.ConfigMap.Name, s.ConfigMap.Items})
			}
			if s.Secret != nil {
				sources = append(sources, source{"Secret", s.Secret.Name, s.Secret.Items})
			}
		}
	default:
		return nil, false, fmt.Errorf("its volume holds no ConfigMap or Secret of the render")
	}
	for _, s := range sources {
		key := file
		if len(s.items) > 0 {
			i := slices.IndexFunc(s.items, func(k corev1.KeyToPath) bool { return k.Path == file })
			if i < 0 {
				continue
			}
			key = s.items[i].Key
		}
		data, err := lookup(objects, namespace, s.kind, s.name)
		if err != nil {
			return nil, false, err
		}
		if content, ok := data[key]; ok {
			return content, true, nil
		}
	}
	return nil, false, nil
}

// lookup is the data of a ConfigMap or Secret of the render, decoded; an object without a namespace is the release's.
func lookup(objects []object, namespace, kind, name string) (map[string][]byte, error) {
	for _, o := range objects {
		if o.kind() != kind || o.metadata("name") != name || (o.namespace() != "" && namespace != "" && o.namespace() != namespace) {
			continue
		}
		data := map[string][]byte{}
		// in the API server's order: a Secret's stringData overrides its data
		for _, field := range []struct {
			name    string
			encoded bool
		}{{"data", kind == "Secret"}, {"binaryData", true}, {"stringData", false}} {
			values, _ := o[field.name].(map[string]any)
			for key, value := range values {
				s, _ := value.(string)
				if !field.encoded {
					data[key] = []byte(s)
					continue
				}
				b, err := base64.StdEncoding.DecodeString(s)
				if err != nil {
					return nil, fmt.Errorf("%s %s: %s %s: %w", kind, name, field.name, key, err)
				}
				data[key] = b
			}
		}
		return data, nil
	}
	return nil, fmt.Errorf("%s %s is not in the render", kind, name)
}

var reference = regexp.MustCompile(`\$\(([A-Za-z_][A-Za-z0-9_.-]*)\)`)

// expand replaces $(NAME) in the arguments with the container's environment variable of a literal value, as the kubelet
// does; a reference to another variable stays as it is.
func expand(args []string, env []corev1.EnvVar) []string {
	values := map[string]string{}
	for _, e := range env {
		if e.ValueFrom == nil {
			values[e.Name] = e.Value
		}
	}
	out := make([]string, len(args))
	for i, a := range args {
		out[i] = reference.ReplaceAllStringFunc(a, func(ref string) string {
			if v, ok := values[ref[2:len(ref)-1]]; ok {
				return v
			}
			return ref
		})
	}
	return out
}

// object is one document of the render.
type object map[string]any

func (o object) kind() string { s, _ := o["kind"].(string); return s }

func (o object) metadata(field string) string {
	m, _ := o["metadata"].(map[string]any)
	s, _ := m[field].(string)
	return s
}

func (o object) namespace() string { return o.metadata("namespace") }

func (o object) name() string {
	if ns := o.namespace(); ns != "" {
		return o.kind() + " " + ns + "/" + o.metadata("name")
	}
	return o.kind() + " " + o.metadata("name")
}

// podSpec is the Pod template of a workload, or nil for every other kind.
func podSpec(o object) (*corev1.PodSpec, error) {
	var at []string
	switch o.kind() {
	case "Pod":
		at = []string{"spec"}
	case "Deployment", "StatefulSet", "DaemonSet", "ReplicaSet", "Job":
		at = []string{"spec", "template", "spec"}
	case "CronJob":
		at = []string{"spec", "jobTemplate", "spec", "template", "spec"}
	default:
		return nil, nil
	}
	var v any = map[string]any(o)
	for _, field := range at {
		m, _ := v.(map[string]any)
		v = m[field]
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, errors.New("no Pod template")
	}
	spec := &corev1.PodSpec{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructuredWithValidation(m, spec, true); err != nil {
		return nil, fmt.Errorf("its Pod template: %w", err)
	}
	return spec, nil
}

// decode reads every document of a YAML stream, skipping empty ones.
func decode(r io.Reader) ([]object, error) {
	d := utilyaml.NewYAMLOrJSONDecoder(r, 4096)
	var objects []object
	for {
		var o object
		if err := d.Decode(&o); errors.Is(err, io.EOF) {
			return objects, nil
		} else if err != nil {
			return nil, fmt.Errorf("the render: %w", err)
		}
		if o != nil {
			objects = append(objects, o)
		}
	}
}
