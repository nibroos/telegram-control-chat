package security

import (
	"encoding/json"
	"testing"

	"telegram-pc-ai/internal/catalog"
	"telegram-pc-ai/internal/protocol"
)

func TestDecideClassifiesBaselineTiers(t *testing.T) {
	perms := NewPermissions(PermissionConfig{AllowDangerous: true})

	cases := map[string]catalog.Permission{
		catalog.ReadFile:    catalog.PermSafe,
		catalog.GitStatus:   catalog.PermSafe,
		catalog.Processes:   catalog.PermSafe,
		catalog.WriteFile:   catalog.PermApproval,
		catalog.RunCommand:  catalog.PermApproval,
		catalog.GitCheckout: catalog.PermApproval,
	}
	for tool, want := range cases {
		decision, err := perms.Decide(tool, json.RawMessage(`{}`))
		if err != nil {
			t.Errorf("%s: %v", tool, err)
			continue
		}
		if decision.Permission != want {
			t.Errorf("%s: tier = %v, want %v", tool, decision.Permission, want)
		}
		if want == catalog.PermSafe && decision.RequiresApproval() {
			t.Errorf("%s: a read-only tool was marked as needing approval", tool)
		}
	}
}

// Arguments may raise the tier but never lower it.
func TestDecideEscalatesOnDangerousArguments(t *testing.T) {
	perms := NewPermissions(PermissionConfig{AllowDangerous: true})

	plain, err := perms.Decide(catalog.DeleteFile, json.RawMessage(`{"path":"/p/x"}`))
	if err != nil {
		t.Fatal(err)
	}
	if plain.Permission != catalog.PermApproval {
		t.Fatalf("deleting one file = %v, want APPROVAL", plain.Permission)
	}

	recursive, err := perms.Decide(catalog.DeleteFile, json.RawMessage(`{"path":"/p/x","recursive":true}`))
	if err != nil {
		t.Fatal(err)
	}
	if recursive.Permission != catalog.PermDangerous {
		t.Fatalf("recursive delete = %v, want DANGEROUS", recursive.Permission)
	}
	if recursive.Reason == "" {
		t.Fatal("no explanation was produced for the user")
	}
}

func TestDangerousOperationsRefusedWhenDisabled(t *testing.T) {
	perms := NewPermissions(PermissionConfig{AllowDangerous: false})

	_, err := perms.Decide(catalog.DeleteFile, json.RawMessage(`{"path":"/p/x","recursive":true}`))
	if err == nil {
		t.Fatal("a dangerous operation was allowed with allow_dangerous disabled")
	}
	if err.Code != protocol.ErrPermissionDenied {
		t.Fatalf("code = %q, want PERMISSION_DENIED", err.Code)
	}
}

func TestDisabledToolsAreHiddenAndRefused(t *testing.T) {
	perms := NewPermissions(PermissionConfig{DisabledTools: []string{catalog.RunCommand}})

	if perms.Enabled(catalog.RunCommand) {
		t.Fatal("a disabled tool reported as enabled")
	}
	for _, def := range perms.EnabledTools() {
		if def.Name == catalog.RunCommand {
			t.Fatal("a disabled tool was offered to the model")
		}
	}
	if _, err := perms.Decide(catalog.RunCommand, json.RawMessage(`{}`)); err == nil {
		t.Fatal("a disabled tool was still executable")
	}
}

func TestDecideRejectsUnknownTools(t *testing.T) {
	perms := NewPermissions(PermissionConfig{})

	_, err := perms.Decide("execute_any_command", json.RawMessage(`{}`))
	if err == nil {
		t.Fatal("an invented tool name was accepted")
	}
	if err.Code != protocol.ErrToolNotFound {
		t.Fatalf("code = %q, want TOOL_NOT_FOUND", err.Code)
	}
}

func TestOverrideCanTightenAndRelax(t *testing.T) {
	tightened := NewPermissions(PermissionConfig{
		Overrides: map[string]catalog.Permission{catalog.ReadFile: catalog.PermApproval},
	})
	decision, err := tightened.Decide(catalog.ReadFile, json.RawMessage(`{"path":"/p/x"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !decision.RequiresApproval() {
		t.Fatal("an override raising read_file to APPROVAL had no effect")
	}

	relaxed := NewPermissions(PermissionConfig{
		Overrides: map[string]catalog.Permission{catalog.Screenshot: catalog.PermSafe},
	})
	shot, err := relaxed.Decide(catalog.Screenshot, json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	// The screenshot tool's own risk function reports APPROVAL, and risk may
	// only escalate, so relaxing the baseline cannot drop below it.
	if shot.Permission != catalog.PermApproval {
		t.Fatalf("tier = %v, want APPROVAL: risk must not be overridden downwards", shot.Permission)
	}
}
