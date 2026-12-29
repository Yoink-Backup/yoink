package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/archive"
)

var guardedPoint = "sha256:" + strings.Repeat("5", 64)

// guardedCluster is a cluster with a DataSet and a point of it. A token is its caller's name; denied names the rights
// ("<verb> <resource>") no caller has.
type guardedCluster struct {
	g      *guarded
	dyn    *dynamicfake.FakeDynamicClient
	core   *fake.Clientset
	denied []string
	tokens []string
	clock  time.Time
}

func unstructuredOf(apiVersion, kind, namespace, name string, fields map[string]any) *unstructured.Unstructured {
	metadata := map[string]any{"name": name}
	if namespace != "" {
		metadata["namespace"] = namespace
	}
	object := map[string]any{"apiVersion": apiVersion, "kind": kind, "metadata": metadata}
	for k, v := range fields {
		object[k] = v
	}
	return &unstructured.Unstructured{Object: object}
}

func newGuardedCluster(t *testing.T, objects ...runtime.Object) *guardedCluster {
	t.Helper()
	version := api.Group + "/v1alpha2"
	ds := unstructuredOf(version, "DataSet", "shop", "orders", map[string]any{"spec": map[string]any{"procedureRef": map[string]any{"kind": "ClusterBackupProcedure", "name": "store-v1"}}})
	ds.SetUID("set-1")
	ds.SetGeneration(1)
	point := unstructuredOf(archive.GroupVersion.String(), "RecoveryPoint", "shop", "orders-1", map[string]any{"spec": map[string]any{
		"dataSet": map[string]any{"name": "orders"}, "id": guardedPoint, "run": "20261127t120000z", "tier": "t2",
		"copies": []any{map[string]any{"size": map[string]any{"storedBytes": int64(3 << 30)}}}}})
	tier := unstructuredOf(version, "BackupTier", "", "t2", map[string]any{"spec": map[string]any{"planRef": "pair"}})
	plan := unstructuredOf(version, "BackupPlan", "", "pair", map[string]any{"spec": map[string]any{"preservation": []any{map[string]any{"name": "long", "siteRef": "b", "storeClass": "keep"}}}})
	site := unstructuredOf(version, "BackupSite", "", "b", map[string]any{"spec": map[string]any{"stores": map[string]any{"keep": "b-keep"}}})
	store := unstructuredOf(version, "BackupStore", "", "b-keep", map[string]any{"spec": map[string]any{"immutability": map[string]any{"bucketDefault": map[string]any{"days": int64(3650)}}}})
	c := &guardedCluster{clock: time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)}
	c.dyn = dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		archive.RecoveryPoints: "RecoveryPointList", api.BackupTiers: "BackupTierList", api.Preservations: "PreservationList",
		api.Restores: "RestoreList", api.DataSets: "DataSetList",
	}, append([]runtime.Object{ds, point, tier, plan, site, store}, objects...)...)
	c.core = fake.NewClientset()
	confirm, err := newConfirmer(nil)
	if err != nil {
		t.Fatal(err)
	}
	confirm.now = func() time.Time { return c.clock }
	c.g = &guarded{cluster: "alpha", confirm: confirm, clients: func(token string) (kubernetes.Interface, dynamic.Interface, error) {
		c.tokens = append(c.tokens, token)
		c.core.PrependReactor("create", "selfsubjectreviews", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, &authenticationv1.SelfSubjectReview{Status: authenticationv1.SelfSubjectReviewStatus{UserInfo: authenticationv1.UserInfo{Username: token, UID: "uid-" + token}}}, nil
		})
		return c.core, c.dyn, nil
	}}
	c.core.PrependReactor("create", "selfsubjectaccessreviews", func(a k8stesting.Action) (bool, runtime.Object, error) {
		review := a.(k8stesting.CreateAction).GetObject().(*authorizationv1.SelfSubjectAccessReview).DeepCopy()
		attrs := review.Spec.ResourceAttributes
		review.Status.Allowed = !slices.Contains(c.denied, attrs.Verb+" "+attrs.Resource)
		return true, review, nil
	})
	return c
}

// writes are the changes made to the cluster's objects, a dry run excluded.
func (c *guardedCluster) writes() []string {
	var writes []string
	for _, a := range slices.Concat(c.dyn.Actions(), c.core.Actions()) {
		resource := a.GetResource().Resource
		if a.GetVerb() == "get" || a.GetVerb() == "list" || strings.HasPrefix(resource, "selfsubject") {
			continue
		}
		if create, ok := a.(k8stesting.CreateActionImpl); ok && len(create.CreateOptions.DryRun) > 0 {
			continue
		}
		writes = append(writes, a.GetVerb()+" "+resource)
	}
	return writes
}

