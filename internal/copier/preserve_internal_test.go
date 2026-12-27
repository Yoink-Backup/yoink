package copier

import (
	"context"
	"testing"

	kruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/config"
	"github.com/Yoink-Backup/yoink/internal/placement"
	"github.com/Yoink-Backup/yoink/internal/store"
)

type oneObject struct{ store.Store }

func (oneObject) List(context.Context, string) ([]store.Object, error) {
	return []store.Object{{Key: "steel/ns/ds/objects/x/00000.age", Size: 7}}, nil
}

// A listing holds every object of a repository for the whole pass, so it keeps sizes only where the pass works on a
// preservation, which looks them up.
func TestAListingKeepsSizesOnlyForPreservationWork(t *testing.T) {
	for _, keep := range []bool{false, true} {
		c := &Copier{Platform: config.Platform{Cluster: "steel"}, listings: map[string]*listing{}, keepSizes: keep,
			Store: func(string, placement.Store) (store.Store, error) { return oneObject{}, nil }}
		l, err := c.list(context.Background(), "site", placement.Store{Name: "s"})
		if err != nil {
			t.Fatal(err)
		}
		if want := map[bool]int{true: 1}[keep]; len(l.sizes) != want {
			t.Errorf("keep %v: %d sizes, want %d", keep, len(l.sizes), want)
		}
	}
	c := &Copier{API: dynfake.NewSimpleDynamicClientWithCustomListKinds(kruntime.NewScheme(),
		map[schema.GroupVersionResource]string{api.Preservations: "PreservationList"})}
	if _, err := c.preservations(context.Background()); err != nil || c.keepSizes {
		t.Errorf("no preservation is open: keeps sizes %v, %v", c.keepSizes, err)
	}
}
