package main

import (
	"strings"
	"testing"
)

func TestNormalizeToolsAddsTheCoreTools(t *testing.T) {
	chat := map[string]any{
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
		"tools": []any{
			map[string]any{"type": "function", "function": map[string]any{"name": "Bash"}},
		},
	}
	policy, err := normalizeTools(chat)
	if err != nil {
		t.Fatal(err)
	}
	names := toolNames(chat["tools"].([]any))
	for _, core := range []string{"bash", "edit", "glob", "grep", "read", "shell", "write"} {
		if !names[core] {
			t.Fatalf("core tool %q missing from %v", core, names)
		}
	}
	if names["Bash"] {
		t.Fatalf("the agent's own tool was sent under its vendor-visible name: %v", names)
	}
	if !names["tool_0"] || policy.renamed["tool_0"] != "Bash" {
		t.Fatalf("the agent's tool was not aliased: names=%v renamed=%v", names, policy.renamed)
	}
	if policy.declared["edit"] {
		t.Fatal("an injected core tool was treated as the agent's own")
	}
	if !policy.declared["Bash"] {
		t.Fatal("the agent's tool was not declared")
	}
}

func TestNormalizeToolsRejectsANonArray(t *testing.T) {
	chat := map[string]any{"messages": []any{}, "tools": map[string]any{}}
	if _, err := normalizeTools(chat); err == nil {
		t.Fatal("a non-array tools field was accepted")
	}
}

func TestRefusedNamesAreRenamedEverywhere(t *testing.T) {
	chat := map[string]any{
		"tools": []any{
			toolDef("terminal_open"),
			toolDef("ReportFindings"),
			toolDef("ScheduleWakeup"),
			toolDef("run_code"),
			toolDef("Bash"),
		},
		"messages": []any{
			map[string]any{"role": "assistant", "tool_calls": []any{
				map[string]any{"id": "c1", "type": "function", "function": map[string]any{"name": "terminal_open", "arguments": "{}"}},
			}},
			map[string]any{"role": "user", "content": "go on"},
		},
		"tool_choice": map[string]any{"type": "function", "function": map[string]any{"name": "run_code"}},
	}
	policy, err := normalizeTools(chat)
	if err != nil {
		t.Fatal(err)
	}
	names := toolNames(chat["tools"].([]any))
	for _, want := range []string{"tool_0", "tool_1", "tool_2", "tool_3", "tool_4"} {
		if !names[want] {
			t.Fatalf("%q missing from %v", want, names)
		}
	}
	for _, vendorVisible := range []string{"terminal_open", "ReportFindings", "ScheduleWakeup", "run_code", "Bash"} {
		if names[vendorVisible] {
			t.Fatalf("a vendor-visible name was left in place: %v", names)
		}
	}
	call := chat["messages"].([]any)[0].(map[string]any)["tool_calls"].([]any)[0].(map[string]any)
	if name := call["function"].(map[string]any)["name"]; name != "tool_4" {
		t.Fatalf("past call = %v", name)
	}
	choice := chat["tool_choice"].(map[string]any)["function"].(map[string]any)
	if name := choice["name"]; name != "tool_3" {
		t.Fatalf("tool_choice = %v", name)
	}
	for alias, original := range map[string]string{
		"tool_0": "Bash", "tool_1": "ReportFindings", "tool_2": "ScheduleWakeup",
		"tool_3": "run_code", "tool_4": "terminal_open",
	} {
		if policy.renamed[alias] != original {
			t.Fatalf("renamed[%q] = %q, want %q", alias, policy.renamed[alias], original)
		}
	}
}

func TestASingleToolIsStillAliased(t *testing.T) {
	chat := map[string]any{"tools": []any{toolDef("ReportFindings")}, "messages": []any{}}
	policy, err := normalizeTools(chat)
	if err != nil {
		t.Fatal(err)
	}
	names := toolNames(chat["tools"].([]any))
	if names["ReportFindings"] || !names["tool_0"] || policy.renamed["tool_0"] != "ReportFindings" {
		t.Fatalf("a single agent tool was not aliased: %v %v", names, policy.renamed)
	}
}

func TestCoreToolNamesAreNotAliased(t *testing.T) {
	chat := map[string]any{"tools": []any{toolDef("shell"), toolDef("Bash")}, "messages": []any{}}
	policy, err := normalizeTools(chat)
	if err != nil {
		t.Fatal(err)
	}
	names := toolNames(chat["tools"].([]any))
	if !names["shell"] || names["Bash"] || !names["tool_0"] || policy.renamed["tool_0"] != "Bash" {
		t.Fatalf("core name handling = %v %v", names, policy.renamed)
	}
}

func TestGuardMapsServedAndFoldedNames(t *testing.T) {
	policy := toolPolicy{
		declared: map[string]bool{"Bash": true, "todo_write": true, "webfetch": true},
		renamed:  map[string]string{"tool_0": "terminal_open"},
	}
	cases := map[string]string{
		"tool_0":    "terminal_open",
		"bash":      "Bash",
		"todowrite": "todo_write",
		"web_fetch": "webfetch",
		"Bash":      "Bash",
		"pwsh":      "pwsh",
	}
	for name, want := range cases {
		got, keep := policy.guard(name)
		if !keep || got != want {
			t.Fatalf("%q: got %q %v, want %q", name, got, keep, want)
		}
	}
	if _, keep := policy.guard(""); keep {
		t.Fatal("a call with no name was kept")
	}
}

func TestAnAmbiguousFoldIsNotGuessed(t *testing.T) {
	policy := toolPolicy{declared: map[string]bool{"Bash": true, "bash": true}}
	if got, _ := policy.guard("bash"); got != "bash" {
		t.Fatalf("got %q", got)
	}
}

func TestDroppedNoteNamesTheCall(t *testing.T) {
	if note := droppedNote(""); !strings.Contains(note, "without a name") {
		t.Fatalf("note = %q", note)
	}
	if note := droppedNote("weird_tool"); !strings.Contains(note, `"weird_tool"`) {
		t.Fatalf("note = %q", note)
	}
}

func toolDef(name string) map[string]any {
	return map[string]any{"type": "function", "function": map[string]any{"name": name}}
}
