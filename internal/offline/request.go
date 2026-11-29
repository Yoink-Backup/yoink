package offline

import (
	"encoding/json"
	"errors"
	"flag"
	"io"
	"os"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/repository"
)

type requestFiles struct {
	request, history, receipt string
	keys                      stringList
}

func (r *requestFiles) flags(fs *flag.FlagSet) {
	for _, option := range []struct {
		name, usage string
		path        *string
	}{
		{"restore-request", "stored Kubernetes Restore exported as JSON", &r.request},
		{"history", "frozen history of the request's original DataSet", &r.history},
		{"receipt", "signed receipt for that history", &r.receipt},
	} {
		fs.Func(option.name, option.usage, func(path string) error {
			if path == "" || *option.path != "" {
				return errors.New("expected exactly one nonempty path")
			}
			*option.path = path
			return nil
		})
	}
	fs.Var(&r.keys, "history-key", "trusted public key for DataSet history (repeatable)")
}

// An exported object selects data. It conveys no execution authority, endpoints or credentials.
func (p *pointPin) resolveRequest() (repository.DataSet, error) {
	var source repository.DataSet
	files := p.files
	if files.request == "" && files.history == "" && files.receipt == "" && len(files.keys) == 0 {
		return source, nil
	}
	if files.request == "" || files.history == "" || files.receipt == "" || len(files.keys) == 0 || p.id != "" {
		return source, usageError{errors.New("--restore-request needs --history, --receipt and --history-key and supplies its own point ID")}
	}
	request, err := readStoredRestore(files.request)
	if err != nil {
		return source, err
	}
	source, err = VerifyRequestHistory(request, files.history, files.receipt, files.keys)
	if err == nil {
		p.id = request.Spec.RecoveryPointRef.ID
	}
	return source, err
}

// VerifyRequestHistory verifies that the requested point belongs to the original registration's signed history.
func VerifyRequestHistory(request api.StoredRestore, history, receipt string, keys []string) (repository.DataSet, error) {
	var source repository.DataSet
	if err := request.Validate(); err != nil {
		return source, err
	}
	auth := request.Spec.Authorization
	source = repository.DataSet{Cluster: auth.Cluster, Namespace: request.Metadata.Namespace, Name: request.Spec.DataSetRef.Name}
	if err := source.Validate(); err != nil {
		return source, err
	}
	checkpoint, err := readHistoryReceipt(receipt, keys)
	if err != nil {
		return source, err
	}
	if checkpoint.DataSet != source || checkpoint.UID != auth.DataSetUID {
		return source, errors.New("history receipt belongs to a different DataSet registration")
	}
	points, err := readHistory(history, checkpoint)
	if err != nil {
		return source, err
	}
	id := request.Spec.RecoveryPointRef.ID
	found := false
	for _, point := range points {
		if point.ID != id {
			continue
		}
		if found || point.SourceTime.IsZero() || point.SourceTime.After(checkpoint.Cutoff) {
			return source, errors.New("ambiguous or invalid requested point in DataSet history")
		}
		found = true
	}
	if !found {
		return source, errors.New("requested point is absent from the signed DataSet history")
	}
	return source, nil
}

func readStoredRestore(path string) (api.StoredRestore, error) {
	var r api.StoredRestore
	f, err := os.Open(path)
	if err != nil {
		return r, err
	}
	defer f.Close()
	const limit = 3 << 20
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return r, err
	}
	if len(raw) > limit {
		return r, errors.New("stored Restore JSON exceeds size limit")
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return r, err
	}
	return r, r.Validate()
}
