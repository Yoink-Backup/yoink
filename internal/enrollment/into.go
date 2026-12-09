package enrollment

import (
	"context"
	"errors"
	"fmt"

	authorizationv1 "k8s.io/api/authorization/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/Yoink-Backup/yoink/internal/api"
)

// StoreType is a kind of store by its API version and kind.
type StoreType struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
}

func (t StoreType) String() string { return t.APIVersion + " " + t.Kind }

// IntoTargets returns the kinds of existing store a procedure's points may be restored into (spec.into.targetTypes), the
// move of an app's data into a new store of its own, by its steps actions.into. A procedure that declares nothing
// restores into no other store; a declaration without a kind or without steps, or a kind without its API version, is
// an error, and so are steps without the declaration or a beside, whose new store they write into.
func IntoTargets(proc *unstructured.Unstructured) ([]StoreType, error) {
	steps, _, err := unstructured.NestedSlice(proc.Object, "spec", "actions", "into")
	if err != nil {
		return nil, err
	}
	raw, found, err := unstructured.NestedFieldNoCopy(proc.Object, "spec", "into")
	if err != nil || !found {
		// a beside's steps write into the new store it creates, which needs no kinds of existing store
		if _, beside, _ := unstructured.NestedFieldNoCopy(proc.Object, "spec", "beside"); err == nil && len(steps) > 0 && !beside {
			err = errors.New("into steps without the kinds of store they restore into or a beside")
		}
		return nil, err
	}
	if len(steps) == 0 {
		return nil, errors.New("into declares no steps (actions.into)")
	}
	if _, ok := raw.(map[string]any); !ok {
		return nil, errors.New("into is no declaration of target types")
	}
	var spec struct {
		Into struct {
			TargetTypes []StoreType `json:"targetTypes"`
		} `json:"into"`
	}
	if err := api.Decode(proc.Object, &spec, "spec"); err != nil {
		return nil, err
	}
	targets := spec.Into.TargetTypes
	if len(targets) == 0 {
		return nil, errors.New("into names no target type")
	}
	for _, t := range targets {
		if t.APIVersion == "" || t.Kind == "" {
			return nil, fmt.Errorf("into's target type %q lacks its API version or kind", t)
		}
	}
	return targets, nil
}

// restoreModes are what a procedure allows a Restore of its points besides mode `drill`.
type restoreModes struct {
	Beside  bool
	Into    []StoreType
	Recover bool
}

// modesOf reads a procedure's restore modes.
func modesOf(proc *unstructured.Unstructured) (restoreModes, error) {
	beside, err := Beside(proc)
	if err != nil {
		return restoreModes{}, err
	}
	into, err := IntoTargets(proc)
	if err != nil {
		return restoreModes{}, err
	}
	recover, err := Recover(proc)
	return restoreModes{Beside: beside != nil, Into: into, Recover: recover != nil}, err
}

// IntoRefusedError refuses a Restore in mode into whose target is of a kind its procedure does not restore into.
type IntoRefusedError struct {
	Procedure Procedure
	Target    StoreType
}

func (e IntoRefusedError) Error() string {
	return fmt.Sprintf("%s %s does not restore into a store of %s: name a target of a kind its spec.into declares",
		e.Procedure.Kind, e.Procedure.Name, e.Target)
}

// TargetStore is the existing store a Restore in mode into writes into: the person's right to update it, which the
// reviewer checks with their own identity, and its UID, which the coordinator holds the write to.
type TargetStore struct {
	authorizationv1.ResourceAttributes
	UID types.UID
}

// TargetStore resolves a Restore's target store in its namespace; an absent store, one being deleted or of a kind the
// cluster does not serve is a MissingStoreError.
func (c Controller) TargetStore(ctx context.Context, namespace string, ref api.StoreRef) (TargetStore, error) {
	missing := MissingStoreError{Namespace: namespace, Kind: ref.Kind, Name: ref.Name}
	if ref.APIVersion == "" || ref.Kind == "" || len(validation.IsDNS1123Subdomain(ref.Name)) != 0 {
		return TargetStore{}, missing
	}
	gvr, namespaced, served, err := c.discoverKind(ref.APIVersion, ref.Kind)
	if err != nil {
		return TargetStore{}, err
	}
	if !served || !namespaced {
		return TargetStore{}, missing
	}
	store, err := c.Metadata.Resource(gvr).Namespace(namespace).Get(ctx, ref.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) || (err == nil && (store.DeletionTimestamp != nil || store.UID == "")) {
		return TargetStore{}, missing
	}
	if err != nil {
		return TargetStore{}, err
	}
	return TargetStore{UID: store.UID, ResourceAttributes: authorizationv1.ResourceAttributes{
		Namespace: namespace, Verb: "update", Group: gvr.Group, Version: gvr.Version, Resource: gvr.Resource, Name: ref.Name,
	}}, nil
}
