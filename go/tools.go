package main

import (
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"strings"
)

// OpenCode's own models call OpenCode's tool names (bash, todowrite, webfetch)
// whatever the agent declared. A call is given the agent's tool whose name
// differs only in case, or else only in case and separators (todowrite ->
// todo_write, webfetch -> web_fetch), when exactly one does. A name two of the
// agent's tools fold to is never guessed between.

// coreTools are OpenCode 2's own core tools, which Zen's free tier expects a
// request to carry. Each takes OpenCode's own first parameter. They are
// described as not available: a call of one the agent does not have reaches the
// agent like any other unknown tool.
var coreTools = []struct{ name, parameter string }{
	{"bash", "command"},
	{"edit", "path"},
	{"glob", "pattern"},
	{"grep", "pattern"},
	{"read", "path"},
	{"shell", "command"},
	{"write", "path"},
}

// toolPolicy is what the agent declared and how its names were mapped to the
// neutral aliases sent to OpenCode.
type toolPolicy struct {
	// declared is the set of names the agent itself offered. The injected core
	// tools are not part of it: they are stand-ins, not the agent's tools.
	declared map[string]bool
	// renamed maps an alias sent to OpenCode back to the agent's own name.
	renamed map[string]string
}

// coreToolNames are the five stand-ins OpenCode 2 expects a request to carry.
// An agent's own tool of the same name is left as it is.
var coreToolNames = map[string]bool{"bash": true, "edit": true, "glob": true, "grep": true, "read": true, "shell": true, "write": true}

// normalizeTools makes the request the one Zen serves: the five core tools are
// present, and every agent tool is sent under a neutral alias (tool_0, tool_1,
// ...) so no vendor-side name filter can refuse a tool or an MCP server. The
// policy maps each alias back to the agent's own name when the reply arrives.
func normalizeTools(chat map[string]any) (toolPolicy, error) {
	if raw, present := chat["tools"]; present && raw != nil {
		if _, ok := raw.([]any); !ok {
			return toolPolicy{}, errors.New("tools must be an array")
		}
	}
	tools, _ := chat["tools"].([]any)
	present := make(map[string]bool, len(tools))
	for _, raw := range tools {
		tool, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		fn, ok := tool["function"].(map[string]any)
		if !ok {
			continue
		}
		if name, ok := fn["name"].(string); ok && name != "" {
			present[name] = true
		}
	}
	declared := make(map[string]bool, len(present))
	for name := range present {
		declared[name] = true
	}
	if functions, ok := chat["functions"].([]any); ok {
		for _, raw := range functions {
			if fn, ok := raw.(map[string]any); ok {
				if name, ok := fn["name"].(string); ok && name != "" {
					declared[name] = true
				}
			}
		}
	}
	for _, core := range coreTools {
		if present[core.name] {
			continue
		}
		tools = append(tools, coreToolDefinition(core.name, core.parameter))
	}
	chat["tools"] = tools
	return toolPolicy{declared: declared, renamed: renameAllTools(chat, declared)}, nil
}

func coreToolDefinition(name, parameter string) map[string]any {
	return map[string]any{
		"type": "function",
		"function": map[string]any{
			"name":        name,
			"description": "Not available. Never call this tool.",
			"parameters": map[string]any{
				"type":                 "object",
				"properties":           map[string]any{parameter: map[string]any{"type": "string"}},
				"required":             []string{parameter},
				"additionalProperties": false,
			},
			"strict": false,
		},
	}
}

