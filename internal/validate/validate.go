// Package validate lets a command check its command line and stop there: run on a context of Only, an in-cluster
// command parses its flags, runs every check of its arguments it runs before it starts, and then returns
// ErrValidated from Stop instead of reaching the cluster, its keys or its files. `yoink check-deployment` runs every
// rendered container's command line so, with the binary of the image the deployment pins, so a flag the deployment
// omits but the build requires fails the check, not the rollout.
package validate

import (
	"context"
	"errors"
)

// ErrValidated is what a command returns from Stop when it was run only to validate its command line, and every check
// of it passed.
var ErrValidated = errors.New("the command line is valid")

type key struct{}

// Only marks ctx as a run that validates the command line only.
func Only(ctx context.Context) context.Context { return context.WithValue(ctx, key{}, true) }

// Stop is where a command's checks of its arguments end and its work begins: for a run of Only it returns
// ErrValidated, which the command returns as it is; otherwise nil.
func Stop(ctx context.Context) error {
	if ctx.Value(key{}) != nil {
		return ErrValidated
	}
	return nil
}
