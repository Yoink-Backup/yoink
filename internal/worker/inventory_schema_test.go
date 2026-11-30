package worker

import (
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// inventorySchema is the JSON Schema of a versioned object set's inventory that the chart ships, so that a procedure's
// own tests can hold the inventory its capture writes to what the seal reads (readInventory) before a capture runs.
const inventorySchema = "../../deploy/charts/yoink/files/schemas/object-set-inventory.schema.json"

type schemaNode struct {
	Type                 string                `json:"type"`
	Required             []string              `json:"required"`
	AdditionalProperties *bool                 `json:"additionalProperties"`
	Properties           map[string]schemaNode `json:"properties"`
	Items                *schemaNode           `json:"items"`
	MinLength            *int                  `json:"minLength"`
	MaxLength            *int                  `json:"maxLength"`
	MaxItems             *int                  `json:"maxItems"`
	Minimum              *int64                `json:"minimum"`
	Pattern              string                `json:"pattern"`
}

func jsonFields(t reflect.Type) (all, required []string) {
	for i := range t.NumField() {
		name, opts, _ := strings.Cut(t.Field(i).Tag.Get("json"), ",")
		all = append(all, name)
		if !strings.Contains(opts, "omitempty") {
			required = append(required, name)
		}
	}
	slices.Sort(all)
	slices.Sort(required)
	return all, required
}

func keys(m map[string]schemaNode) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// The shipped schema describes exactly the document readInventory accepts: one field objects, each object with the
// inventoryObject's fields (the optional sha256 alone not required), nothing else at either level, and its limits.
func TestTheInventorySchemaDescribesWhatTheSealReads(t *testing.T) {
	raw, err := os.ReadFile(inventorySchema)
	if err != nil {
		t.Fatal(err)
	}
	var doc schemaNode
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Type != "object" || doc.AdditionalProperties == nil || *doc.AdditionalProperties || !slices.Equal(doc.Required, []string{"objects"}) || !slices.Equal(keys(doc.Properties), []string{"objects"}) {
		t.Fatalf("the document: %+v", doc)
	}
	list := doc.Properties["objects"]
	if list.Type != "array" || list.Items == nil || list.MaxItems == nil || *list.MaxItems != maxInventoryObjects {
		t.Fatalf("objects: %+v", list)
	}
	item := *list.Items
	all, required := jsonFields(reflect.TypeFor[inventoryObject]())
	got := slices.Clone(item.Required)
	slices.Sort(got)
	if item.Type != "object" || item.AdditionalProperties == nil || *item.AdditionalProperties || !slices.Equal(keys(item.Properties), all) || !slices.Equal(got, required) {
		t.Fatalf("an object: %+v, fields %v, required %v", item, all, required)
	}
	key := item.Properties["key"]
	if key.Type != "string" || key.MinLength == nil || *key.MinLength != 1 || key.MaxLength == nil || *key.MaxLength != maxObjectKey {
		t.Fatalf("key: %+v", key)
	}
	if v := item.Properties["versionId"]; v.Type != "string" || v.MinLength == nil || *v.MinLength != 1 {
		t.Fatalf("versionId: %+v", v)
	}
	if s := item.Properties["size"]; s.Type != "integer" || s.Minimum == nil || *s.Minimum != 0 {
		t.Fatalf("size: %+v", s)
	}
	if h := item.Properties["sha256"]; h.Type != "string" || h.Pattern != hexSHA256.String() {
		t.Fatalf("sha256: %+v", h)
	}
}
