package coordinator

import (
	"testing"

	"github.com/Yoink-Backup/yoink/internal/api"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// A service's request-scoped volume is as large as its own storage declares, and as the run volume without one: an object
// store that receives a whole object set needs more than the run volume.
func TestATargetServiceVolumeTakesTheServiceStorage(t *testing.T) {
	for name, tc := range map[string]struct {
		storage string
		want    string
	}{
		"declared": {storage: "120Gi", want: "120Gi"},
		"unset":    {want: ""},
	} {
		t.Run(name, func(t *testing.T) {
			e, restore, cat := restoreEnv(t)
			service := storeService()
			if tc.storage != "" {
				service["storage"] = tc.storage
			}
			d := serviceDrill{t: t, e: e, restore: restore, cat: withTarget(t, cat, service)}
			d.fetched()
			pvc, err := e.kube.CoreV1().PersistentVolumeClaims("shop").Get(t.Context(), shortName(string(restore.GetUID()), "target-store"), metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			want := e.runner().RunVolume
			if tc.want != "" {
				want = resource.MustParse(tc.want)
			}
			if got := pvc.Spec.Resources.Requests["storage"]; got.Cmp(want) != 0 {
				t.Fatalf("the service's volume requests %s, want %s", got.String(), want.String())
			}
		})
	}
}

// A size that is no positive quantity fails the restore test as a declaration of the point, before any volume is made.
func TestATargetServiceWithAnInvalidStorageFailsAsADeclaration(t *testing.T) {
	for _, storage := range []string{"lots", "0", "-1Gi"} {
		t.Run(storage, func(t *testing.T) {
			e, restore, cat := restoreEnv(t)
			service := storeService()
			service["storage"] = storage
			d := serviceDrill{t: t, e: e, restore: restore, cat: withTarget(t, cat, service)}
			d.fetched()
			s := d.status()
			if s.Phase != api.Failed || stepReasonOf(s, "target") != "InvalidDeclaration" {
				t.Fatalf("phase %s, target %q: %+v", s.Phase, stepReasonOf(s, "target"), s.Steps)
			}
			if _, err := e.kube.CoreV1().PersistentVolumeClaims("shop").Get(t.Context(), shortName(string(restore.GetUID()), "target-store"), metav1.GetOptions{}); err == nil {
				t.Fatal("a volume was made for a service whose size is invalid")
			}
		})
	}
}