type mcpResult struct {
	Result struct {
		IsError    bool           `json:"isError"`
		Structured map[string]any `json:"structuredContent"`
		Content    []struct {
			Text string `json:"text"`
		} `json:"content"`
		Tools []struct {
			Name        string `json:"name"`
			Description string `json:"description"`
			InputSchema struct {
				Required   []string       `json:"required"`
				Properties map[string]any `json:"properties"`
				Additional *bool          `json:"additionalProperties"`
			} `json:"inputSchema"`
		} `json:"tools"`
	} `json:"result"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// text is what the caller reads of the answer.
func (r mcpResult) text() string {
	if r.Error != nil {
		return r.Error.Message
	}
	var b strings.Builder
	for _, c := range r.Result.Content {
		b.WriteString(c.Text)
	}
	return b.String()
}

func (r mcpResult) failed() bool { return r.Error != nil || r.Result.IsError }

func (r mcpResult) confirmation() string {
	s, _ := r.Result.Structured["confirmation"].(string)
	return s
}

func (c *guardedCluster) mcp(t *testing.T, ctx context.Context, token, method string, params any) mcpResult {
	t.Helper()
	h := mcpServer{[]*clusterTools{{cluster: "cell", confirmed: c.g, start: func(context.Context, string, jobRequest) (string, int) { return "", http.StatusBadRequest }}}}
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/mcp", strings.NewReader(string(body)))
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	var result mcpResult
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	return result
}

func (c *guardedCluster) tool(t *testing.T, token, name string, args map[string]any) mcpResult {
	t.Helper()
	return c.mcp(t, t.Context(), token, "tools/call", map[string]any{"name": name, "arguments": args})
}

// with is a copy of arguments with one changed; a nil value removes it.
func with(args map[string]any, key string, value any) map[string]any {
	out := map[string]any{}
	for k, v := range args {
		out[k] = v
	}
	if value == nil {
		delete(out, key)
	} else {
		out[key] = value
	}
	return out
}

var preserveArgs = map[string]any{"namespace": "shop", "dataSet": "orders", "point": guardedPoint}

// planAndConfirm plans a preservation as alice and returns the arguments that confirm it.
func (c *guardedCluster) planPreservation(t *testing.T) map[string]any {
	t.Helper()
	plan := c.tool(t, "alice", "plan_preserve", preserveArgs)
	if plan.failed() || plan.confirmation() == "" {
		t.Fatalf("plan: %s", plan.text())
	}
	return with(with(preserveArgs, "confirmation", plan.confirmation()), "reason", "incident 7")
}

func (c *guardedCluster) preservations(t *testing.T) []unstructured.Unstructured {
	t.Helper()
	list, err := c.dyn.Resource(api.Preservations).Namespace("shop").List(t.Context(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return list.Items
}

func TestPlanPreserveOnlyReadsAndSaysWhatItCosts(t *testing.T) {
	c := newGuardedCluster(t)
	plan := c.tool(t, "alice", "plan_preserve", preserveArgs)
	for _, want := range []string{"3.0 GiB", "3650 days", "cannot be undone", "unencrypted", "user name", "Show this plan to the person"} {
		if !strings.Contains(plan.text(), want) {
			t.Errorf("no %q in %s", want, plan.text())
		}
	}
	if plan.failed() || plan.confirmation() == "" || len(c.writes()) != 0 || strings.Contains(plan.text(), "--another") {
		t.Fatalf("%v %s", c.writes(), plan.text())
	}
}

func TestPreserveCreatesOnceWithTheReason(t *testing.T) {
	c := newGuardedCluster(t)
	args := c.planPreservation(t)
	if got := c.tool(t, "alice", "preserve", args); got.failed() {
		t.Fatal(got.text())
	}
	made := c.preservations(t)
	if len(made) != 1 {
		t.Fatalf("%v", made)
	}
	spec, _, _ := unstructured.NestedMap(made[0].Object, "spec")
	if spec["point"] != guardedPoint || spec["class"] != "long" || spec["reason"] != "incident 7" {
		t.Fatalf("%v", spec)
	}
	again := c.tool(t, "alice", "preserve", args)
	if !again.failed() || !strings.Contains(again.text(), "once") || len(c.preservations(t)) != 1 {
		t.Fatalf("a confirmation used twice: %s", again.text())
	}
	// and on another replica, which did not see the first use
	other, err := newConfirmer(c.g.confirm.key)
	if err != nil {
		t.Fatal(err)
	}
	other.now = c.g.confirm.now
	c.g.confirm = other
	if elsewhere := c.tool(t, "alice", "preserve", args); !elsewhere.failed() || len(c.preservations(t)) != 1 {
		t.Fatalf("a confirmation used twice on two replicas: %s", elsewhere.text())
	}
}

func TestPreserveRefusals(t *testing.T) {
	for _, tc := range []struct {
		name   string
		token  string
		change func(t *testing.T, c *guardedCluster, args map[string]any) map[string]any
		want   string
	}{
		{"no confirmation", "alice", func(_ *testing.T, _ *guardedCluster, a map[string]any) map[string]any {
			return with(a, "confirmation", nil)
		}, "confirmation"},
		{"made-up confirmation", "alice", func(_ *testing.T, _ *guardedCluster, a map[string]any) map[string]any {
			return with(a, "confirmation", "e30.AAAA")
		}, "no confirmation of this console"},
		{"altered confirmation", "alice", func(_ *testing.T, _ *guardedCluster, a map[string]any) map[string]any {
			return with(a, "confirmation", "x"+a["confirmation"].(string))
		}, "altered"},
		{"another caller's", "bob", nil, "another caller"},
		{"expired", "alice", func(_ *testing.T, c *guardedCluster, a map[string]any) map[string]any {
			c.clock = c.clock.Add(confirmationLifetime)
			return a
		}, "expired"},
		{"another point", "alice", func(_ *testing.T, _ *guardedCluster, a map[string]any) map[string]any {
			return with(a, "point", "sha256:"+strings.Repeat("6", 64))
		}, "another cluster, data set or point"},
		{"another data set", "alice", func(_ *testing.T, _ *guardedCluster, a map[string]any) map[string]any {
			return with(a, "dataSet", "carts")
		}, "another cluster, data set or point"},
		{"another cluster", "alice", func(_ *testing.T, c *guardedCluster, a map[string]any) map[string]any {
			c.g.cluster = "bravo"
			return a
		}, "another cluster, data set or point"},
		{"replaced data set", "alice", func(t *testing.T, c *guardedCluster, a map[string]any) map[string]any {
			ds, err := c.dyn.Resource(api.DataSets).Namespace("shop").Get(t.Context(), "orders", metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			ds.SetUID("set-2")
			if _, err := c.dyn.Resource(api.DataSets).Namespace("shop").Update(t.Context(), ds, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
			c.dyn.ClearActions()
			return a
		}, "changed since the plan"},
		{"missing reason", "alice", func(_ *testing.T, _ *guardedCluster, a map[string]any) map[string]any { return with(a, "reason", "  ") }, "reason"},
		{"long reason", "alice", func(_ *testing.T, _ *guardedCluster, a map[string]any) map[string]any {
			return with(a, "reason", strings.Repeat("x", 257))
		}, "reason"},
		{"missing right", "alice", func(_ *testing.T, c *guardedCluster, a map[string]any) map[string]any {
			c.denied = []string{"create preservations"}
			return a
		}, "You may not create preservations"},
		{"another copy", "alice", func(_ *testing.T, _ *guardedCluster, a map[string]any) map[string]any {
			return with(a, "another", "true")
		}, "another"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newGuardedCluster(t)
			args := c.planPreservation(t)
			if tc.change != nil {
				args = tc.change(t, c, args)
			}
			got := c.tool(t, tc.token, "preserve", args)
			if !got.failed() || !strings.Contains(got.text(), tc.want) || len(c.writes()) != 0 {
				t.Fatalf("want a refusal with %q: %s (writes %v)", tc.want, got.text(), c.writes())
			}
		})
	}
}

func TestPlanPreserveRefusals(t *testing.T) {
	c := newGuardedCluster(t)
	if got := c.tool(t, "alice", "plan_preserve", with(preserveArgs, "another", "true")); !got.failed() {
		t.Error("a second copy was planned:", got.text())
	}
	c.denied = []string{"create preservations"}
	if got := c.tool(t, "alice", "plan_preserve", preserveArgs); !got.failed() || !strings.Contains(got.text(), "may not") || got.confirmation() != "" {
		t.Error("a plan without the right:", got.text())
	}
	c.denied = nil
	if got := c.tool(t, "alice", "preserve", c.planPreservation(t)); got.failed() {
		t.Fatal(got.text())
	}
	if got := c.tool(t, "alice", "plan_preserve", preserveArgs); !got.failed() || !strings.Contains(got.text(), "being preserved") || strings.Contains(got.text(), "--another") {
		t.Error("a point preserved already:", got.text())
	}
}

// Every read and write of an action is made with the clients of the caller's own token.
func TestAnActionUsesOnlyTheCallersToken(t *testing.T) {
	c := newGuardedCluster(t)
	if got := c.tool(t, "alice", "preserve", c.planPreservation(t)); got.failed() {
		t.Fatal(got.text())
	}
	if len(c.tokens) == 0 || slices.ContainsFunc(c.tokens, func(token string) bool { return token != "alice" }) {
		t.Fatalf("%v", c.tokens)
	}
}

func TestTheGuardedToolsAreOfferedOnlyWithJobs(t *testing.T) {
	c := newGuardedCluster(t)
	for _, tool := range c.mcp(t, t.Context(), "alice", "tools/list", nil).Result.Tools {
		if tool.Name == "preserve" {
			if !slices.Equal(tool.InputSchema.Required, []string{"namespace", "dataSet", "point", "confirmation", "reason"}) ||
				tool.InputSchema.Additional == nil || *tool.InputSchema.Additional || !strings.Contains(tool.Description, "Show") {
				t.Errorf("%+v", tool)
			}
		}
	}
	// a console without --enable-jobs has no starter and no guarded actions
	h := mcpServer{[]*clusterTools{{cluster: "cell"}}}
	r := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"plan_preserve","arguments":{}}}`))
	r.Header.Set("Authorization", "Bearer alice")
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if !strings.Contains(w.Body.String(), "Unknown tool") {
		t.Fatal(w.Body)
	}
}
