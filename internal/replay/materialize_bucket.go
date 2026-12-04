package replay

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/Yoink-Backup/yoink/internal/coordinator"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/worker"
)

type bucketWrite struct {
	Target   worker.BucketSource
	Objects  []repository.BucketObject
	Selected []bool
}

// WriteBucket runs inside a replay container on the recovery services' private network.
// Its standard input supplies the service's run-scoped credentials and selected index entries.
func WriteBucket(ctx context.Context, input io.Reader) error {
	var request bucketWrite
	if err := json.NewDecoder(input).Decode(&request); err != nil {
		return err
	}
	return worker.RestoreLocalObjects(ctx, request.Target, "/objects", request.Objects, request.Selected)
}

func (r *run) materializeBucket(ctx context.Context, label string, t target, binding, artifact string, objects []repository.BucketObject, selected []bool) error {
	keys := t.bindings[binding]
	for _, key := range []string{"endpoint", "region", "bucket", "access-key-id", "secret-access-key"} {
		if keys[key] == "" {
			return fmt.Errorf("target binding %s lacks %s", binding, key)
		}
	}
	service, _, _ := strings.Cut(r.profile.Bindings[binding].From, ".")
	var image string
	for _, s := range r.report.Services {
		if s.Name == service {
			image = s.Image
			break
		}
	}
	if image == "" || t.network == "" || t.network != r.network {
		return fmt.Errorf("target binding %s has no replay service", binding)
	}
	request := bucketWrite{
		Target: worker.BucketSource{
			Endpoint: keys["endpoint"], Region: keys["region"], Bucket: keys["bucket"],
			AccessKey: keys["access-key-id"], SecretKey: keys["secret-access-key"],
		},
		Objects: objects, Selected: selected,
	}
	data, err := json.Marshal(request)
	if err != nil {
		return err
	}
	c := Container{
		Name: r.name(label), Image: image, Network: t.network, Entrypoint: "/tools/yoink",
		Args: []string{"replay-write-bucket"}, Security: coordinator.ContainerSecurity(0, nil),
		Mounts: []Mount{
			{Source: r.o.Worker, Target: "/tools/yoink", ReadOnly: true},
			{Source: filepath.Join(r.o.ObjectSets, artifact), Target: "/objects", ReadOnly: true},
		},
	}
	runCtx, cancel := context.WithTimeout(ctx, r.o.StepTimeout)
	defer cancel()
	code, err := r.o.Engine.Run(runCtx, c, bytes.NewReader(data), io.Discard, r.o.Err)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("the replay bucket writer exited %d", code)
	}
	return nil
}
