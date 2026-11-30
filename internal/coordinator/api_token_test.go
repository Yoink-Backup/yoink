package coordinator

import (
	"strings"
	"testing"

	authentication "k8s.io/api/authentication/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	kruntime "k8s.io/apimachinery/pkg/runtime"
	kt "k8s.io/client-go/testing"
)

// withAPITokenGrant makes the env's subject a ServiceAccount whose annotation names consent, and its first capture
// step bind the grant cluster-reader of an API server token of the subject, read as KUBE_TOKEN. The returned requests
// receive every TokenRequest the coordinator makes.
func withAPITokenGrant(t *testing.T, e *env, kind, consent string) *[]*authentication.TokenRequest {
	t.Helper()
	sa := object("v1", "ServiceAccount", "shop", "cluster-reader", nil)
	delete(sa.Object, "spec")
	if consent != "" {
		sa.SetAnnotations(map[string]string{APITokenAnnotation: consent})
	}
	e.reg.subject = sa
	grant := object(g, "ClusterBackupGrant", "", "cluster-reader", map[string]any{"subjects": []any{map[string]any{
		"apiVersion": "v1", "kind": kind, "apiServerToken": map[string]any{"expirationSeconds": int64(1800)},
	}}})
	format := object(g, "ClusterBindingFormat", "", "kube-api", map[string]any{"env": map[string]any{"KUBE_TOKEN": "token"}})
	for _, o := range []*unstructured.Unstructured{grant, format} {
		gvr := Grants
		if o.GetKind() == "ClusterBindingFormat" {
			gvr = Formats
		}
		if _, err := e.platform.Resource(gvr).Create(t.Context(), o, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.kube.CoreV1().ConfigMaps("shop").Create(t.Context(), &core.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "kube-root-ca.crt"}, Data: map[string]string{"ca.crt": "CA"},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	var requests []*authentication.TokenRequest
	e.kube.PrependReactor("create", "serviceaccounts", func(a kt.Action) (bool, kruntime.Object, error) {
		if a.GetSubresource() != "token" {
			return false, nil, nil
		}
		tr := a.(kt.CreateAction).GetObject().(*authentication.TokenRequest).DeepCopy()
		tr.Name = a.(kt.CreateActionImpl).Name
		requests = append(requests, tr)
		tr.Status.Token = "issued-token"
		return true, tr, nil
	})
	_ = unstructured.SetNestedField(e.reg.catalog.Procedure.Object, map[string]any{
		"from": "subjectRef", "grantRef": "cluster-reader", "configRef": "kube-api",
	}, "spec", "captureBindings", "sourceReader")
	return &requests
}

// An apiServerToken grant gives a step a token of the subject's ServiceAccount for the API server: requested by the
// coordinator for that step alone, for the API server's audiences, expiring with the step's Job within the grant's
// expiry, bound to the Job's own Secret, and handed to the step with the cluster's CA certificate in the Job's grant
// copy. It is the one token for the cluster a step gets.
func TestAnAPIServerTokenGrantGivesTheStepABoundShortLivedTokenOfTheSubject(t *testing.T) {
	e := newEnv(t)
	requests := withAPITokenGrant(t, e, "ServiceAccount", "cluster-reader")
	r := e.runner()
	r.APIAudiences = []string{"https://kubernetes.default.svc"}
	for range 3 {
		if err := r.Reconcile(t.Context(), e.get()); err != nil {
			t.Fatal(err)
		}
	}
	job := runName(e.get().GetUID(), 1, 1)
	j, err := e.kube.BatchV1().Jobs("shop").Get(t.Context(), job, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if *j.Spec.Suspend {
		t.Fatalf("the dispatcher did not release the step: %+v", e.status())
	}
	if len(*requests) != 1 {
		t.Fatalf("%d token requests", len(*requests))
	}
	tr := (*requests)[0]
	anchor, err := e.kube.CoreV1().Secrets("shop").Get(t.Context(), job+"-api-token", metav1.GetOptions{})
	if err != nil || anchor.OwnerReferences[0].UID != j.UID || !*anchor.Immutable {
		t.Fatalf("the token's Secret %+v, %v", anchor, err)
	}
	if tr.Name != "cluster-reader" || strings.Join(tr.Spec.Audiences, ",") != "https://kubernetes.default.svc" ||
		*tr.Spec.ExpirationSeconds != 1800 || tr.Spec.BoundObjectRef == nil || tr.Spec.BoundObjectRef.Kind != "Secret" ||
		tr.Spec.BoundObjectRef.Name != job+"-api-token" || tr.Spec.BoundObjectRef.UID != anchor.UID {
		t.Fatalf("token request %s %+v", tr.Name, tr.Spec)
	}
	grant, err := e.kube.CoreV1().Secrets("shop").Get(t.Context(), job+"-grant", metav1.GetOptions{})
	if err != nil || string(grant.Data[APITokenKey]) != "issued-token" || string(grant.Data[APICAKey]) != "CA" {
		t.Fatalf("grant copy %+v, %v", grant, err)
	}
	var found bool
	for _, c := range j.Spec.Template.Spec.InitContainers {
		for _, v := range c.Env {
			if v.Name == "KUBE_TOKEN" && v.ValueFrom.SecretKeyRef.Name == job+"-grant" && v.ValueFrom.SecretKeyRef.Key == APITokenKey {
				found = true
			}
		}
	}
	if !found {
		t.Fatal("the step reads no KUBE_TOKEN from its grant copy")
	}
	// a later pass requests no second token
	if err := r.Reconcile(t.Context(), e.get()); err != nil {
		t.Fatal(err)
	}
	if len(*requests) != 1 {
		t.Fatalf("%d token requests after another pass", len(*requests))
	}
}

// Without both consents there is no token: a grant for another kind than ServiceAccount, and a ServiceAccount whose
// annotation names no grant or another one, fail the run as an invalid declaration before any token is requested.
func TestAnAPIServerTokenNeedsAServiceAccountThatNamesTheGrant(t *testing.T) {
	for name, c := range map[string]struct{ kind, consent, message string }{
		"another kind":  {"Database", "cluster-reader", "grant has no rule"},
		"no consent":    {"ServiceAccount", "", "does not consent"},
		"another grant": {"ServiceAccount", "other-grant", "does not consent"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			requests := withAPITokenGrant(t, e, c.kind, c.consent)
			if c.kind != "ServiceAccount" {
				// the grant's rule names the kind; the subject stays a ServiceAccount
				e.reg.subject.SetAPIVersion("v1")
			}
			for range 3 {
				if err := e.reconcile(); err != nil {
					t.Fatal(err)
				}
			}
			s := e.status()
			if s.Phase != PhaseFailed || s.Reason != "InvalidDeclaration" || !strings.Contains(s.Message, c.message) {
				t.Fatalf("phase %s %s: %s", s.Phase, s.Reason, s.Message)
			}
			if len(*requests) != 0 {
				t.Fatalf("%d token requests", len(*requests))
			}
		})
	}
}

// The grant itself refuses an API server token for any subject but a ServiceAccount, and one that expires outside 10
// to 60 minutes.
func TestAnAPIServerTokenGrantResolvesForAServiceAccountAlone(t *testing.T) {
	grant := Grant{Subjects: []GrantSubject{
		{APIVersion: "platform.example/v1", Kind: "Database", APIToken: &APITokenGrant{}},
		{APIVersion: "v1", Kind: "ServiceAccount", APIToken: &APITokenGrant{ExpirationSeconds: 60}},
	}}
	db := object("platform.example/v1", "Database", "shop", "orders", nil)
	if _, err := grant.Resolve("shop", db); err == nil || !strings.Contains(err.Error(), "ServiceAccount alone") {
		t.Fatalf("a Database's API server token: %v", err)
	}
	sa := object("v1", "ServiceAccount", "shop", "reader", nil)
	if _, err := grant.Resolve("shop", sa); err == nil || !strings.Contains(err.Error(), "10 to 60 minutes") {
		t.Fatalf("a one-minute token: %v", err)
	}
	grant.Subjects[1].APIToken.ExpirationSeconds = 0
	got, err := grant.Resolve("shop", sa)
	if err != nil || got.APIToken.ExpirationSeconds != 3600 || strings.Join(got.AllKeys(), ",") != "ca.crt,token" {
		t.Fatalf("%+v %v", got, err)
	}
}
