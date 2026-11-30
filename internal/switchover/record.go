package switchover

import (
	"context"
	"encoding/json"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"

	"github.com/Yoink-Backup/yoink/internal/api"
	v1alpha2 "github.com/Yoink-Backup/yoink/internal/api/v1alpha2"
)

var switchovers = schema.GroupVersionResource{Group: api.Group, Version: "v1alpha2", Resource: "switchovers"}

// Record is the run's Switchover object: its journal without outputs marked secret, which the journal never holds.
func (e *Engine) Record() *v1alpha2.Switchover {
	j := e.Journal
	r := &v1alpha2.Switchover{
		TypeMeta:   metav1.TypeMeta{APIVersion: api.Group + "/v1alpha2", Kind: "Switchover"},
		ObjectMeta: metav1.ObjectMeta{Name: j.ID},
		Spec: v1alpha2.SwitchoverSpec{
			RunID: j.ID, Mode: j.Mode, Plan: j.Plan.Name, PlanDigest: j.Plan.Digest, Source: j.Source.Cluster,
			Target: j.Target.Cluster, RunBy: e.o.Person, Outcome: j.Outcome, Points: j.Source.Points,
		},
	}
	if j.Retired {
		r.Spec.Outcome = "Retired"
	}
	started := metav1.NewTime(j.Started)
	r.Spec.Started = &started
	if j.Ended != nil {
		ended := metav1.NewTime(*j.Ended)
		r.Spec.Ended = &ended
	}
	for _, p := range j.Phases {
		pr := v1alpha2.SwitchoverPhaseRecord{Name: p.Name, State: p.State}
		for _, s := range p.Steps {
			sr := v1alpha2.SwitchoverStepRecord{Name: s.Name, Type: s.Type, Action: s.Action, State: s.State, Error: truncate(s.Error, 4096), Attempts: len(s.Attempts)}
			for k, v := range s.Outputs {
				if sr.Outputs == nil {
					sr.Outputs = map[string]v1alpha2.StringUpTo8192{}
				}
				sr.Outputs[k] = v1alpha2.StringUpTo8192(truncate(v, 8192))
			}
			for _, c := range s.Confirmation {
				sr.Confirmations = append(sr.Confirmations, v1alpha2.SwitchoverConfirmation{Point: c.Point, By: c.By, At: metav1.NewTime(c.At)})
			}
			pr.Steps = append(pr.Steps, sr)
		}
		r.Spec.Phases = append(r.Spec.Phases, pr)
	}
	return r
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// record writes the run's Switchover into the target cluster, with the target's API binding, so that its console
// lists the run. A target without the binding or the kind is left without one; the journal stays the record.
func (e *Engine) record(ctx context.Context) {
	name := e.o.Bundle.Plan.Spec.Target.APIBinding
	if name == "" || e.o.Records == nil {
		return
	}
	keys, err := e.Keys(name)
	if err != nil {
		fmt.Fprintf(e.o.Err, "the target gets no Switchover record: %v\n", err)
		return
	}
	if err := e.o.Records.Write(ctx, keys, e.Record()); err != nil {
		fmt.Fprintf(e.o.Err, "the target gets no Switchover record: %v\n", err)
	}
}

// KubernetesRecords writes the record as a Switchover object through the cluster's API server.
type KubernetesRecords struct{}

// Write creates the record or replaces the run's earlier one.
func (KubernetesRecords) Write(ctx context.Context, keys map[string]string, r *v1alpha2.Switchover) error {
	cfg, err := RESTConfig(keys)
	if err != nil {
		return err
	}
	client, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	obj := &unstructured.Unstructured{}
	if err := obj.UnmarshalJSON(raw); err != nil {
		return err
	}
	res := client.Resource(switchovers)
	live, err := res.Get(ctx, r.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = res.Create(ctx, obj, metav1.CreateOptions{})
		return err
	}
	if err != nil {
		return err
	}
	obj.SetResourceVersion(live.GetResourceVersion())
	_, err = res.Update(ctx, obj, metav1.UpdateOptions{})
	return err
}
