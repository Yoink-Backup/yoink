// Package recorded holds the components' Kubernetes API requests in tests to their declared permissions
// (internal/permissions): a test hands the code under test a recorded view of its fake clients, naming the roles whose
// code it is, and the package's TestMain (Main) fails when a recorded request is one of those roles does not grant.
// Only tests import it.
package recorded

import (
	"context"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	kruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/metadata"
	kt "k8s.io/client-go/testing"

	"github.com/Yoink-Backup/yoink/internal/permissions"
)

// request is one kind of request recorded code made: by which recorder, in which namespace, its group, resource (with a
// subresource as resource/sub), verb and, where RBAC can restrict it, the object's name.
type request struct {
	by                    *Recorder
	namespace             string
	group, resource, verb string
	name                  string
}

func (q request) String() string {
	return fmt.Sprintf("%s: %s %q %s %s in namespace %q", q.by, q.verb, q.group, q.resource, q.name, q.namespace)
}

var (
	mu       sync.Mutex
	requests = map[request]bool{}
)

// everyIdentity are the requests every authenticated identity may make (the built-in role system:basic-user), which
// no component's role needs to grant.
var everyIdentity = map[[3]string]bool{
	{"authentication.k8s.io", "selfsubjectreviews", "create"}:      true,
	{"authorization.k8s.io", "selfsubjectaccessreviews", "create"}: true,
	{"authorization.k8s.io", "selfsubjectrulesreviews", "create"}:  true,
}

// Recorder records the requests of the code of one or more roles: code several components run, such as a resolver
// both the enrollment runner and the restore reviewer use, needs its requests granted to each of them (For). Code that
// runs with one account holding several roles, each bound in its own namespace, needs each request granted by one of
// them (Account).
type Recorder struct {
	// Namespace is the roles' own namespace in the test, where their namespace rules hold (For).
	Namespace string
	Roles     []string
	// Bound are the account's roles by the namespace each is bound in (Account).
	Bound map[string]string
}

// For records for the roles, whose own namespace in the test is namespace (empty when they have none).
func For(namespace string, roles ...string) *Recorder {
	return &Recorder{Namespace: namespace, Roles: roles}
}

// Account records for one account whose roles are bound each in one namespace of the test (role: namespace): a
// request needs a grant of the role bound where it is made.
func Account(bound map[string]string) *Recorder {
	return &Recorder{Bound: bound}
}

func (r *Recorder) String() string {
	if r.Bound != nil {
		roles := make([]string, 0, len(r.Bound))
		for role, ns := range r.Bound {
			roles = append(roles, role+" in "+ns)
		}
		sort.Strings(roles)
		return "account of " + strings.Join(roles, ", ")
	}
	return strings.Join(r.Roles, ", ")
}

// granted reports whether the roles grant one request: each of For's roles, or one of Account's where it is bound.
// storeGroups stand for a deployment's subject kinds, whose verbs a role's subjects name.
func (r *Recorder) granted(roles map[string]permissions.Section, q request, storeGroups []string) (bool, string) {
	grants := func(role string, own bool) (bool, string) {
		declared, ok := roles[role]
		if !ok {
			return false, " (role " + role + " is not declared)"
		}
		if slices.Contains(storeGroups, q.group) && slices.Contains(declared.Subjects, q.verb) {
			return true, ""
		}
		return declared.Grants(own, q.group, q.resource, q.verb, q.name), ""
	}
	if r.Bound != nil {
		var why string
		for role, ns := range r.Bound {
			ok, missing := grants(role, q.namespace == ns)
			if ok {
				return true, ""
			}
			why += missing
		}
		return false, why
	}
	for _, role := range r.Roles {
		if ok, why := grants(role, r.Namespace != "" && q.namespace == r.Namespace); !ok {
			return false, " (" + role + why + ")"
		}
	}
	return true, ""
}

func (r *Recorder) note(namespace string, gvr schema.GroupVersionResource, subresource, verb, name string) {
	resource := gvr.Resource
	if subresource != "" {
		resource += "/" + subresource
	}
	// the fake clientset's name of the verb RBAC calls deletecollection
	if verb == "delete-collection" {
		verb = "deletecollection"
	}
	// RBAC restricts no create, list, watch or deletecollection by name
	if slices.Contains([]string{"create", "list", "watch", "deletecollection"}, verb) {
		name = ""
	}
	if everyIdentity[[3]string{gvr.Group, resource, verb}] {
		return
	}
	mu.Lock()
	defer mu.Unlock()
	requests[request{by: r, namespace: namespace, group: gvr.Group, resource: resource, verb: verb, name: name}] = true
}

