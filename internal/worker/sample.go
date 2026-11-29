package worker

import (
	"crypto/sha256"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/Yoink-Backup/yoink/internal/repository"
)

// A restore test writes a sample of each object set into its private target, not the whole set: enough to prove that
// every form of object the set holds goes back into an object store and reads back as it was, while the step checks
// every object of the set against its index straight from the repository. The sample is the same for every restore
// test of a point.

// Sample bounds a restore test's sample: the objects it adds beyond one of each form, and their bytes.
type Sample struct {
	MaxObjects int
	MaxBytes   int64
}

// DefaultSample is a restore test's sample when its step bounds none.
var DefaultSample = Sample{MaxObjects: 64, MaxBytes: 512 << 20}

// sampleForms are the forms of object a sample carries one of each of, the smallest object of the form, whatever its
// bounds: keys that start with @ (scoped packages), keys with percent-encoded bytes, spaces or plus signs, or bytes
// beyond ASCII, nested and flat keys, an object of several stored parts (a multipart write), objects with user
// metadata or content headers beyond the type, empty objects, and versions written with and without the source
// bucket's versioning.
var sampleForms = []func(repository.BucketObject) bool{
	func(o repository.BucketObject) bool { return strings.HasPrefix(o.Key, "@") },
	func(o repository.BucketObject) bool { return strings.Contains(o.Key, "%") },
	func(o repository.BucketObject) bool { return strings.ContainsAny(o.Key, " +") },
	func(o repository.BucketObject) bool { return !isASCII(o.Key) },
	func(o repository.BucketObject) bool { return strings.Contains(o.Key, "/") },
	func(o repository.BucketObject) bool { return !strings.Contains(o.Key, "/") },
	func(o repository.BucketObject) bool { return len(o.Parts) > 1 },
	func(o repository.BucketObject) bool {
		for name := range o.Metadata {
			if name != "content-type" {
				return true
			}
		}
		return false
	},
	func(o repository.BucketObject) bool { return o.Size == 0 },
	func(o repository.BucketObject) bool { return o.SourceVersion == nullVersion },
	func(o repository.BucketObject) bool { return o.SourceVersion != nullVersion },
}

func isASCII(s string) bool {
	for i := range len(s) {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// ChooseSample picks a restore test's sample of an object set, as positions in objects, sorted: the smallest object of
// each form the set holds (sampleForms), then objects in the order of their keys' SHA-256, as many as fit the bounds.
// The same set always gives the same sample.
func ChooseSample(objects []repository.BucketObject, bounds Sample) []int {
	rank := make([][32]byte, len(objects))
	order := make([]int, len(objects))
	for i, o := range objects {
		rank[i], order[i] = sha256.Sum256([]byte(o.Key)), i
	}
	slices.SortFunc(order, func(a, b int) int { return slices.Compare(rank[a][:], rank[b][:]) })
	chosen := map[int]bool{}
	for _, form := range sampleForms {
		best := -1
		for _, i := range order {
			if form(objects[i]) && (best < 0 || objects[i].Size < objects[best].Size) {
				best = i
			}
		}
		if best >= 0 {
			chosen[best] = true
		}
	}
	added, bytes := 0, int64(0)
	for _, i := range order {
		if added >= bounds.MaxObjects {
			break
		}
		if chosen[i] || bytes+objects[i].Size > bounds.MaxBytes {
			continue
		}
		chosen[i], added, bytes = true, added+1, bytes+objects[i].Size
	}
	out := make([]int, 0, len(chosen))
	for i := range chosen {
		out = append(out, i)
	}
	slices.Sort(out)
	return out
}
