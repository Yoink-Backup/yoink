package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/yaml"

	"github.com/Yoink-Backup/yoink/internal/enrollment"
	"github.com/Yoink-Backup/yoink/internal/flagset"
	"github.com/Yoink-Backup/yoink/internal/store"
)

func readEnrollmentProposal(path string) (*unstructured.Unstructured, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := store.ReadLimited(f, 1<<20)
	if err != nil {
		return nil, err
	}
	dec := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
	var obj unstructured.Unstructured
	if err := dec.Decode(&obj); err != nil {
		return nil, err
	}
	if dec.Decode(new(unstructured.Unstructured)) != io.EOF {
		return nil, errors.New("supply one policy per preview")
	}
	spec, err := json.Marshal(obj.Object["spec"])
	if err != nil {
		return nil, err
	}
	check := json.NewDecoder(bytes.NewReader(spec))
	check.DisallowUnknownFields()
	if err := check.Decode(new(enrollment.Policy)); err != nil {
		return nil, fmt.Errorf("invalid proposed policy spec: %w", err)
	}
	return &obj, nil
}

func previewEnrollment(ctx context.Context, args []string, out, errOut io.Writer, connect Connect) int {
	fs := flagset.New("preview-enrollment", flag.ContinueOnError)
	fs.SetOutput(errOut)
	cluster := fs.String("cluster", "", "installation identity")
	kubeconfig := fs.String("kubeconfig", "", "operator kubeconfig")
	kubeContext := fs.String("context", "", "Kubernetes context")
	policy := fs.String("policy", "", "optional proposed BackupEnrollmentPolicy YAML or JSON")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || *cluster == "" {
		fmt.Fprintln(errOut, "preview-enrollment requires --cluster and optionally --policy")
		return ExitUsage
	}
	var proposal *unstructured.Unstructured
	if *policy != "" {
		var err error
		proposal, err = readEnrollmentProposal(*policy)
		if err != nil {
			fmt.Fprintln(errOut, err)
			return ExitUsage
		}
	}
	env, err := connect(ctx, *cluster, *kubeconfig, *kubeContext)
	if err == nil {
		controller := enrollment.Controller{Cluster: *cluster, Discovery: env.Core.Discovery(), Metadata: env.Meta, Platform: env.Dyn}
		var report enrollment.PreviewReport
		report, err = controller.Preview(ctx, proposal)
		if err == nil {
			err = json.NewEncoder(out).Encode(report)
		}
	}
	if err != nil {
		fmt.Fprintln(errOut, err)
		return ExitFailed
	}
	return ExitOK
}
