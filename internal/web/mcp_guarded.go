// The MCP tools of the actions of two calls.
package web

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
)

// guardedTool is one tool of an action: its arguments, all text, and what it does.
type guardedTool struct {
	name, description     string
	required, optional    []string
	readOnly, destructive bool
	call                  func(g *guarded, ctx context.Context, token string, args map[string]string) (string, mcpObject, error)
}

// argumentWords describe the arguments the tools share.
var argumentWords = map[string]string{
	"namespace":    "The data set's namespace.",
	"dataSet":      "The data set.",
	"point":        "Immutable recovery point ID.",
	"class":        "The preservation class of the point's plan; the only one without it.",
	"confirmation": "The confirmation the plan returned. It works once and expires after a few minutes.",
	"reason":       "Why the person asks, in their words.",
}

func preserveTargetOf(args map[string]string) preserveTarget {
	return preserveTarget{Namespace: args["namespace"], DataSet: args["dataSet"], Point: args["point"], Class: args["class"]}
}

// confirmNext tells a client what to do with a plan.
func confirmNext(tool string, expires time.Time) string {
	return fmt.Sprintf("\nNothing was requested. Show this plan to the person and get their agreement first. Then call %s with this confirmation and their reason; it works once, until %s.", tool, expires.Format(time.RFC3339))
}

var guardedTools = []guardedTool{
	{name: "plan_preserve", readOnly: true,
		description: "Read what keeping one recovery point beyond its retention would make and cost, and get the confirmation preserve needs. It changes nothing. Show the returned plan to the person.",
		required:    []string{"namespace", "dataSet", "point"}, optional: []string{"class"},
		call: func(g *guarded, ctx context.Context, token string, args map[string]string) (string, mcpObject, error) {
			plan, err := g.planPreserve(ctx, token, preserveTargetOf(args))
			if err != nil {
				return "", nil, err
			}
			text := plan.Text()
			return text + confirmNext("preserve", plan.Expires) + "\nconfirmation: " + plan.Confirmation, mcpObject{
				"plan": text, "confirmation": plan.Confirmation, "expires": plan.Expires, "class": plan.Request.Class, "run": plan.Run, "storedBytes": plan.Bytes, "lockDays": plan.Days,
			}, nil
		}},
	{name: "preserve", destructive: true,
		description: "Keep one recovery point beyond its retention, as plan_preserve showed it. This cannot be undone. Show that plan to the person and get their agreement before you call this.",
		required:    []string{"namespace", "dataSet", "point", "confirmation", "reason"},
		call: func(g *guarded, ctx context.Context, token string, args map[string]string) (string, mcpObject, error) {
			name, err := g.preserve(ctx, token, preserveTargetOf(args), args["confirmation"], args["reason"])
			if err != nil {
				return "", nil, err
			}
			return "Requested Preservation " + args["namespace"] + "/" + name + "; the point is kept only once its phase is Preserved.",
				mcpObject{"namespace": args["namespace"], "name": name}, nil
		}},
}

// list describes the tools.
func (g *guarded) list() []mcpObject {
	var tools []mcpObject
	for _, t := range guardedTools {
		properties := mcpObject{}
		for _, name := range slices.Concat(t.required, t.optional) {
			properties[name] = mcpObject{"type": "string", "description": argumentWords[name]}
		}
		tools = append(tools, mcpObject{"name": t.name, "description": t.description,
			"inputSchema": mcpObject{"type": "object", "required": t.required, "additionalProperties": false, "properties": properties},
			"annotations": mcpObject{"readOnlyHint": t.readOnly, "destructiveHint": t.destructive}})
	}
	return tools
}

// call runs one of the tools; known says whether name is one. A wrong argument is a protocol error, a refusal a tool's.
func (g *guarded) call(ctx context.Context, token, name string, raw map[string]json.RawMessage) (result, rpcError mcpObject, known bool) {
	i := slices.IndexFunc(guardedTools, func(t guardedTool) bool { return t.name == name })
	if i < 0 {
		return nil, nil, false
	}
	t := guardedTools[i]
	args := map[string]string{}
	for key, value := range raw {
		var text string
		if (!slices.Contains(t.required, key) && !slices.Contains(t.optional, key)) || json.Unmarshal(value, &text) != nil {
			return nil, mcpObject{"code": -32602, "message": name + " takes no argument " + key}, true
		}
		args[key] = text
	}
	var missing []string
	for _, key := range t.required {
		if _, given := args[key]; !given {
			missing = append(missing, key)
		}
	}
	if len(missing) > 0 {
		return nil, mcpObject{"code": -32602, "message": name + " needs " + strings.Join(missing, ", ")}, true
	}
	text, structured, err := t.call(g, ctx, token, args)
	if err != nil {
		_, words := answer(err)
		return mcpObject{"isError": true, "content": []mcpObject{{"type": "text", "text": words}}}, nil, true
	}
	return mcpObject{"structuredContent": structured, "content": []mcpObject{{"type": "text", "text": text}}}, nil, true
}