// Kube is the code's view of a test's fake clientset: the same objects and reactors, with every request recorded. The
// test keeps using the clientset itself for its fixtures and checks, which are not recorded.
func (r *Recorder) Kube(kube *fake.Clientset) *fake.Clientset {
	// a clientset of its own, for its discovery, whose reactions are the test's
	view := fake.NewClientset()
	view.ReactionChain, view.WatchReactionChain, view.ProxyReactionChain = nil, nil, nil
	view.AddReactor("*", "*", func(a kt.Action) (bool, kruntime.Object, error) {
		if discoveryAction(a) {
			// API discovery, which RBAC grants every account (system:discovery): the test's served resources answer it
			view.Resources = kube.Resources
			return false, nil, nil
		}
		name := ""
		if n, ok := a.(interface{ GetName() string }); ok {
			name = n.GetName()
		} else if u, ok := a.(kt.UpdateAction); ok {
			// an update names its object in the object itself
			if o, err := meta.Accessor(u.GetObject()); err == nil {
				name = o.GetName()
			}
		}
		r.note(a.GetNamespace(), a.GetResource(), a.GetSubresource(), a.GetVerb(), name)
		obj, err := kube.Invokes(a, nil)
		if obj == nil && err == nil {
			// nothing of the clientset's answered (a Pod's log): the call's own default does
			return false, nil, nil
		}
		return true, obj, err
	})
	view.AddWatchReactor("*", func(a kt.Action) (bool, watch.Interface, error) {
		r.note(a.GetNamespace(), a.GetResource(), "", "watch", "")
		w, err := kube.InvokesWatch(a)
		return true, w, err
	})
	return view
}

// discoveryAction is a fake discovery's request: of the server's resources, groups or version, which name no resource.
func discoveryAction(a kt.Action) bool {
	gvr := a.GetResource()
	return gvr.Group == "" && gvr.Version == "" && a.GetNamespace() == "" && slices.Contains([]string{"resource", "group", "version"}, gvr.Resource)
}

// Dynamic is the code's view of a test's dynamic client, recording every request as Kube does.
func (r *Recorder) Dynamic(client dynamic.Interface) dynamic.Interface {
	return recordingDynamic{client, r}
}

// Metadata is the code's view of a test's metadata client, recording every request as Kube does.
func (r *Recorder) Metadata(client metadata.Interface) metadata.Interface {
	return recordingMetadata{client, r}
}

// Main runs a package's tests and then fails it when any recorded request is one its role does not grant. storeGroups
// are the API groups of the tests' subject and input kinds, which stand for a deployment's subject kinds: a request on
// them needs a verb of the role's subjects.
func Main(m *testing.M, storeGroups ...string) {
	code := m.Run()
	if code == 0 {
		if missing := Undeclared(storeGroups...); len(missing) > 0 {
			fmt.Fprintf(os.Stderr, "FAIL requests their roles' declarations (internal/permissions/declared) do not grant:\n  %s\n", strings.Join(missing, "\n  "))
			code = 1
		}
	}
	os.Exit(code)
}

// Undeclared lists the recorded requests their roles do not grant.
func Undeclared(storeGroups ...string) []string {
	roles, err := permissions.Roles()
	if err != nil {
		return []string{err.Error()}
	}
	mu.Lock()
	defer mu.Unlock()
	var missing []string
	for q := range requests {
		if ok, why := q.by.granted(roles, q, storeGroups); !ok {
			missing = append(missing, q.String()+why)
		}
	}
	sort.Strings(missing)
	return missing
}

type recordingDynamic struct {
	dynamic.Interface
	r *Recorder
}

func (d recordingDynamic) Resource(gvr schema.GroupVersionResource) dynamic.NamespaceableResourceInterface {
	return recordingResource{d.Interface.Resource(gvr), d.r, gvr, ""}
}

type recordingResource struct {
	dynamic.NamespaceableResourceInterface
	r         *Recorder
	gvr       schema.GroupVersionResource
	namespace string
}

func (r recordingResource) Namespace(ns string) dynamic.ResourceInterface {
	return recordingResource{r.NamespaceableResourceInterface, r.r, r.gvr, ns}
}

func (r recordingResource) target() dynamic.ResourceInterface {
	if r.namespace == "" {
		return r.NamespaceableResourceInterface
	}
	return r.NamespaceableResourceInterface.Namespace(r.namespace)
}

func (r recordingResource) note(verb, name string, subresources []string) {
	r.r.note(r.namespace, r.gvr, strings.Join(subresources, "/"), verb, name)
}

func (r recordingResource) Create(ctx context.Context, obj *unstructured.Unstructured, o metav1.CreateOptions, sub ...string) (*unstructured.Unstructured, error) {
	r.note("create", "", sub)
	return r.target().Create(ctx, obj, o, sub...)
}

