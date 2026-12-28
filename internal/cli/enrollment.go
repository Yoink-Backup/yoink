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
	"github.com/Yoink-Backup/yoink/internal/terminal"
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
	cluster := fs.String("cluster", "", "installation identity")
	kubeconfig := fs.String("kubeconfig", "", "operator kubeconfig")
	kubeContext := fs.String("context", "", "Kubernetes context")
	policy := fs.String("policy", "", "optional proposed BackupEnrollmentPolicy YAML or JSON")
	format := formatFlag(fs, formatText, formatJSON)
	if code, done := parse(fs, args, out, errOut); done {
		return code
	}
	switch {
	case *cluster == "":
		return misuse(errOut, fs.Name(), errNoCluster)
	case fs.NArg() != 0:
		return misuse(errOut, fs.Name(), fmt.Errorf("unexpected argument %q", fs.Arg(0)))
	}
	var proposal *unstructured.Unstructured
	if *policy != "" {
		var err error
		proposal, err = readEnrollmentProposal(*policy)
		if err != nil {
			terminal.Fail(errOut, fmt.Errorf("--policy %s: %w", *policy, err))
			return ExitUsage
		}
	}
	env, err := connect(ctx, *cluster, *kubeconfig, *kubeContext)
	if err == nil {
		controller := enrollment.Controller{Cluster: *cluster, Discovery: env.Core.Discovery(), Metadata: env.Meta, Platform: env.Dyn}
		var report enrollment.PreviewReport
		report, err = controller.Preview(ctx, proposal)
		switch {
		case err != nil:
		case chosenFormat(*format, out) == formatText:
			_, err = io.WriteString(out, enrollmentText(report, terminal.For(out)))
		default:
			err = terminal.JSON(out).Encode(report)
		}
	}
	if err != nil {
		return fail(errOut, err)
	}
	return ExitOK
}
