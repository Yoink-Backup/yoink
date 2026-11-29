// Package online holds the backup platform's commands against a cluster, with the person's own kubeconfig: backup and
// test ask for a procedure-bound data set's backup or restore test now, restore asks for a point's restore and stop
// stops a run, each as an object of the procedure API made with the person's sign-in, which the Kubernetes audit log
// records under their name.
package online

import (
	"time"

	"k8s.io/client-go/dynamic"
)

// Env is what the commands need.
type Env struct {
	Dyn dynamic.Interface // the procedure API's DataSets, Backups and Restores
	Now func() time.Time
}