func (r recordingResource) Update(ctx context.Context, obj *unstructured.Unstructured, o metav1.UpdateOptions, sub ...string) (*unstructured.Unstructured, error) {
	r.note("update", obj.GetName(), sub)
	return r.target().Update(ctx, obj, o, sub...)
}

func (r recordingResource) UpdateStatus(ctx context.Context, obj *unstructured.Unstructured, o metav1.UpdateOptions) (*unstructured.Unstructured, error) {
	r.note("update", obj.GetName(), []string{"status"})
	return r.target().UpdateStatus(ctx, obj, o)
}

func (r recordingResource) Delete(ctx context.Context, name string, o metav1.DeleteOptions, sub ...string) error {
	r.note("delete", name, sub)
	return r.target().Delete(ctx, name, o, sub...)
}

func (r recordingResource) DeleteCollection(ctx context.Context, o metav1.DeleteOptions, l metav1.ListOptions) error {
	r.note("deletecollection", "", nil)
	return r.target().DeleteCollection(ctx, o, l)
}

func (r recordingResource) Get(ctx context.Context, name string, o metav1.GetOptions, sub ...string) (*unstructured.Unstructured, error) {
	r.note("get", name, sub)
	return r.target().Get(ctx, name, o, sub...)
}

func (r recordingResource) List(ctx context.Context, o metav1.ListOptions) (*unstructured.UnstructuredList, error) {
	r.note("list", "", nil)
	return r.target().List(ctx, o)
}

func (r recordingResource) Watch(ctx context.Context, o metav1.ListOptions) (watch.Interface, error) {
	r.note("watch", "", nil)
	return r.target().Watch(ctx, o)
}

func (r recordingResource) Patch(ctx context.Context, name string, pt types.PatchType, data []byte, o metav1.PatchOptions, sub ...string) (*unstructured.Unstructured, error) {
	r.note("patch", name, sub)
	return r.target().Patch(ctx, name, pt, data, o, sub...)
}

func (r recordingResource) Apply(ctx context.Context, name string, obj *unstructured.Unstructured, o metav1.ApplyOptions, sub ...string) (*unstructured.Unstructured, error) {
	r.note("patch", name, sub)
	return r.target().Apply(ctx, name, obj, o, sub...)
}

func (r recordingResource) ApplyStatus(ctx context.Context, name string, obj *unstructured.Unstructured, o metav1.ApplyOptions) (*unstructured.Unstructured, error) {
	r.note("patch", name, []string{"status"})
	return r.target().ApplyStatus(ctx, name, obj, o)
}

type recordingMetadata struct {
	metadata.Interface
	r *Recorder
}

func (m recordingMetadata) Resource(gvr schema.GroupVersionResource) metadata.Getter {
	return recordingGetter{m.Interface.Resource(gvr), m.r, gvr, ""}
}

type recordingGetter struct {
	metadata.Getter
	r         *Recorder
	gvr       schema.GroupVersionResource
	namespace string
}

func (g recordingGetter) Namespace(ns string) metadata.ResourceInterface {
	return recordingGetter{g.Getter, g.r, g.gvr, ns}
}

func (g recordingGetter) target() metadata.ResourceInterface {
	if g.namespace == "" {
		return g.Getter
	}
	return g.Getter.Namespace(g.namespace)
}

func (g recordingGetter) note(verb, name string, subresources []string) {
	g.r.note(g.namespace, g.gvr, strings.Join(subresources, "/"), verb, name)
}

func (g recordingGetter) Delete(ctx context.Context, name string, o metav1.DeleteOptions, sub ...string) error {
	g.note("delete", name, sub)
	return g.target().Delete(ctx, name, o, sub...)
}

func (g recordingGetter) DeleteCollection(ctx context.Context, o metav1.DeleteOptions, l metav1.ListOptions) error {
	g.note("deletecollection", "", nil)
	return g.target().DeleteCollection(ctx, o, l)
}

func (g recordingGetter) Get(ctx context.Context, name string, o metav1.GetOptions, sub ...string) (*metav1.PartialObjectMetadata, error) {
	g.note("get", name, sub)
	return g.target().Get(ctx, name, o, sub...)
}

func (g recordingGetter) List(ctx context.Context, o metav1.ListOptions) (*metav1.PartialObjectMetadataList, error) {
	g.note("list", "", nil)
	return g.target().List(ctx, o)
}

func (g recordingGetter) Watch(ctx context.Context, o metav1.ListOptions) (watch.Interface, error) {
	g.note("watch", "", nil)
	return g.target().Watch(ctx, o)
}

func (g recordingGetter) Patch(ctx context.Context, name string, pt types.PatchType, data []byte, o metav1.PatchOptions, sub ...string) (*metav1.PartialObjectMetadata, error) {
	g.note("patch", name, sub)
	return g.target().Patch(ctx, name, pt, data, o, sub...)
}
