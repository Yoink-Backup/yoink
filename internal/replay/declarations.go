package replay

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"regexp"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utiljson "k8s.io/apimachinery/pkg/util/json"
	"sigs.k8s.io/yaml"

	"github.com/Yoink-Backup/yoink/internal/api"
)

// Declarations are the declarations as they are now that a person names for a replay (--catalog): a cluster's
// objects as `kubectl get -o json` lists them, or the manifests a chart renders. A rendered declaration has no live
// identity: it counts as one created now, of generation 1, so that it replaces every earlier generation a point froze
// where it declares allEarlier, and replaces nothing when its spec is the frozen one's.
type Declarations struct {
	objects []*unstructured.Unstructured
}

// ParseDeclarations reads JSON or YAML documents (separated by ---), each an object or a List of objects; objects of
// another API group than the platform's are left out, so a whole rendered chart may be named.
func ParseDeclarations(raw []byte, now time.Time) (*Declarations, error) {
	d := &Declarations{}
	for i, doc := range documentSeparator.Split(string(raw), -1) {
		if len(bytes.TrimSpace([]byte(doc))) == 0 {
			continue
		}
		data, err := yaml.YAMLToJSON([]byte(doc))
		if err != nil {
			return nil, fmt.Errorf("document %d: %w", i+1, err)
		}
		if string(data) == "null" {
			continue
		}
		var obj unstructured.Unstructured
		// integers stay int64, as a generation is read
		if err := utiljson.Unmarshal(data, &obj.Object); err != nil {
			return nil, fmt.Errorf("document %d: %w", i+1, err)
		}
		if err := d.add(&obj, now); err != nil {
			return nil, fmt.Errorf("document %d: %w", i+1, err)
		}
	}
	return d, nil
}

var documentSeparator = regexp.MustCompile(`(?m)^---[ \t]*$`)

func (d *Declarations) add(obj *unstructured.Unstructured, now time.Time) error {
	if obj.IsList() {
		return obj.EachListItem(func(item runtime.Object) error {
			u, ok := item.(*unstructured.Unstructured)
			if !ok {
				return errors.New("a List item is no object")
			}
			return d.add(u, now)
		})
	}
	if obj.GroupVersionKind().Group != api.Group {
		return nil
	}
	if obj.GetName() == "" || obj.GetKind() == "" {
		return errors.New("a declaration without kind or name")
	}
	if obj.GetUID() == "" {
		obj.SetUID(types.UID("rendered:" + obj.GetKind() + "/" + obj.GetNamespace() + "/" + obj.GetName()))
		obj.SetGeneration(1)
		obj.SetCreationTimestamp(metav1.NewTime(now))
	}
	d.objects = append(d.objects, obj)
	return nil
}

// Find implements procedure.Declarations over the named declarations.
func (d *Declarations) Find(_ context.Context, kind, namespace, name string) (*unstructured.Unstructured, error) {
	if d == nil {
		return nil, nil
	}
	var found *unstructured.Unstructured
	for _, obj := range d.objects {
		if obj.GetKind() != kind || obj.GetName() != name || (namespace != "" && obj.GetNamespace() != "" && obj.GetNamespace() != namespace) {
			continue
		}
		if found != nil {
			return nil, fmt.Errorf("--catalog names %s %s twice", kind, name)
		}
		found = obj
	}
	return found, nil
}
