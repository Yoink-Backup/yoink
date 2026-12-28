package serve

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/rest"

	"github.com/Yoink-Backup/yoink/internal/flagset"
)

func runFreezeCapture(ctx context.Context, args []string, out io.Writer) error {
	fs := flagset.New("freeze-capture", flag.ContinueOnError)
	cluster := fs.String("cluster", "", "installation identity")
	namespace := fs.String("namespace", "", "registered DataSet namespace")
	name := fs.String("dataset", "", "registered DataSet name")
	target := fs.String("to", "", "new private snapshot file")
	if err := flagset.Parse(fs, args, os.Stdout); err != nil {
		return err
	}
	if fs.NArg() != 0 || *cluster == "" || len(validation.IsDNS1123Label(*namespace)) != 0 || len(validation.IsDNS1123Subdomain(*name)) != 0 || *target == "" {
		return errors.New("freeze-capture requires --cluster, --namespace, --dataset and --to")
	}
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return err
	}
	c, err := enrollmentController(cfg, *cluster)
	if err != nil {
		return err
	}
	catalog, err := c.FreezeCapture(ctx, *namespace, *name)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(catalog)
	if err != nil {
		return err
	}
	if err := publishFrozenDocument(*target, raw); err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "sha256:%x\n", sha256.Sum256(raw))
	return err
}

// Link only the complete private file. A retry must never replace a previously frozen document.
func publishFrozenDocument(target string, raw []byte) error {
	f, err := os.CreateTemp(filepath.Dir(target), ".yoink-frozen-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(raw); err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	return os.Link(f.Name(), target)
}
