package web

import (
	"context"
	"encoding/json"
	"strings"
	"sync"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/Yoink-Backup/yoink/internal/enrollment"
	"github.com/Yoink-Backup/yoink/internal/statusview"
)

const coverageToolName = "backup_coverage"

// coverageTool is the read-only tool that lists the stores without a backup, apart from backup_status, whose answer
// holds every registered data set.
func coverageTool() mcpObject {
	return mcpObject{
		"name": coverageToolName,
		"description": "List the stores of every cluster, or of one, that have no backup by the platform: every subject an enrollment policy selects without a Registered DataSet, " +
			"with its state and what the state means; those opted out on purpose apart from the gaps. A cluster that could not be read has another state than Available. " +
			"What the caller may not read is named in unread, and then the lists may be incomplete.",
		"inputSchema": mcpObject{"type": "object", "properties": mcpObject{"namespace": mcpObject{"type": "string", "description": "Limit discovery to this Kubernetes namespace."}}, "additionalProperties": false},
		"annotations": mcpObject{"readOnlyHint": true},
	}
}

// coverageAnswer is one cluster's part of the tool's answer: its report, or the state that keeps it from one, with Why.
type coverageAnswer struct {
	Cluster  string                     `json:"cluster"`
	State    string                     `json:"state"`
	Why      string                     `json:"why,omitempty"`
	Coverage *enrollment.CoverageReport `json:"coverage,omitempty"`
}

// callCoverage answers a call of coverageTool for the clusters in scope with the caller's token.
func callCoverage(ctx context.Context, scope []*clusterTools, token string, arguments map[string]json.RawMessage) (result, rpcError mcpObject) {
	namespace, valid := textArgument(arguments, "namespace")
	if !valid || len(arguments) > 0 || (namespace != "" && !statusview.ValidNamespace(namespace)) {
		return nil, invalidArguments(coverageToolName + " takes a cluster and a namespace, both optional")
	}
	clusters := make([]coverageAnswer, len(scope))
	var group sync.WaitGroup
	for i, c := range scope {
		group.Go(func() {
			clusters[i] = coverageAnswer{Cluster: c.cluster, State: readState(nil)}
			report, err := c.coverage(ctx, token, namespace)
			if err == nil {
				clusters[i].Coverage = &report
				return
			}
			clusters[i].State = readState(err)
			// the cluster's refusal names the right the caller lacks
			if apierrors.IsForbidden(err) {
				clusters[i].Why = err.Error()
			}
		})
	}
	group.Wait()
	var unread []string
	for _, c := range clusters {
		if c.Coverage == nil {
			unread = append(unread, strings.TrimSpace(c.Cluster+": "+c.State+". "+c.Why))
		}
	}
	if len(unread) == len(clusters) {
		return toolError("Which stores have no backup could not be read with the caller's Kubernetes identity. " + strings.Join(unread, " ")), nil
	}
	return jsonResult(mcpObject{"clusters": clusters})
}
