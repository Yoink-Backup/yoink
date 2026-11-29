// Package archive is the backup platform's archive API: an aggregated Kubernetes API, group
// archive.yoink-backup.org, that serves what the platform keeps outside the cluster's state, read through the
// API server with the person's own identity and the cluster's access rules. It serves StepLog: what a run's step or
// target service wrote to its error output, which the coordinator copies before the Pod goes and which stays as long as
// the run's history; and RecoveryPoint, read-only: a backup run's point as the cluster's repositories hold it (Points).
//
// A StepLog lies in the cluster's log bucket as two objects, logs/<namespace>/<run uid>/<step>/<pod>.json (the object
// without its log, in clear: names and counts) and .../<pod>.age (the log, encrypted with age to the log store's
// recipient, so neither the provider nor a holder of the bucket's key alone can read it).
//
// The API server's server-side apply needs an OpenAPI schema of each kind; openapi-gen writes it to package openapi
// from the kinds tagged +k8s:openapi-gen=true.
package archive

//go:generate go tool openapi-gen --output-dir openapi --output-pkg github.com/Yoink-Backup/yoink/internal/archive/openapi --output-file openapi.go --go-header-file /dev/null --report-filename /dev/null github.com/Yoink-Backup/yoink/internal/archive k8s.io/apimachinery/pkg/apis/meta/v1 k8s.io/apimachinery/pkg/runtime k8s.io/apimachinery/pkg/version
