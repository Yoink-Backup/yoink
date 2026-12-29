package web

import (
	"context"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"strings"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/statusview"
)

const mcpVersion = "2025-11-25"

func supportedMCPVersion(version string) bool {
	return version == mcpVersion || version == "2025-06-18" || version == "2025-03-26"
}

type mcpRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type mcpObject = map[string]any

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

func statusMCP(read func(context.Context, string, string) (Status, error), coverage coverageReader, start jobStarter, points *mcpPoints, confirmed *guarded) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if len(r.Header.Values("Origin")) != 0 {
			writeError(w, http.StatusForbidden)
			return
		}
		token := bearer(r.Header)
		if token == "" {
			writeError(w, http.StatusUnauthorized)
			return
		}
		versions := r.Header.Values("MCP-Protocol-Version")
		if len(versions) > 1 || (len(versions) == 1 && !supportedMCPVersion(versions[0])) {
			writeError(w, http.StatusBadRequest)
			return
		}
		mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || mediaType != "application/json" {
			writeError(w, http.StatusUnsupportedMediaType)
			return
		}
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10))
		var req mcpRequest
		if err := decoder.Decode(&req); err != nil || decoder.Decode(new(any)) != io.EOF || req.JSONRPC != "2.0" || req.Method == "" {
			writeError(w, http.StatusBadRequest)
			return
		}
		if len(req.ID) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		if req.ID[0] != '"' && req.ID[0] != '-' && (req.ID[0] < '0' || req.ID[0] > '9') {
			writeError(w, http.StatusBadRequest)
			return
		}

		response := mcpObject{"jsonrpc": "2.0", "id": req.ID}
		switch req.Method {
		case "initialize":
			var params struct {
				ProtocolVersion string `json:"protocolVersion"`
			}
			if json.Unmarshal(req.Params, &params) != nil || params.ProtocolVersion == "" {
				response["error"] = mcpObject{"code": -32602, "message": "Expected a protocol version"}
				break
			}
			version := mcpVersion
			if supportedMCPVersion(params.ProtocolVersion) {
				version = params.ProtocolVersion
			}
			response["result"] = mcpObject{
				"protocolVersion": version,
				"capabilities":    mcpObject{"tools": mcpObject{}},
				"serverInfo":      mcpObject{"name": "yoink", "version": "1"},
			}
		case "ping":
			response["result"] = mcpObject{}
		case "tools/list":
			tools := []mcpObject{{
				"name":        "backup_status",
				"description": "Show backup and restore status of this cluster's registered data sets; backup_coverage lists the stores without one.",
				"inputSchema": mcpObject{"type": "object", "properties": mcpObject{"namespace": mcpObject{"type": "string", "description": "Limit discovery to this Kubernetes namespace."}}, "additionalProperties": false},
				"annotations": mcpObject{"readOnlyHint": true},
			}}
			if coverage != nil {
				tools = append(tools, coverageTool())
			}
			if start != nil {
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
			}
			if confirmed != nil {
				tools = append(tools, confirmed.list()...)
			}
			if points != nil {
				tools = append(tools, mcpPointTools()...)
			}
			response["result"] = mcpObject{"tools": tools}
		case "tools/call":
			var params struct {
				Name      string                     `json:"name"`
				Arguments map[string]json.RawMessage `json:"arguments"`
			}
			if json.Unmarshal(req.Params, &params) != nil {
				response["error"] = mcpObject{"code": -32602, "message": "Invalid tool parameters"}
				break
			}
			if confirmed != nil {
				if result, rpcError, known := confirmed.call(r.Context(), token, params.Name, params.Arguments); known {
					if rpcError != nil {
						response["error"] = rpcError
					} else {
						response["result"] = result
					}
					break
				}
			}
			var job jobRequest
			for _, tool := range mcpJobTools {
				if tool.name == params.Name {
					job.Kind = tool.kind
					break
				}
			}
			if start != nil && job.Kind != "" {
				expected := 2
				if raw, given := params.Arguments["reason"]; given {
					expected++
					if json.Unmarshal(raw, &job.Reason) != nil {
						response["error"] = mcpObject{"code": -32602, "message": "Expected the reason as text"}
						break
					}
				}
				if needsReason(job.Kind) && strings.TrimSpace(job.Reason) == "" {
					response["error"] = mcpObject{"code": -32602, "message": "A restore beside the live data needs the person's reason"}
					break
				}
				if job.Kind == stopRun {
					if len(params.Arguments) != expected || json.Unmarshal(params.Arguments["namespace"], &job.Namespace) != nil ||
						json.Unmarshal(params.Arguments["run"], &job.Run) != nil {
						response["error"] = mcpObject{"code": -32602, "message": "Expected namespace and run"}
						break
					}
					name, code := start(r.Context(), token, job)
					if code != http.StatusAccepted {
						response["result"] = mcpObject{"isError": true, "content": []mcpObject{{"type": "text", "text": http.StatusText(code)}}}
						break
					}
					response["result"] = mcpObject{
						"structuredContent": mcpObject{"namespace": job.Namespace, "name": name},
						"content":           []mcpObject{{"type": "text", "text": "Asked the platform to stop " + job.Namespace + "/" + name}},
					}
					break
				}
				if pointMode(job.Kind) != "" {
					expected++
					if raw, given := params.Arguments["point"]; given {
						expected++
						if json.Unmarshal(raw, &job.Point) != nil {
							response["error"] = mcpObject{"code": -32602, "message": "Expected point and requestName"}
							break
						}
					}
					if json.Unmarshal(params.Arguments["requestName"], &job.RequestName) != nil || (job.Point == "" && job.Kind != requestPointDrill) {
						response["error"] = mcpObject{"code": -32602, "message": "Expected point and requestName"}
						break
					}
				}
				if len(params.Arguments) != expected || json.Unmarshal(params.Arguments["namespace"], &job.Namespace) != nil ||
					json.Unmarshal(params.Arguments["dataSet"], &job.DataSet) != nil {
					response["error"] = mcpObject{"code": -32602, "message": "Expected namespace and dataSet"}
					break
				}
				name, code := start(r.Context(), token, job)
				if code != http.StatusCreated {
					response["result"] = mcpObject{"isError": true, "content": []mcpObject{{"type": "text", "text": http.StatusText(code)}}}
					break
				}
				message := "Started Job "
				details := mcpObject{"namespace": job.Namespace, "name": name}
				if pointMode(job.Kind) != "" {
					message = "Requested restore at " + job.Point + " in "
					if job.Point == "" {
						message = "Requested a restore test of the newest sealed point (backup_status names it) in "
					}
					if job.Point != "" {
						details["requestedPoint"] = job.Point
					}
				}
				response["result"] = mcpObject{
					"structuredContent": details,
					"content":           []mcpObject{{"type": "text", "text": message + job.Namespace + "/" + name}},
				}
				break
			}
			if points != nil && (params.Name == "list_point_files" || params.Name == "read_point_file") {
				result, rpcError := points.call(r.Context(), token, params.Name, params.Arguments)
				if rpcError != nil {
					response["error"] = rpcError
				} else {
					response["result"] = result
				}
				break
			}
			if coverage != nil && params.Name == coverageToolName {
				result, rpcError := callCoverage(r.Context(), coverage, token, params.Arguments)
				if rpcError != nil {
					response["error"] = rpcError
				} else {
					response["result"] = result
				}
				break
			}
			var namespace string
			if params.Name != "backup_status" || len(params.Arguments) > 1 ||
				(len(params.Arguments) == 1 && (json.Unmarshal(params.Arguments["namespace"], &namespace) != nil || !statusview.ValidNamespace(namespace))) {
				response["error"] = mcpObject{"code": -32602, "message": "Unknown tool or invalid arguments"}
				break
			}
			status, err := read(r.Context(), token, namespace)
			if err != nil {
				response["result"] = mcpObject{"isError": true, "content": []mcpObject{{
					"type": "text", "text": "Backup status could not be read with the caller's Kubernetes identity.",
				}}}
				break
			}
			data, err := json.Marshal(status)
			if err != nil {
				writeError(w, http.StatusInternalServerError)
				return
			}
			response["result"] = mcpObject{"structuredContent": status, "content": []mcpObject{{"type": "text", "text": string(data)}}}
		default:
			response["error"] = mcpObject{"code": -32601, "message": "Method not found"}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(response)
	}
}
