package security

import (
	"encoding/json"

	"telegram-pc-ai/internal/catalog"
	"telegram-pc-ai/internal/protocol"
)

// Permissions is the Bot Backend's answer to "is this action allowed?".
//
// It runs before anything reaches the PC Agent. The AI has no influence over
// it: the model chooses a tool and arguments, and this decides the tier.
type Permissions struct {
	overrides      map[string]catalog.Permission
	disabled       map[string]bool
	allowDangerous bool
}

// PermissionConfig is the operator-supplied configuration.
type PermissionConfig struct {
	// Overrides re-tiers individual tools, keyed by tool name.
	Overrides map[string]catalog.Permission
	// DisabledTools are removed from the catalog entirely: the AI never sees
	// them and a forged call is rejected.
	DisabledTools []string
	// AllowDangerous must be true for DANGEROUS operations to be offered at
	// all. When false they are refused even if the user would approve.
	AllowDangerous bool
}

// NewPermissions builds the permission gate.
func NewPermissions(cfg PermissionConfig) *Permissions {
	p := &Permissions{
		overrides:      map[string]catalog.Permission{},
		disabled:       map[string]bool{},
		allowDangerous: cfg.AllowDangerous,
	}
	for name, level := range cfg.Overrides {
		p.overrides[name] = level
	}
	for _, name := range cfg.DisabledTools {
		p.disabled[name] = true
	}
	return p
}

// PermissionDecision is the outcome of the permission check.
type PermissionDecision struct {
	Tool       *catalog.Definition
	Permission catalog.Permission
	// Reason is a human-readable description of the effect, shown in the
	// approval prompt.
	Reason string
}

// RequiresApproval reports whether a human must confirm before execution.
func (d PermissionDecision) RequiresApproval() bool { return d.Permission >= catalog.PermApproval }

// Enabled reports whether a tool is exposed at all.
func (p *Permissions) Enabled(name string) bool {
	if p.disabled[name] {
		return false
	}
	def, ok := catalog.Get(name)
	if !ok {
		return false
	}
	// A DANGEROUS-by-default tool stays hidden unless dangerous operations are
	// switched on.
	level := def.Permission
	if o, ok := p.overrides[name]; ok {
		level = o
	}
	if level == catalog.PermDangerous && !p.allowDangerous {
		return false
	}
	return true
}

// EnabledTools returns the definitions the AI is allowed to see.
func (p *Permissions) EnabledTools() []*catalog.Definition {
	var out []*catalog.Definition
	for _, def := range catalog.All() {
		if p.Enabled(def.Name) {
			out = append(out, def)
		}
	}
	return out
}

// Decide classifies a concrete tool call.
func (p *Permissions) Decide(name string, args json.RawMessage) (PermissionDecision, *protocol.Error) {
	def, ok := catalog.Get(name)
	if !ok {
		return PermissionDecision{}, protocol.Errorf(protocol.ErrToolNotFound, "unknown tool %q", name)
	}
	if p.disabled[name] {
		return PermissionDecision{}, protocol.Errorf(protocol.ErrPermissionDenied, "tool %q is disabled on this deployment", name)
	}

	var override *catalog.Permission
	if o, exists := p.overrides[name]; exists {
		o := o
		override = &o
	}
	level, reason := catalog.EffectivePermission(def, override, args)
	if level == catalog.PermDangerous && !p.allowDangerous {
		return PermissionDecision{}, protocol.Errorf(protocol.ErrPermissionDenied,
			"this is a DANGEROUS operation and dangerous operations are disabled on this deployment")
	}
	if reason == "" {
		reason = def.Description
	}
	return PermissionDecision{Tool: def, Permission: level, Reason: reason}, nil
}
