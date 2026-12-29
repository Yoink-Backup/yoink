package web

import (
	"context"
	"encoding/json"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/Yoink-Backup/yoink/internal/statusview"
)

const coverageToolName = "backup_coverage"

// coverageTool is the read-only tool that lists the stores without a backup, apart from backup_status, whose answer
// holds every registered data set.
func coverageTool() mcpObject {
	return mcpObject{
		"name": coverageToolName,
		"description": "List the stores of this cluster that have no backup by the platform: every subject an enrollment policy selects without a Registered DataSet, " +
			"with its state and what the state means; those opted out on purpose apart from the gaps. What the caller may not read is named in unread, and then the lists may be incomplete.",
		"inputSchema": mcpObject{"type": "object", "properties": mcpObject{"namespace": mcpObject{"type": "string", "description": "Limit discovery to this Kubernetes namespace."}}, "additionalProperties": false},
		"annotations": mcpObject{"readOnlyHint": true},
	}
}

// callCoverage answers a call of coverageTool with the caller's token.
func callCoverage(ctx context.Context, read coverageReader, token string, arguments map[string]json.RawMessage) (mcpObject, mcpObject) {
	var namespace string
	if len(arguments) > 1 || (len(arguments) == 1 && (json.Unmarshal(arguments["namespace"], &namespace) != nil || !statusview.ValidNamespace(namespace))) {
		return nil, mcpObject{"code": -32602, "message": "Unknown tool or invalid arguments"}
	}
	report, err := read(ctx, token, namespace)
	if err != nil {
		text := "Which stores have no backup could not be read with the caller's Kubernetes identity."
		// the cluster's refusal names the right the caller lacks
		if apierrors.IsForbidden(err) {
			text += " " + err.Error()
		}
		return mcpObject{"isError": true, "content": []mcpObject{{"type": "text", "text": text}}}, nil
	}
	data, err := json.Marshal(report)
	if err != nil {
		return nil, mcpObject{"code": -32603, "message": "The report could not be encoded"}
	}
	return mcpObject{"structuredContent": report, "content": []mcpObject{{"type": "text", "text": string(data)}}}, nil
}
