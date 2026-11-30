package api_test

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/api"
)

// A procedure's actions decode to each phase's steps by its name and each extra action's by its phase name.
func TestActionsDecodeEveryPhaseAndExtraAction(t *testing.T) {
	var a api.Actions[struct {
		Exec []string `json:"exec"`
	}]
	if err := json.Unmarshal([]byte(`{"restore":[{"exec":["r"]}],"extra":{"classify":[{"exec":["c"]}]}}`), &a); err != nil {
		t.Fatal(err)
	}
	if len(a) != 2 || !reflect.DeepEqual(a["restore"][0].Exec, []string{"r"}) || !reflect.DeepEqual(a[api.ExtraPhase("classify")][0].Exec, []string{"c"}) {
		t.Fatalf("%+v", a)
	}
	if name, ok := api.ExtraAction("extra.classify"); !ok || name != "classify" || !api.TargetPhase("extra.classify") || api.TargetPhase("capture") {
		t.Fatal("extra.classify is no extra action's phase")
	}
	if err := json.Unmarshal([]byte(`{"extra":{"Bad_Name":[]}}`), &a); err == nil || !strings.Contains(err.Error(), "DNS label") {
		t.Fatalf("an extra action without a DNS label for a name: %v", err)
	}
}
