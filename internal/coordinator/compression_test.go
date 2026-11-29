package coordinator

import (
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/Yoink-Backup/yoink/internal/repository"
)

func withCompression(c map[string]any) *unstructured.Unstructured {
	o := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{}}}
	if c != nil {
		o.Object["spec"].(map[string]any)["compression"] = c
	}
	return o
}

func TestASealCompressesAsTheDataSetElseTheProcedureElseTheTierChooses(t *testing.T) {
	policy := map[string]any{"default": map[string]any{"algorithm": "zstd", "level": int64(3)}, "algorithms": []any{"zstd", "none"}, "minLevel": int64(1), "maxLevel": int64(9)}
	zstd := func(l int64) map[string]any { return map[string]any{"algorithm": "zstd", "level": l} }
	none := map[string]any{"algorithm": "none"}
	for name, tc := range map[string]struct {
		dataSet, procedure, tier map[string]any
		want                     repository.Compression
	}{
		"nothing chosen":                {want: repository.DefaultCompression},
		"the tier's default":            {tier: map[string]any{"default": none}, want: repository.Compression{Algorithm: "none"}},
		"the procedure's":               {procedure: none, tier: policy, want: repository.Compression{Algorithm: "none"}},
		"the data set's over the other": {dataSet: zstd(6), procedure: none, tier: policy, want: repository.Compression{Algorithm: "zstd", Level: 6}},
		"a level above the range":       {dataSet: zstd(19), tier: policy, want: repository.Compression{Algorithm: "zstd", Level: 9}},
		"an algorithm not allowed":      {dataSet: none, tier: map[string]any{"default": zstd(5)}, want: repository.Compression{Algorithm: "zstd", Level: 5}},
		"no tier policy":                {dataSet: zstd(19), want: repository.Compression{Algorithm: "zstd", Level: 19}},
	} {
		t.Run(name, func(t *testing.T) {
			if got := sealCompression(withCompression(tc.dataSet), withCompression(tc.procedure), withCompression(tc.tier)); got != tc.want {
				t.Fatalf("got %s, want %s", got, tc.want)
			}
		})
	}
}
