// The MCP tool that reads the state of the backups.
package web

import (
	"context"
	"encoding/json"
	"strings"
	"sync"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/statusview"
)

const statusToolName = "backup_status"

// detailedRestores is how many of a data set's newest restores its full record shows with their steps. Older ones keep
// them only when they did not pass, so that a long history still fits into an answer a model can read.
const detailedRestores = 10

// statusTool is the read-only tool that reports the registered data sets.
func statusTool() mcpObject {
	text := func(words string) mcpObject { return mcpObject{"type": "string", "description": words} }
	return mcpObject{
		"name": statusToolName,
		"description": "Show the state of the registered data sets of every cluster, or of one, problems first: each one's health and why, its newest point and restore test and its next backup, " +
			"with the runs in progress and the failed restores that need attention. A cluster that could not be read has another state than Available. " +
			"With dataSet, namespace and cluster: everything recorded of that data set, with its restores and their steps. backup_coverage lists the stores without a data set.",
		"inputSchema": mcpObject{"type": "object", "additionalProperties": false, "properties": mcpObject{
			"namespace": text("Limit discovery to this Kubernetes namespace."),
			"dataSet":   text("Return the full record of this data set; needs its namespace and cluster."),
		}},
		"annotations": mcpObject{"readOnlyHint": true},
	}
}

// statusAnswer is one cluster's part of the tool's answer: its records, or the state that keeps it from them.
type statusAnswer struct {
	Cluster  string           `json:"cluster"`
	State    string           `json:"state"`
	DataSets []dataSetSummary `json:"dataSets,omitempty"`
	Running  []runSummary     `json:"running,omitempty"`
	// FailedRestores are the failed restores that no data set's health already names.
	FailedRestores []runSummary `json:"failedRestores,omitempty"`
}

// dataSetSummary is a data set as the console's list shows it.
type dataSetSummary struct {
	Namespace   string        `json:"namespace"`
	Name        string        `json:"name"`
	Kind        string        `json:"kind"`
	Tier        string        `json:"tier,omitempty"`
	Health      string        `json:"health"`
	Why         string        `json:"why"`
	NewestPoint *pointSummary `json:"newestPoint,omitempty"`
	RestoreTest *runSummary   `json:"restoreTest,omitempty"`
	NextBackup  *metav1.Time  `json:"nextBackup,omitempty"`
}

// pointSummary is a data set's newest point. A point someone else made has only its time.
type pointSummary struct {
	ID       string       `json:"id,omitempty"`
	Run      string       `json:"run,omitempty"`
	Bytes    int64        `json:"bytes,omitempty"`
	Finished *metav1.Time `json:"finished,omitempty"`
}

// runSummary is a backup or a restore without its steps.
type runSummary struct {
	Kind      string       `json:"kind"`
	Namespace string       `json:"namespace"`
	DataSet   string       `json:"dataSet,omitempty"`
	Name      string       `json:"name,omitempty"`
	Phase     string       `json:"phase"`
	Step      string       `json:"step,omitempty"`
	Started   *metav1.Time `json:"started,omitempty"`
	Finished  *metav1.Time `json:"finished,omitempty"`
	Why       string       `json:"why,omitempty"`
}

// summarize is a cluster's status without its history, in the words of the console's pages.
func summarize(cluster string, s Status) statusAnswer {
	view := newDashboard(s, place{Cluster: cluster})
	answer := statusAnswer{Cluster: cluster, State: readState(nil)}
	for _, r := range view.Records() {
		state := r.State()
		set := dataSetSummary{Namespace: r.Namespace, Name: r.Name, Kind: r.KindWords(), Tier: r.Tier, Health: state.Label, Why: state.Sentence, NextBackup: r.NextBackupAt()}
		if b := r.Procedure.Sealed; b != nil && b.Point != nil {
			set.NewestPoint = &pointSummary{ID: b.Point.ID, Run: b.Point.Run, Bytes: b.Point.Bytes, Finished: b.Finished}
		} else if x := r.ExternalPoints; x != nil && x.Newest != nil {
			set.NewestPoint = &pointSummary{Finished: x.Newest}
		}
		if d := r.Procedure.Drill; d != nil {
			test := restoreSummary(*d, cluster)
			set.RestoreTest = &test
		}
		answer.DataSets = append(answer.DataSets, set)
	}
	for _, b := range s.Backups {
		if b.Outcome == statusview.OutcomeRunning {
			started := b.When()
			run := runSummary{Kind: b.Resource, Namespace: b.Namespace, DataSet: b.DataSet, Name: b.Name, Phase: b.Phase, Started: &started}
			if step := b.Running(); step != nil {
				run.Step = stepName(*step)
			}
			answer.Running = append(answer.Running, run)
		}
	}
	for _, r := range s.Restores {
		if inProgress(restorePhase(r)) {
			answer.Running = append(answer.Running, restoreSummary(r, cluster))
		}
	}
	for _, r := range view.Attention().Restores {
		answer.FailedRestores = append(answer.FailedRestores, restoreSummary(r.Restore, cluster))
	}
	return answer
}

