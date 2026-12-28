package serve

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/Yoink-Backup/yoink/internal/flagset"
	"github.com/Yoink-Backup/yoink/internal/procedure"
)

func runPrepareStep(args []string, out io.Writer) error {
	fs := flagset.New("prepare-step", flag.ContinueOnError)
	catalog := fs.String("catalog", "", "frozen capture catalog")
	digest := fs.String("digest", "", "trusted SHA-256 of the catalog")
	request := fs.String("request", "", "coordinator's step request")
	target := fs.String("to", "", "new private launch document")
	if err := flagset.Parse(fs, args, os.Stdout); err != nil {
		return err
	}
	if fs.NArg() != 0 || *catalog == "" || !claimDigest.MatchString(*digest) || *request == "" || *target == "" {
		return errors.New("prepare-step requires --catalog, --digest, --request and --to")
	}
	raw, err := readStepInput(*catalog, 64<<20)
	if err != nil {
		return err
	}
	req, err := readStepInput(*request, 1<<20)
	if err != nil {
		return err
	}
	step, pin, err := procedure.Prepare(raw, *digest, req, nil)
	if err != nil {
		return err
	}
	if err := publishFrozenDocument(*target, step); err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, pin)
	return err
}

func readStepInput(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > limit {
		return nil, fmt.Errorf("input %q exceeds %d bytes", path, limit)
	}
	return raw, nil
}
