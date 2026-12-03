package offline

import (
	"context"
	"io"
	"path/filepath"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/switchover"
)

// A stopped restore can leave its first payload write on disk. A resume with no
// store available must fail to fetch the point instead of handing it to replay.
func TestSwitchoverDoesNotReplayAnIncompleteDownload(t *testing.T) {
	b, err := switchover.Load([]string{"../switchover/testdata/fresh/plan.yaml", "../switchover/testdata/actions.yaml"})
	if err != nil {
		t.Fatal(err)
	}
	e, err := switchover.Open(switchover.Options{Bundle: b, Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "cluster-a-shop-orders-20261124t101500z.tar")
	r := SwitchoverSteps{Env: &Env{Err: io.Discard}}
	err = fetchFile(context.Background(), path, func(w io.Writer) error {
		if _, err := io.WriteString(w, "a partial archive"); err != nil {
			return err
		}
		if point, err := r.fetch(context.Background(), e, "shop/orders", "", dir); err == nil {
			t.Errorf("resume accepted incomplete download %q", point)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// FetchSwitchoverPoint exposes the fetch to tests that use the offline S3 fixture.
var FetchSwitchoverPoint = (*SwitchoverSteps).fetch
