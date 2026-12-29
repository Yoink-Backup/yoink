// The MCP tools that start and stop runs.
package web

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/Yoink-Backup/yoink/internal/api"
)

var mcpJobTools = []struct {
	name, kind, description string
}{
	{"request_point_drill", requestPointDrill, "Request an isolated restore test for an exact recovery point, or the newest sealed one when no point is given. Reuse the request name on a retry."},
	{"request_point_beside", requestPointBeside, "Request a separate restore for an exact recovery point. Reuse the request name on a retry."},
	{"start_backup", api.KindBackup, "Start a backup of the data set now using the caller's Kubernetes identity."},
	{"start_restore_test", api.KindTest, "Start the managed restore test using the caller's Kubernetes identity."},
	{"stop_run", stopRun, "Stop a running backup or restore test of the namespace using the caller's Kubernetes identity; the platform ends its running step and removes what it made."},
}

// needsReason reports whether a tool's action needs the person's reason: a restore beside the live data.
func needsReason(kind string) bool {
	return kind == requestPointBeside
}

// jobTools describes the tools, none on a console that only reads.
func (c *clusterTools) jobTools() []mcpObject {
	if c.start == nil {
		return nil
	}
	var tools []mcpObject
	for _, tool := range mcpJobTools {
		required := []string{"namespace", "dataSet"}
		properties := mcpObject{"namespace": mcpObject{"type": "string"}, "dataSet": mcpObject{"type": "string"},
			"reason": mcpObject{"type": "string", "maxLength": 1024, "description": "Why the person asks, in their words."}}
		if tool.kind == stopRun {
			required = []string{"namespace", "run"}
			delete(properties, "dataSet")
			properties["run"] = mcpObject{"type": "string", "description": "The running Backup or Restore."}
		}
		if needsReason(tool.kind) {
			required = append(required, "reason")
		}
		if pointMode(tool.kind) != "" {
			required = append(required, "requestName")
			if tool.kind != requestPointDrill {
				required = append(required, "point")
			}
			properties["point"] = mcpObject{"type": "string", "description": "Immutable recovery point ID."}
			properties["requestName"] = mcpObject{"type": "string", "description": "Kubernetes name for this restore attempt."}
		}
		tools = append(tools, mcpObject{
			"name": tool.name, "description": tool.description,
			"inputSchema": mcpObject{"type": "object", "required": required, "additionalProperties": false, "properties": properties},
		})
	}
	return tools
}

// callJob starts or stops a run with the caller's token.
func (c *clusterTools) callJob(ctx context.Context, token, kind string, arguments map[string]json.RawMessage) (result, rpcError mcpObject) {
	job := jobRequest{Kind: kind}
	expected := 2
	if raw, given := arguments["reason"]; given {
		expected++
		if json.Unmarshal(raw, &job.Reason) != nil {
			return nil, invalidArguments("Expected the reason as text")
		}
	}
	if needsReason(kind) && strings.TrimSpace(job.Reason) == "" {
		return nil, invalidArguments("A restore beside the live data needs the person's reason")
	}
	if kind == stopRun {
		if len(arguments) != expected || json.Unmarshal(arguments["namespace"], &job.Namespace) != nil ||
			json.Unmarshal(arguments["run"], &job.Run) != nil {
			return nil, invalidArguments("Expected namespace and run")
		}
		name, code := c.start(ctx, token, job)
		if code != http.StatusAccepted {
			return toolError(http.StatusText(code)), nil
		}
		return mcpObject{
			"structuredContent": mcpObject{"namespace": job.Namespace, "name": name},
			"content":           []mcpObject{{"type": "text", "text": "Asked the platform to stop " + job.Namespace + "/" + name + " in cluster " + c.cluster}},
		}, nil
	}
	if pointMode(kind) != "" {
		expected++
		if raw, given := arguments["point"]; given {
			expected++
			if json.Unmarshal(raw, &job.Point) != nil {
				return nil, invalidArguments("Expected point and requestName")
			}
		}
		if json.Unmarshal(arguments["requestName"], &job.RequestName) != nil || (job.Point == "" && kind != requestPointDrill) {
			return nil, invalidArguments("Expected point and requestName")
		}
	}
	if len(arguments) != expected || json.Unmarshal(arguments["namespace"], &job.Namespace) != nil ||
		json.Unmarshal(arguments["dataSet"], &job.DataSet) != nil {
		return nil, invalidArguments("Expected namespace and dataSet")
	}
	name, code := c.start(ctx, token, job)
	if code != http.StatusCreated {
		return toolError(http.StatusText(code)), nil
	}
	message := "Started Job "
	details := mcpObject{"namespace": job.Namespace, "name": name}
	switch {
	case job.Point != "":
		message = "Requested restore at " + job.Point + " in "
		details["requestedPoint"] = job.Point
	case pointMode(kind) != "":
		message = "Requested a restore test of the newest sealed point (backup_status names it) in "
	}
	return mcpObject{
		"structuredContent": details,
		"content":           []mcpObject{{"type": "text", "text": message + job.Namespace + "/" + name + " in cluster " + c.cluster}},
	}, nil
}
