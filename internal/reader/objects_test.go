package reader_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/s3/s3test"
)

// A stored object (objects/<id>/<part>) lies in the objects repository and carries its 60 days like any object of its
// repository: nobody extends a lock, so a longer lock is as wrong as a shorter one, another mode or a legal hold.
func TestAnObjectsLockIsItsObjectsRepositorys(t *testing.T) {
	srv, r, reg := setup(t)
	written := time.Now().UTC().Truncate(time.Second)
	place := "steel/web-app/web-app-postgresql/"
	right := place + repository.ObjectPartName(repository.NewObjectID(), 0)
	longer := place + repository.ObjectPartName(repository.NewObjectID(), 0)
	short := place + repository.ObjectPartName(repository.NewObjectID(), 0)
	srv.Store("a-r60", right, []byte("age"), written, nil)
	srv.Store("a-r60", longer, []byte("age"), written, &s3test.Object{LockMode: "COMPLIANCE", LockUntil: written.AddDate(0, 0, 90)})
	srv.Store("a-r60", short, []byte("age"), written, &s3test.Object{LockMode: "COMPLIANCE", LockUntil: written.AddDate(0, 0, 30)})
	r.Poll(context.Background())
	out := series(reg)
	for kind, want := range map[string]string{"longer": "1", "shorter": "1"} {
		line := `yoink_object_lock_wrong{dataset="web-app/web-app-postgresql",kind="` + kind + `",location="region-a"} ` + want
		if !strings.Contains(out, line) {
			t.Errorf("want %s:\n%s", line, out)
		}
	}
	if strings.Contains(out, "objects/") {
		t.Error("a series names an object key")
	}
}
