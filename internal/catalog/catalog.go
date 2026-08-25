// Package catalog defines the closed set of operations the AI may request:
// their names, argument schemas, risk tiers and timeouts.
//
// It sits below both the permission system and the tool executors so that the
// Bot Backend (which decides whether a call is allowed) and the PC Agent (which
// decides whether it can be carried out) read the same definitions. Neither
// side can invent a tool the other does not know about.
package catalog

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Permission is the risk tier of an operation (specification section 12).
type Permission int

const (
	// PermSafe operations are read-only and execute automatically.
	PermSafe Permission = iota
	// PermApproval operations mutate state and require Telegram confirmation.
	PermApproval
	// PermDangerous operations are destructive or irreversible. They always
	// require explicit confirmation and can be disabled entirely.
	PermDangerous
)

func (p Permission) String() string {
	switch p {
	case PermSafe:
		return "SAFE"
	case PermApproval:
		return "APPROVAL"
	case PermDangerous:
		return "DANGEROUS"
	default:
		return "UNKNOWN"
	}
}

// ParsePermission maps configuration strings onto permission tiers.
func ParsePermission(s string) (Permission, error) {
	switch strings.ToUpper(strings.TrimSpace(s)) {
	case "SAFE":
		return PermSafe, nil
	case "APPROVAL":
		return PermApproval, nil
	case "DANGEROUS":
		return PermDangerous, nil
	default:
		return PermSafe, fmt.Errorf("unknown permission level %q", s)
	}
}

// Schema is a JSON Schema fragment describing a tool's arguments.
type Schema map[string]any

// Definition describes one tool end to end.
type Definition struct {
	Name        string
	Description string
	Schema      Schema
	// Permission is the *baseline* tier. Arguments may escalate it further via
	// Risk; they may never lower it.
	Permission Permission
	Timeout    time.Duration
	// Risk optionally inspects arguments to escalate the tier and to explain to
	// the user what is about to happen. It must never return a tier below the
	// baseline; EffectivePermission enforces that regardless.
	Risk func(args json.RawMessage) (Permission, string)
	// Category groups tools in /help output.
	Category string
}

func obj(props map[string]any, required ...string) Schema {
	if required == nil {
		required = []string{}
	}
	return Schema{
		"type":                 "object",
		"properties":           props,
		"required":             required,
		"additionalProperties": false,
	}
}

func str(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }
func integer(desc string) map[string]any {
	return map[string]any{"type": "integer", "description": desc}
}
func boolean(desc string) map[string]any {
	return map[string]any{"type": "boolean", "description": desc}
}

// Tool name constants keep the bot, agent and tests from drifting on spelling.
const (
	SystemInfo         = "get_system_info"
	Processes          = "get_processes"
	Process            = "get_process"
	NetworkConnections = "get_network_connections"
	DiskUsage          = "disk_usage"
	ListDirectory      = "list_directory"
	ReadFile           = "read_file"
	WriteFile          = "write_file"
	DeleteFile         = "delete_file"
	MoveFile           = "move_file"
	GitStatus          = "git_status"
	GitDiff            = "git_diff"
	GitLog             = "git_log"
	GitBranch          = "git_branch"
	GitCheckout        = "git_checkout"
	GitPull            = "git_pull"
	RunCommand         = "run_command"
	StopProcess        = "stop_process"
	Screenshot         = "take_screenshot"
)