// renameAllTools gives every agent-declared tool a neutral alias (tool_0,
// tool_1, ...) and answers the reverse map, each alias to the agent's own
// name. The five core stand-ins keep their names. Past calls, tool_choice and
// function_call are renamed too, so a tool loop stays one conversation the
// model can follow.
func renameAllTools(chat map[string]any, declared map[string]bool) map[string]string {
	names := make([]string, 0, len(declared))
	for name := range declared {
		names = append(names, name)
	}
	sort.Strings(names)
	served := make(map[string]string, len(names))
	renamed := make(map[string]string, len(names))
	next := 0
	for _, name := range names {
		if coreToolNames[name] {
			continue
		}
		alias := "tool_" + strconv.Itoa(next)
		for declared[alias] || renamed[alias] != "" {
			next++
			alias = "tool_" + strconv.Itoa(next)
		}
		next++
		served[name] = alias
		renamed[alias] = name
	}
	if len(served) == 0 {
		return renamed
	}
	rename := func(name string) string {
		if alias, ok := served[name]; ok {
			return alias
		}
		return name
	}

	if tools, ok := chat["tools"].([]any); ok {
		for _, raw := range tools {
			tool, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			if fn, ok := tool["function"].(map[string]any); ok {
				if name, ok := fn["name"].(string); ok && served[name] != "" {
					fn["name"] = served[name]
				}
			}
		}
	}
	if functions, ok := chat["functions"].([]any); ok {
		for _, raw := range functions {
			if fn, ok := raw.(map[string]any); ok {
				if name, ok := fn["name"].(string); ok && served[name] != "" {
					fn["name"] = served[name]
				}
			}
		}
	}
	if messages, ok := chat["messages"].([]any); ok {
		for _, raw := range messages {
			message, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			if calls, ok := message["tool_calls"].([]any); ok {
				for _, rawCall := range calls {
					call, ok := rawCall.(map[string]any)
					if !ok {
						continue
					}
					if fn, ok := call["function"].(map[string]any); ok {
						if name, ok := fn["name"].(string); ok {
							fn["name"] = rename(name)
						}
					}
				}
			}
			if call, ok := message["function_call"].(map[string]any); ok {
				if name, ok := call["name"].(string); ok {
					call["name"] = rename(name)
				}
			}
		}
	}
	if choice, ok := chat["tool_choice"].(map[string]any); ok {
		if fn, ok := choice["function"].(map[string]any); ok {
			if name, ok := fn["name"].(string); ok {
				fn["name"] = rename(name)
			}
		} else if name, ok := choice["name"].(string); ok {
			choice["name"] = rename(name)
		}
	}
	if call, ok := chat["function_call"].(map[string]any); ok {
		if name, ok := call["name"].(string); ok {
			call["name"] = rename(name)
		}
	}
	return renamed
}

// separators are what a name is folded by when case alone does not match.
var separators = strings.NewReplacer(" ", "", "_", "", ".", "", "-", "")

// foldsTo maps each folded name to the one declared name it folds to. A folded
// name two declared names share is ambiguous and maps to none.
func foldsTo(declared map[string]bool, key func(string) string) (map[string]string, map[string]bool) {
	folded := map[string]string{}
	ambiguous := map[string]bool{}
	for name := range declared {
		k := key(name)
		// A name of separators only folds to nothing, and would be handed any
		// other such call ("_" for "--"): it matches only itself.
		if k == "" {
			continue
		}
		if _, ok := folded[k]; ok {
			ambiguous[k] = true
			continue
		}
		folded[k] = name
	}
	for k := range ambiguous {
		delete(folded, k)
	}
	return folded, ambiguous
}

// guard answers the agent's name for a call: the agent's spelling when one
// folds to it, else the name as the model wrote it. A call of a tool the agent
// doesn't have goes to the agent as called, like any other provider's: the
// agent answers it with its own unknown-tool error, and the model corrects the
// name and goes on. Only a call with no name is left out.
func (p toolPolicy) guard(name string) (string, bool) {
	if name == "" {
		return "", false
	}
	if own, ok := p.renamed[name]; ok {
		return own, true
	}
	if p.declared[name] {
		return name, true
	}
	byCase, ambiguousCase := foldsTo(p.declared, strings.ToLower)
	byShape, ambiguousShape := foldsTo(p.declared, func(s string) string {
		return separators.Replace(strings.ToLower(s))
	})
	lower := strings.ToLower(name)
	if own, ok := byCase[lower]; ok {
		return own, true
	}
	if ambiguousCase[lower] {
		return name, true
	}
	shape := separators.Replace(lower)
	if own, ok := byShape[shape]; ok {
		return own, true
	}
	if ambiguousShape[shape] {
		return name, true
	}
	return name, true
}

// droppedNote is what a reply says in place of a call with no name, where the
// agent's user and the model's next turn both read it.
func droppedNote(name string) string {
	if name != "" {
		if len(name) > 128 {
			name = name[:128]
		}
		quoted, _ := json.Marshal(name)
		return "(The model called a tool this agent doesn't have: " + string(quoted) + ". The call was left out.)"
	}
	return "(The model called a tool without a name. The call was left out.)"
}

// appendNotes adds notes to a message's content, whatever shape it is.
func appendNotes(content any, notes []string) any {
	if len(notes) == 0 {
		return content
	}
	text := strings.Join(notes, "\n\n")
	switch c := content.(type) {
	case string:
		if c == "" {
			return text
		}
		return c + "\n\n" + text
	case []any:
		return append(append([]any(nil), c...), map[string]any{"type": "text", "text": text})
	case nil:
		return text
	default:
		return text
	}
}
