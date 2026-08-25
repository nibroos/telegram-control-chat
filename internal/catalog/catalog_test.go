package catalog

import (
	"encoding/json"
	"testing"
)

// Every tool must be fully specified: the model is given these schemas
// verbatim, and a missing field is a bug the user would see as odd behaviour.
func TestEveryToolIsFullySpecified(t *testing.T) {
	for _, def := range All() {
		if def.Name == "" {
			t.Error("a tool has no name")
		}
		if len(def.Description) < 20 {
			t.Errorf("%s: description is too short to guide the model", def.Name)
		}
		if def.Timeout <= 0 {
			t.Errorf("%s: no timeout is set", def.Name)
		}
		if def.Category == "" {
			t.Errorf("%s: no category", def.Name)
		}
		if def.Schema == nil {
			t.Errorf("%s: no schema", def.Name)
			continue
		}
		if def.Schema["type"] != "object" {
			t.Errorf("%s: schema type is %v, want object", def.Name, def.Schema["type"])
		}
		if _, ok := def.Schema["properties"]; !ok {
			t.Errorf("%s: schema has no properties", def.Name)
		}
		if def.Schema["additionalProperties"] != false {
			t.Errorf("%s: schema permits additional properties", def.Name)
		}
		if _, err := json.Marshal(map[string]any(def.Schema)); err != nil {
			t.Errorf("%s: schema is not serialisable: %v", def.Name, err)
		}
	}
}

// Required properties must exist in the schema, or the model is told to send a
// field that is then rejected as unknown.
func TestRequiredFieldsAreDeclared(t *testing.T) {
	for _, def := range All() {
		required, _ := def.Schema["required"].([]string)
		props, _ := def.Schema["properties"].(map[string]any)
		for _, field := range required {
			if _, ok := props[field]; !ok {
				t.Errorf("%s: required field %q is not among the properties", def.Name, field)
			}
		}
	}
}

// The tiers listed in specification section 12 are load-bearing: a read-only
// tool marked APPROVAL is merely annoying, but a write marked SAFE would run
// without asking.
func TestReadOnlyToolsAreSafeAndMutatingToolsAreNot(t *testing.T) {
	readOnly := []string{SystemInfo, Processes, Process, ListDirectory, ReadFile,
		GitStatus, GitDiff, GitLog, GitBranch, DiskUsage, NetworkConnections}
	for _, name := range readOnly {
		def, ok := Get(name)
		if !ok {
			t.Fatalf("%s is missing from the catalog", name)
		}
		if def.Permission != PermSafe {
			t.Errorf("%s: tier = %v, want SAFE", name, def.Permission)
		}
	}

	mutating := []string{WriteFile, DeleteFile, MoveFile, RunCommand, StopProcess,
		GitCheckout, GitPull, Screenshot}
	for _, name := range mutating {
		def, ok := Get(name)
		if !ok {
			t.Fatalf("%s is missing from the catalog", name)
		}
		if def.Permission < PermApproval {
			t.Errorf("%s: tier = %v, want at least APPROVAL", name, def.Permission)
		}
	}
}

func TestEffectivePermissionOnlyEscalatesFromRisk(t *testing.T) {
	def, _ := Get(DeleteFile)

	level, reason := EffectivePermission(def, nil, json.RawMessage(`{"path":"/x","recursive":true}`))
	if level != PermDangerous {
		t.Fatalf("tier = %v, want DANGEROUS", level)
	}
	if reason == "" {
		t.Fatal("no reason was produced")
	}

	// An operator override sets the baseline; risk still escalates above it.
	safe := PermSafe
	level, _ = EffectivePermission(def, &safe, json.RawMessage(`{"path":"/x","recursive":true}`))
	if level != PermDangerous {
		t.Fatalf("tier = %v after relaxing the baseline, want DANGEROUS", level)
	}
}

func TestParsePermissionRoundTrips(t *testing.T) {
	for _, p := range []Permission{PermSafe, PermApproval, PermDangerous} {
		parsed, err := ParsePermission(p.String())
		if err != nil {
			t.Fatalf("%v: %v", p, err)
		}
		if parsed != p {
			t.Fatalf("%v round-tripped to %v", p, parsed)
		}
	}
	if _, err := ParsePermission("ANYTHING"); err == nil {
		t.Fatal("an unknown permission level was accepted")
	}
}

// There must be no general-purpose escape hatch in the catalog: the whole
// design rests on the AI having no way to ask for arbitrary execution.
func TestCatalogHasNoUnrestrictedExecutionTool(t *testing.T) {
	for _, name := range Names() {
		switch name {
		case "execute_any_command", "eval", "shell", "exec", "sudo", "system":
			t.Fatalf("the catalog exposes an unrestricted execution tool: %s", name)
		}
	}
}
