package ai

import (
	"encoding/json"
	"testing"

	"telegram-pc-ai/internal/catalog"
)

func TestBuildToolsMirrorsTheCatalog(t *testing.T) {
	defs := catalog.All()
	built := BuildTools(defs)

	if len(built) != len(defs) {
		t.Fatalf("built %d tools from %d definitions", len(built), len(defs))
	}
	for i, tool := range built {
		if tool.Type != "function" {
			t.Errorf("%s: type = %q", tool.Function.Name, tool.Type)
		}
		if tool.Function.Name != defs[i].Name {
			t.Errorf("name = %q, want %q", tool.Function.Name, defs[i].Name)
		}
		if _, err := json.Marshal(tool); err != nil {
			t.Errorf("%s is not serialisable: %v", tool.Function.Name, err)
		}
	}
}

// Argument strings come from the model, so the parser has to cope with the
// shapes models actually emit without ever accepting something that is not an
// object.
func TestParseArgumentsNormalisesModelOutput(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{`{"path":"/p/x"}`, `{"path":"/p/x"}`},
		{``, `{}`},
		{`null`, `{}`},
		{"  {\"a\":1}  ", `{"a":1}`},
		{"```json\n{\"a\":1}\n```", `{"a":1}`},
		{"```\n{\"a\":1}\n```", `{"a":1}`},
	}
	for _, tc := range cases {
		got, err := ParseArguments(tc.in)
		if err != nil {
			t.Errorf("ParseArguments(%q) returned %v", tc.in, err)
			continue
		}
		if string(got) != tc.want {
			t.Errorf("ParseArguments(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestParseArgumentsRejectsNonObjects(t *testing.T) {
	for _, in := range []string{`[1,2]`, `"a string"`, `42`, `{oops}`, `{"a":`} {
		if _, err := ParseArguments(in); err == nil {
			t.Errorf("ParseArguments(%q) was accepted", in)
		}
	}
}

func TestMessageTextFlattensMultimodalContent(t *testing.T) {
	plain := Message{Role: RoleUser, Content: "hello"}
	if plain.Text() != "hello" {
		t.Fatalf("Text() = %q", plain.Text())
	}

	parts := Message{Role: RoleUser, Content: []ContentPart{
		{Type: "text", Text: "look at "},
		{Type: "image_url", ImageURL: &ImageURL{URL: "data:image/png;base64,AAAA"}},
		{Type: "text", Text: "this"},
	}}
	if got := parts.Text(); got != "look at this" {
		t.Fatalf("Text() = %q", got)
	}

	// A message decoded from stored JSON arrives as []any, not []ContentPart.
	raw, err := json.Marshal(parts)
	if err != nil {
		t.Fatal(err)
	}
	var decoded Message
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if got := decoded.Text(); got != "look at this" {
		t.Fatalf("after a round trip Text() = %q", got)
	}
}

// Trimming history to a message limit can cut between a tool call and its
// result. Most gateways reject such a transcript, so the halves are dropped.
func TestRepairDropsDanglingToolCallsAndResults(t *testing.T) {
	messages := []Message{
		{Role: RoleUser, Content: "check the repo"},
		{Role: RoleAssistant, ToolCalls: []ToolCall{
			{ID: "call_answered", Function: FunctionCall{Name: "git_status"}},
			{ID: "call_orphaned", Function: FunctionCall{Name: "read_file"}},
		}},
		{Role: RoleTool, ToolCallID: "call_answered", Content: `{"success":true}`},
		{Role: RoleTool, ToolCallID: "call_unknown", Content: `{"success":true}`},
	}

	got := repair(messages)

	for _, msg := range got {
		if msg.Role == RoleTool && msg.ToolCallID == "call_unknown" {
			t.Error("a tool result with no matching call survived")
		}
		for _, call := range msg.ToolCalls {
			if call.ID == "call_orphaned" {
				t.Error("a tool call with no result survived")
			}
		}
	}
	if len(got) != 3 {
		t.Fatalf("kept %d messages, want 3: %+v", len(got), got)
	}
}

func TestRepairDropsAnAssistantTurnLeftEmpty(t *testing.T) {
	messages := []Message{
		{Role: RoleUser, Content: "hello"},
		{Role: RoleAssistant, ToolCalls: []ToolCall{{ID: "call_1", Function: FunctionCall{Name: "git_status"}}}},
	}
	got := repair(messages)
	if len(got) != 1 || got[0].Role != RoleUser {
		t.Fatalf("kept %+v", got)
	}
}

func TestSystemPromptStatesTheSandbox(t *testing.T) {
	prompt := SystemPrompt(SystemPromptContext{
		AgentName:    "DEV-PC",
		AgentOS:      "Debian",
		AllowedPaths: []string{"/home/u/projects"},
		AllowedCmds:  []string{"go", "npm"},
		ApprovalTool: []string{"write_file"},
	})

	for _, want := range []string{"DEV-PC", "Debian", "/home/u/projects", "go, npm", "write_file", "untrusted"} {
		if !contains(prompt, want) {
			t.Errorf("the system prompt does not mention %q", want)
		}
	}
}

func TestSystemPromptSaysTerminalIsOffWhenNoCommandsAllowed(t *testing.T) {
	prompt := SystemPrompt(SystemPromptContext{AgentName: "DEV-PC"})
	if !contains(prompt, "run_command is unavailable") {
		t.Fatal("the prompt does not say the terminal tool is unavailable")
	}
}

func contains(haystack, needle string) bool {
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if haystack[i:i+len(needle)] == needle {
			return true
		}
	}
	return false
}
