// Package v1alpha2 holds the platform's custom resources of group backup.yoink-backup.org, version v1alpha2: the Go
// types are the source of the CustomResourceDefinitions, which controller-gen generates from them and their kubebuilder
// markers into deploy/charts/yoink/files/crds (`go generate ./internal/api/v1alpha2`). Never edit those files by hand.
//
// +kubebuilder:validation:Optional
// +kubebuilder:object:generate=true
// +groupName=backup.yoink-backup.org
// +versionName=v1alpha2
package v1alpha2

import (
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

//go:generate go tool controller-gen object paths=. crd:crdVersions=v1 output:crd:dir=../../../deploy/charts/yoink/files/crds
//go:generate go run ../../../cmd/crd-docs --crds ../../../deploy/charts/yoink/files/crds --output ../../../docs/resources --index ../../../docs/resources.md

// GroupVersion is the group and version of every resource of this package.
var GroupVersion = schema.GroupVersion{Group: "backup.yoink-backup.org", Version: "v1alpha2"}

// knownTypes are the package's objects and their lists, which each file's init adds.
var knownTypes []runtime.Object

// AddToScheme adds the package's types to a scheme.
func AddToScheme(scheme *runtime.Scheme) error {
	scheme.AddKnownTypes(GroupVersion, knownTypes...)
	return nil
}
