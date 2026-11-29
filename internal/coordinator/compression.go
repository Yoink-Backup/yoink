package coordinator

import (
	"slices"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/Yoink-Backup/yoink/internal/repository"
)

// sealCompression is how a seal compresses a point's chunks: the frozen DataSet's choice, else its frozen procedure's,
// else the tier's default, else repository.DefaultCompression. A choice the tier does not allow takes the tier's
// default; a zstd level outside the tier's range takes the nearest level within it.
func sealCompression(dataSet, procedure, tier *unstructured.Unstructured) repository.Compression {
	policy, hasPolicy := nested(tier, "spec", "compression")
	def := repository.DefaultCompression
	if hasPolicy {
		if d, ok := compressionOf(policy["default"]); ok {
			def = d
		}
	}
	chosen, ok := repository.Compression{}, false
	for _, o := range []*unstructured.Unstructured{dataSet, procedure} {
		if c, found := nested(o, "spec", "compression"); found {
			if chosen, ok = compressionOf(c); ok {
				break
			}
		}
	}
	if !ok {
		return def
	}
	if !hasPolicy {
		return chosen
	}
	allowed := []string{def.Algorithm}
	if list, found := policy["algorithms"].([]any); found {
		allowed = allowed[:0]
		for _, a := range list {
			if s, isString := a.(string); isString {
				allowed = append(allowed, s)
			}
		}
	}
	if !slices.Contains(allowed, chosen.Algorithm) {
		return def
	}
	if chosen.Algorithm == repository.CompressionZstd {
		low, high := int64(1), int64(22)
		if v, found := policy["minLevel"].(int64); found {
			low = v
		}
		if v, found := policy["maxLevel"].(int64); found {
			high = v
		}
		chosen.Level = int(min(max(int64(chosen.Level), low), high))
	}
	return chosen
}

// nested is the object at a path of o, false when o or the path is absent.
func nested(o *unstructured.Unstructured, path ...string) (map[string]any, bool) {
	if o == nil {
		return nil, false
	}
	m, found, err := unstructured.NestedMap(o.Object, path...)
	return m, found && err == nil
}

// compressionOf reads a Compression of the API, false when it is none the seal knows.
func compressionOf(v any) (repository.Compression, bool) {
	m, isMap := v.(map[string]any)
	if !isMap {
		return repository.Compression{}, false
	}
	algorithm, _ := m["algorithm"].(string)
	level, _ := m["level"].(int64)
	c := repository.Compression{Algorithm: algorithm, Level: int(level)}
	return c, c.Validate() == nil
}
