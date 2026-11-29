package coordinator

import (
	"bufio"
	"os"
	"path"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"

	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// imageFiles are the files of the platform image. YOINK_IMAGE_FILES names a list of a built image's files, one path per
// line as `tar -t` prints an exported container's file system; without it they are the COPY destinations of the
// Dockerfile's final stage, which starts from scratch and so holds nothing else.
func imageFiles(t *testing.T) []string {
	t.Helper()
	var files []string
	if list := os.Getenv("YOINK_IMAGE_FILES"); list != "" {
		f, err := os.Open(list)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		lines := bufio.NewScanner(f)
		for lines.Scan() {
			// a directory ends in a slash: something may be mounted beneath it
			if name := strings.TrimPrefix(strings.TrimSpace(lines.Text()), "./"); name != "" && !strings.HasSuffix(name, "/") {
				files = append(files, "/"+name)
			}
		}
		if err := lines.Err(); err != nil {
			t.Fatal(err)
		}
		if len(files) == 0 {
			t.Fatalf("%s lists no file", list)
		}
		return files
	}
	raw, err := os.ReadFile("../../Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	var final []string
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 || strings.HasPrefix(fields[0], "#") {
			continue
		}
		if strings.EqualFold(fields[0], "FROM") {
			final = []string{line}
			continue
		}
		final = append(final, line)
	}
	if from := strings.Fields(final[0]); len(from) != 2 || from[1] != "scratch" {
		t.Fatalf("the final stage must start from scratch for its COPY lines to list the image's files: %s", final[0])
	}
	for _, line := range final[1:] {
		fields := strings.Fields(line)
		switch strings.ToUpper(fields[0]) {
		case "RUN", "ADD", "WORKDIR", "VOLUME":
			t.Fatalf("the final stage may only COPY files: %s", line)
		case "COPY":
			var args []string
			for _, a := range fields[1:] {
				if !strings.HasPrefix(a, "--") {
					args = append(args, a)
				}
			}
			dest := args[len(args)-1]
			for _, src := range args[:len(args)-1] {
				if strings.HasSuffix(dest, "/") {
					files = append(files, dest+path.Base(src))
				} else {
					files = append(files, dest)
				}
			}
		}
	}
	return files
}

// The platform image ships its program as the file /yoink, so a mount beneath a file of the image cannot be created:
// the container runtime refuses to start the container ("create mountpoint ... not a directory") and the seal, fetch
// or materialize fails before it runs. Every container that runs the platform image mounts only where the image has no
// file, and everything Yoink! hands a Job's containers lies under api.JobDir.
func TestNoContainerOfThePlatformImageMountsBeneathOneOfItsFiles(t *testing.T) {
	files := imageFiles(t)
	if !slices.Contains(files, "/yoink") {
		t.Fatalf("the image's program is missing from its files: %v", files)
	}
	owner := metav1.OwnerReference{APIVersion: "backup.yoink-backup.org/v1alpha2", Kind: "Backup", Name: "orders-run", UID: "backup-uid"}
	platform := "registry.example/yoink@sha256:" + strings.Repeat("c", 64)
	step, err := stepJob().Build()
	if err != nil {
		t.Fatal(err)
	}
	seal, err := SealJob{
		Namespace: "shop", Name: "orders-run-seal", Owner: owner, PlatformImage: platform, Broker: "http://broker:8080",
		DataSet: "orders", Backup: "orders-run", Tier: "t2", Interval: 24 * time.Hour, SealConfigMap: "orders-run-seal",
		RunVolumeClaim: "orders-run", Deadline: time.Hour,
		ObjectSets: []sealObjectSet{{SealObjectSet: SealObjectSet{Artifact: "blobs", Inventory: "blobs.json", Credentials: objectSetDir("blobs")}}},
	}.Build()
	if err != nil {
		t.Fatal(err)
	}
	fetch, err := FetchJob{
		Namespace: "shop", Name: "orders-drill-fetch", Owner: owner, PlatformImage: platform, Broker: "http://broker:8080",
		DataSet: "orders", Point: "sha256:" + strings.Repeat("e", 64), RunVolumeClaim: "orders-drill", Deadline: time.Hour,
	}.Build()
	if err != nil {
		t.Fatal(err)
	}
	materialize, err := MaterializeJob{
		Namespace: "shop", Name: "orders-drill-r1", Owner: owner, PlatformImage: platform, Broker: "http://broker:8080",
		DataSet: "orders", Point: "sha256:" + strings.Repeat("e", 64), Artifact: "blobs", Inventory: "/point/blobs.json", TargetSecret: "orders-drill-bucket",
		RunVolumeClaim: "orders-drill", Deadline: time.Hour,
	}.Build()
	if err != nil {
		t.Fatal(err)
	}
	check, err := (&Runner{PlatformImage: platform, Isolation: testIsolation()}).isolationContainer(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	pods := map[string]core.PodSpec{
		"step": step.Spec.Template.Spec, "seal": seal.Spec.Template.Spec, "fetch": fetch.Spec.Template.Spec,
		"materialize": materialize.Spec.Template.Spec, "isolation": {Containers: []core.Container{check}},
	}
	checked := 0
	for kind, pod := range pods {
		for _, c := range append(append([]core.Container{}, pod.InitContainers...), pod.Containers...) {
			for _, m := range c.VolumeMounts {
				if strings.HasPrefix(m.MountPath, "/yoink/") {
					t.Errorf("%s container %s mounts %s outside %s", kind, c.Name, m.MountPath, api.JobDir)
				}
				if c.Image != platform {
					continue
				}
				checked++
				for _, f := range files {
					if m.MountPath == f || strings.HasPrefix(m.MountPath, f+"/") {
						t.Errorf("%s container %s mounts %s on or beneath the image's file %s", kind, c.Name, m.MountPath, f)
					}
				}
			}
		}
	}
	if checked == 0 {
		t.Fatal("no container of the platform image was checked")
	}
}
