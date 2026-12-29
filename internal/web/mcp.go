package web

import (
	"context"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"slices"
	"strings"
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

// clusterTools are one cluster's parts of the MCP server, which act in that cluster alone with the caller's token. start
// and confirmed are nil on a console that only reads.
type clusterTools struct {
	cluster   string
	read      func(ctx context.Context, token, namespace string) (Status, error)
	coverage  coverageReader
	start     jobStarter
	points    *mcpPoints
	confirmed *guarded
}

// mcpServer answers the MCP tools for its clusters, which all offer the same ones.
type mcpServer struct{ clusters []*clusterTools }

// ServeHTTP answers one JSON-RPC message.
func (s mcpServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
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
		response["result"] = mcpObject{"tools": s.list()}
	case "tools/call":
		var params struct {
			Name      string                     `json:"name"`
			Arguments map[string]json.RawMessage `json:"arguments"`
		}
		if json.Unmarshal(req.Params, &params) != nil {
			response["error"] = invalidArguments("Invalid tool parameters")
			break
		}
		result, rpcError := s.call(r.Context(), token, params.Name, params.Arguments)
		if rpcError != nil {
			response["error"] = rpcError
		} else {
			response["result"] = result
		}
	default:
		response["error"] = mcpObject{"code": -32601, "message": "Method not found"}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(response)
}

// invalidArguments is the JSON-RPC error of a call whose arguments a tool does not take.
func invalidArguments(message string) mcpObject {
	return mcpObject{"code": -32602, "message": message}
}

// toolError is a tool's own error, which the caller's client shows to its model.
func toolError(message string) mcpObject {
	return mcpObject{"isError": true, "content": []mcpObject{{"type": "text", "text": message}}}
}

// jsonResult is a tool's structured answer, with the same JSON as text for a client that reads only text.
func jsonResult(answer any) (result, rpcError mcpObject) {
	data, err := json.Marshal(answer)
	if err != nil {
		return nil, mcpObject{"code": -32603, "message": "The answer could not be encoded"}
	}
	return mcpObject{"structuredContent": answer, "content": []mcpObject{{"type": "text", "text": string(data)}}}, nil
}

// textArgument takes a text argument out of a call's arguments: "" when it is not given, and false when it is no text.
func textArgument(arguments map[string]json.RawMessage, name string) (string, bool) {
	raw, given := arguments[name]
	if !given {
		return "", true
	}
	delete(arguments, name)
	var text *string
	if json.Unmarshal(raw, &text) != nil || text == nil || *text == "" {
		return "", false
	}
	return *text, true
}

// names are the server's clusters.
func (s mcpServer) names() []string {
	names := make([]string, len(s.clusters))
	for i, c := range s.clusters {
		names[i] = c.cluster
	}
	return names
}

// list describes the tools. Each takes the cluster: the tools that read every cluster may leave it out, and so may any
// tool of a server with one cluster.
func (s mcpServer) list() []mcpObject {
	first := s.clusters[0]
	overall := []mcpObject{statusTool(), coverageTool()}
	single := slices.Concat(first.jobTools(), first.confirmed.list(), mcpPointTools())
	for i, tool := range slices.Concat(overall, single) {
		schema := tool["inputSchema"].(mcpObject)
		words := "The cluster to act in."
		if i < len(overall) {
			words = "Limit the answer to this cluster; every cluster without it."
		} else if len(s.clusters) > 1 {
			schema["required"] = slices.Concat([]string{"cluster"}, schema["required"].([]string))
		}
		schema["properties"].(mcpObject)["cluster"] = mcpObject{"type": "string", "enum": s.names(), "description": words}
	}
	return slices.Concat(overall, single)
}

// call runs a tool: its result, or the JSON-RPC error of a call it does not take. A tool that changes something, or
// that reads one data set, runs in the one cluster the call names.
func (s mcpServer) call(ctx context.Context, token, name string, arguments map[string]json.RawMessage) (result, rpcError mcpObject) {
	if !slices.ContainsFunc(s.list(), func(tool mcpObject) bool { return tool["name"] == name }) {
		return nil, invalidArguments("Unknown tool " + name)
	}
	cluster, valid := textArgument(arguments, "cluster")
	scope := s.clusters
	if cluster != "" {
		scope = slices.DeleteFunc(slices.Clone(scope), func(c *clusterTools) bool { return c.cluster != cluster })
	}
	known := strings.Join(s.names(), ", ")
	if !valid || len(scope) == 0 {
		return nil, invalidArguments("Expected one of the clusters " + known)
	}
	switch name {
	case statusToolName:
		return callStatus(ctx, scope, token, arguments)
	case coverageToolName:
		return callCoverage(ctx, scope, token, arguments)
	}
	if len(scope) > 1 {
		return nil, invalidArguments(name + " needs cluster, one of " + known)
	}
	result, rpcError = scope[0].call(ctx, token, name, arguments)
	if details, ok := result["structuredContent"].(mcpObject); ok {
		details["cluster"] = scope[0].cluster
	}
	return result, rpcError
}

// call runs a tool of this cluster alone.
func (c *clusterTools) call(ctx context.Context, token, name string, arguments map[string]json.RawMessage) (result, rpcError mcpObject) {
	if c.confirmed != nil {
		if result, rpcError, known := c.confirmed.call(ctx, token, name, arguments); known {
			return result, rpcError
		}
	}
	for _, tool := range mcpJobTools {
		if tool.name == name {
			return c.callJob(ctx, token, tool.kind, arguments)
		}
	}
	return c.points.call(ctx, token, name, arguments)
}
