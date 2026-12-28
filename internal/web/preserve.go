package web

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/online"
)

// doPreserve names a preservation as a form (?do=) and as a confirmation's action.
const doPreserve = "preserve"

// maxPreserveReason is the length of a preservation's reason the CRD takes.
const maxPreserveReason = 256

// preserveTarget is the point a preservation keeps; Class is the preservation class, "" for the only one.
type preserveTarget struct {
	Namespace, DataSet, Point, Class string
}

// preservePlan is a preservation as the person reads it, and what confirms it.
type preservePlan struct {
	online.PreservePlan
	Confirmation string
	Expires      time.Time
}

// readPreserve reads what a preservation would make, and the state it is made from.
func (g *guarded) readPreserve(ctx context.Context, c caller, t preserveTarget) (online.PreservePlan, string, error) {
	var none online.PreservePlan
	if err := validTarget(t.Namespace, t.DataSet, t.Point); err != nil {
		return none, "", err
	}
	if err := require(ctx, c.core, authorizationv1.ResourceAttributes{Namespace: t.Namespace, Verb: "create", Group: api.Group, Resource: "preservations"}); err != nil {
		return none, "", err
	}
	uid, generation, err := datasetIdentity(ctx, c.dyn, t.Namespace, t.DataSet)
	if err != nil {
		return none, "", err
	}
	// never another: the console makes no second copy of a point
	plan, err := online.PlanPreserve(ctx, c.dyn, online.PreserveRequest{Namespace: t.Namespace, DataSet: t.DataSet, Point: t.Point, Class: t.Class}, g.confirm.now())
	if err != nil {
		return none, "", err
	}
	state, err := digest(struct {
		UID        string
		Generation int64
		Run, Class string
		Bytes      int64
		Days       int
	}{uid, generation, plan.Run, plan.Request.Class, plan.Bytes, plan.Days})
	return plan, state, err
}

// planPreserve only reads: the plan of a preservation and its confirmation.
func (g *guarded) planPreserve(ctx context.Context, token string, t preserveTarget) (preservePlan, error) {
	ctx, cancel := context.WithTimeout(ctx, guardedTimeout)
	defer cancel()
	c, err := g.caller(ctx, token)
	if err != nil {
		return preservePlan{}, err
	}
	plan, state, err := g.readPreserve(ctx, c, t)
	if err != nil {
		return preservePlan{}, err
	}
	token, expires, err := g.confirm.issue(confirmation{binding: g.binding(c, doPreserve, t.Namespace, t.DataSet, t.Point), Class: plan.Request.Class, State: state})
	return preservePlan{PreservePlan: plan, Confirmation: token, Expires: expires}, err
}

// preserve creates the Preservation a plan showed, once, and returns its name.
func (g *guarded) preserve(ctx context.Context, token string, t preserveTarget, confirmed, reason string) (string, error) {
	if err := validReason(reason, maxPreserveReason); err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, guardedTimeout)
	defer cancel()
	c, err := g.caller(ctx, token)
	if err != nil {
		return "", err
	}
	bound, err := g.confirm.verify(confirmed, g.binding(c, doPreserve, t.Namespace, t.DataSet, t.Point))
	if err != nil {
		return "", err
	}
	t.Class = bound.Class
	plan, state, err := g.readPreserve(ctx, c, t)
	if err != nil {
		return "", err
	}
	if state != bound.State {
		return "", refuse(http.StatusConflict, "The data set, the point or its preservation class changed since the plan. Plan again.")
	}
	if err := g.confirm.redeem(bound); err != nil {
		return "", err
	}
	plan.Request.Reason = reason
	// named after the confirmation, so that a second use of it anywhere finds the name taken
	nonce := sha256.Sum256([]byte(bound.Nonce))
	plan.Name = online.PreservationName(t.DataSet, hex.EncodeToString(nonce[:8]))
	name, _, err := plan.Create(ctx, c.dyn)
	if apierrors.IsAlreadyExists(err) {
		return "", errUsed
	}
	return name, err
}