// restoreSummary is a restore without its steps, with why it failed.
func restoreSummary(r statusview.Restore, cluster string) runSummary {
	run := r.Run(cluster)
	started := run.When()
	summary := runSummary{Kind: run.Resource, Namespace: r.Namespace, DataSet: r.DataSet, Name: r.Name, Phase: restorePhase(r), Started: &started, Finished: run.Finished}
	if step := run.Running(); step != nil {
		summary.Step = stepName(*step)
	}
	if statusTone(summary.Phase) == "fail" {
		summary.Why = causeOf(run.Explanation, run.Message, run.Reason).Sentence()
	}
	return summary
}

// callStatus answers a call of statusTool for the clusters in scope with the caller's token.
func callStatus(ctx context.Context, scope []*clusterTools, token string, arguments map[string]json.RawMessage) (result, rpcError mcpObject) {
	namespace, namespaceValid := textArgument(arguments, "namespace")
	dataSet, dataSetValid := textArgument(arguments, "dataSet")
	if !namespaceValid || !dataSetValid || len(arguments) > 0 || (namespace != "" && !statusview.ValidNamespace(namespace)) ||
		(dataSet != "" && len(validation.IsDNS1123Subdomain(dataSet)) != 0) {
		return nil, invalidArguments(statusToolName + " takes a cluster, a namespace and a dataSet, all optional")
	}
	if dataSet != "" {
		if namespace == "" || len(scope) > 1 {
			return nil, invalidArguments("A dataSet needs its namespace and cluster")
		}
		return scope[0].dataSetRecord(ctx, token, namespace, dataSet)
	}
	clusters := make([]statusAnswer, len(scope))
	var group sync.WaitGroup
	for i, c := range scope {
		group.Go(func() {
			ctx := ctx
			if len(scope) > 1 {
				bounded, cancel := context.WithTimeout(ctx, fleetReadTimeout)
				defer cancel()
				ctx = bounded
			}
			s, err := c.read(ctx, token, namespace)
			if err != nil {
				clusters[i] = statusAnswer{Cluster: c.cluster, State: readState(err)}
				return
			}
			clusters[i] = summarize(c.cluster, s)
		})
	}
	group.Wait()
	var unread []string
	for _, c := range clusters {
		if c.State != readState(nil) {
			unread = append(unread, c.Cluster+": "+c.State+".")
		}
	}
	if len(unread) == len(clusters) {
		return statusUnreadable(unread...), nil
	}
	return jsonResult(mcpObject{"clusters": clusters})
}

func statusUnreadable(states ...string) mcpObject {
	return toolError("Backup status could not be read with the caller's Kubernetes identity. " + strings.Join(states, " "))
}

// dataSetRecord answers with everything the cluster has recorded of one data set.
func (c *clusterTools) dataSetRecord(ctx context.Context, token, namespace, name string) (result, rpcError mcpObject) {
	s, err := c.read(ctx, token, namespace)
	if err != nil {
		return statusUnreadable(c.cluster + ": " + readState(err) + "."), nil
	}
	record := s
	record.DataSets, record.Restores = nil, nil
	for _, set := range s.DataSets {
		if set.Name == name {
			record.DataSets = append(record.DataSets, set)
		}
	}
	if len(record.DataSets) == 0 {
		return toolError("Cluster " + c.cluster + " has no registered data set " + namespace + "/" + name + "."), nil
	}
	for _, r := range s.Restores {
		if r.DataSet != name {
			continue
		}
		if len(record.Restores) >= detailedRestores && r.Phase == api.Succeeded {
			r.Steps = nil
		}
		record.Restores = append(record.Restores, r)
	}
	return jsonResult(record)
}