// catalog is the immutable source of truth. Use Get/All to read it.
var catalog = map[string]*Definition{
	SystemInfo: {
		Name:        SystemInfo,
		Description: "Get hostname, OS, architecture, CPU count and load, memory usage, disk usage and uptime of the controlled PC. Use this for questions about CPU, RAM, disk or uptime.",
		Schema:      obj(map[string]any{}),
		Permission:  PermSafe,
		Timeout:     15 * time.Second,
		Category:    "system",
	},
	Processes: {
		Name:        Processes,
		Description: "List running processes with pid, name, cpu percent and memory in MB. Prefer this over run_command(\"ps aux\").",
		Schema: obj(map[string]any{
			"filter": str("Optional case-insensitive substring to match against the process name or command line."),
			"limit":  integer("Maximum number of processes to return, default 30, sorted by CPU usage."),
		}),
		Permission: PermSafe,
		Timeout:    20 * time.Second,
		Category:   "process",
	},
	Process: {
		Name:        Process,
		Description: "Get detailed information about one process by pid.",
		Schema: obj(map[string]any{
			"pid": integer("Process ID."),
		}, "pid"),
		Permission: PermSafe,
		Timeout:    15 * time.Second,
		Category:   "process",
	},
	NetworkConnections: {
		Name:        NetworkConnections,
		Description: "List listening sockets and established connections with the owning pid and process name. Use this to answer questions like 'what is using port 3000?'.",
		Schema: obj(map[string]any{
			"port": integer("Optional port number to filter on."),
		}),
		Permission: PermSafe,
		Timeout:    20 * time.Second,
		Category:   "system",
	},
	DiskUsage: {
		Name:        DiskUsage,
		Description: "Report disk usage for a filesystem path.",
		Schema: obj(map[string]any{
			"path": str("Filesystem path to inspect. Defaults to the user's home directory."),
		}),
		Permission: PermSafe,
		Timeout:    15 * time.Second,
		Category:   "system",
	},
	ListDirectory: {
		Name:        ListDirectory,
		Description: "List the entries of a directory with name, type, size and modification time.",
		Schema: obj(map[string]any{
			"path": str("Absolute directory path. Must be inside an allowed directory."),
		}, "path"),
		Permission: PermSafe,
		Timeout:    20 * time.Second,
		Category:   "filesystem",
	},
	ReadFile: {
		Name:        ReadFile,
		Description: "Read a UTF-8 text file. Prefer this over run_command(\"cat file\"). Output is truncated for very large files.",
		Schema: obj(map[string]any{
			"path":       str("Absolute file path. Must be inside an allowed directory."),
			"max_bytes":  integer("Optional maximum number of bytes to read, default 200000."),
			"start_line": integer("Optional 1-based line to start from."),
			"end_line":   integer("Optional 1-based inclusive line to stop at."),
		}, "path"),
		Permission: PermSafe,
		Timeout:    20 * time.Second,
		Category:   "filesystem",
	},
	WriteFile: {
		Name:        WriteFile,
		Description: "Create or overwrite a text file. Always read the existing file first so the change can be shown to the user as a diff.",
		Schema: obj(map[string]any{
			"path":    str("Absolute file path. Must be inside an allowed directory."),
			"content": str("Full new content of the file."),
		}, "path", "content"),
		Permission: PermApproval,
		Timeout:    30 * time.Second,
		Category:   "filesystem",
	},
	DeleteFile: {
		Name:        DeleteFile,
		Description: "Delete a single file. Recursive directory deletion is a separate, dangerous operation and must be requested explicitly.",
		Schema: obj(map[string]any{
			"path":      str("Absolute path to delete."),
			"recursive": boolean("Delete a directory and its contents. This is a DANGEROUS operation."),
		}, "path"),
		Permission: PermApproval,
		Timeout:    30 * time.Second,
		Category:   "filesystem",
		Risk: func(args json.RawMessage) (Permission, string) {
			var a struct {
				Path      string `json:"path"`
				Recursive bool   `json:"recursive"`
			}
			_ = json.Unmarshal(args, &a)
			if a.Recursive {
				return PermDangerous, "Recursively deletes " + a.Path + " and everything inside it. This cannot be undone."
			}
			return PermApproval, "Permanently deletes " + a.Path + "."
		},
	},
	MoveFile: {
		Name:        MoveFile,
		Description: "Move or rename a file. Both source and destination must be inside allowed directories.",
		Schema: obj(map[string]any{
			"source":      str("Absolute source path."),
			"destination": str("Absolute destination path."),
		}, "source", "destination"),
		Permission: PermApproval,
		Timeout:    30 * time.Second,
		Category:   "filesystem",
	},
	GitStatus: {
		Name:        GitStatus,
		Description: "Show git status for a repository. Prefer this over run_command(\"git status\").",
		Schema: obj(map[string]any{
			"path": str("Absolute path inside a git repository."),
		}, "path"),
		Permission: PermSafe,
		Timeout:    30 * time.Second,
		Category:   "git",
	},
	GitDiff: {
		Name:        GitDiff,
		Description: "Show the working tree diff for a repository.",
		Schema: obj(map[string]any{
			"path":   str("Absolute path inside a git repository."),
			"staged": boolean("Show staged changes instead of unstaged ones."),
			"file":   str("Optional path to limit the diff to."),
		}, "path"),
		Permission: PermSafe,
		Timeout:    30 * time.Second,
		Category:   "git",
	},
	GitLog: {
		Name:        GitLog,
		Description: "Show recent commits for a repository.",
		Schema: obj(map[string]any{
			"path":  str("Absolute path inside a git repository."),
			"limit": integer("Number of commits to return, default 20."),
		}, "path"),
		Permission: PermSafe,
		Timeout:    30 * time.Second,
		Category:   "git",
	},
	GitBranch: {
		Name:        GitBranch,
		Description: "List local branches and show which one is checked out.",
		Schema: obj(map[string]any{
			"path": str("Absolute path inside a git repository."),
		}, "path"),
		Permission: PermSafe,
		Timeout:    30 * time.Second,
		Category:   "git",
	},
	GitCheckout: {
		Name:        GitCheckout,
		Description: "Check out an existing branch. This changes the working tree and requires approval.",
		Schema: obj(map[string]any{
			"path":   str("Absolute path inside a git repository."),
			"branch": str("Branch name to check out."),
		}, "path", "branch"),
		Permission: PermApproval,
		Timeout:    60 * time.Second,
		Category:   "git",
		Risk: func(args json.RawMessage) (Permission, string) {
			var a struct {
				Branch string `json:"branch"`
			}
			_ = json.Unmarshal(args, &a)
			return PermApproval, "Switches the working tree to branch " + a.Branch + ". Uncommitted changes may block or be carried over."
		},
	},
	GitPull: {
		Name:        GitPull,
		Description: "Pull the current branch from its remote. Requires approval.",
		Schema: obj(map[string]any{
			"path": str("Absolute path inside a git repository."),
		}, "path"),
		Permission: PermApproval,
		Timeout:    120 * time.Second,
		Category:   "git",
	},
	RunCommand: {
		Name:        RunCommand,
		Description: "Run an allow-listed program with explicit arguments. There is no shell: pipes, redirection, globbing and command substitution are rejected. Always prefer a dedicated tool (git_status, read_file, get_processes) when one exists.",
		Schema: obj(map[string]any{
			"command":           str("Full command line, for example \"go test ./...\". The first token must be an allow-listed program."),
			"working_directory": str("Absolute directory to run in. Must be inside an allowed directory."),
			"timeout_seconds":   integer("Optional timeout in seconds. Capped by server configuration."),
		}, "command", "working_directory"),
		Permission: PermApproval,
		Timeout:    120 * time.Second,
		Category:   "terminal",
		Risk: func(args json.RawMessage) (Permission, string) {
			var a struct {
				Command string `json:"command"`
			}
			_ = json.Unmarshal(args, &a)
			return PermApproval, "Executes: " + a.Command
		},
	},
	StopProcess: {
		Name:        StopProcess,
		Description: "Terminate a process by pid, sending SIGTERM and escalating to SIGKILL only if requested.",
		Schema: obj(map[string]any{
			"pid":   integer("Process ID to stop."),
			"force": boolean("Send SIGKILL instead of SIGTERM. The process cannot clean up."),
		}, "pid"),
		Permission: PermApproval,
		Timeout:    30 * time.Second,
		Category:   "process",
		Risk: func(args json.RawMessage) (Permission, string) {
			var a struct {
				PID   int  `json:"pid"`
				Force bool `json:"force"`
			}
			_ = json.Unmarshal(args, &a)
			if a.Force {
				return PermDangerous, fmt.Sprintf("Force kills pid %d. Unsaved work in that process is lost.", a.PID)
			}
			return PermApproval, fmt.Sprintf("Terminates pid %d.", a.PID)
		},
	},
	Screenshot: {
		Name:        Screenshot,
		Description: "Capture the current screen of the controlled PC as a PNG image. Use this only when the user asks about what is on their screen.",
		Schema:      obj(map[string]any{}),
		Permission:  PermApproval,
		Timeout:     15 * time.Second,
		Category:    "system",
		Risk: func(json.RawMessage) (Permission, string) {
			return PermApproval, "Captures whatever is currently displayed on the PC screen, including any private content."
		},
	},
}

// Get returns the definition for a tool name.
func Get(name string) (*Definition, bool) {
	d, ok := catalog[name]
	return d, ok
}

// Names returns every tool name, sorted.
func Names() []string {
	out := make([]string, 0, len(catalog))
	for name := range catalog {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// All returns every definition, sorted by name.
func All() []*Definition {
	out := make([]*Definition, 0, len(catalog))
	for _, name := range Names() {
		out = append(out, catalog[name])
	}
	return out
}

// EffectivePermission combines the baseline tier, any configured override and
// the argument-derived risk.
//
// The operator's config override replaces the baseline (they may relax or
// tighten a tool deliberately). The argument-derived risk may then only
// escalate: a misbehaving Risk function can never turn a destructive call into
// a safe one.
func EffectivePermission(d *Definition, override *Permission, args json.RawMessage) (Permission, string) {
	base := d.Permission
	if override != nil {
		base = *override
	}
	reason := ""
	if d.Risk != nil {
		risk, text := d.Risk(args)
		reason = text
		if risk > base {
			base = risk
		}
	}
	return base, reason
}
