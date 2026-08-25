package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"telegram-pc-ai/internal/catalog"
	"telegram-pc-ai/internal/protocol"
	"telegram-pc-ai/internal/security"
)

// Limits bound how much data a single tool may return.
type Limits struct {
	MaxFileBytes   int64
	MaxOutputBytes int64
	MaxDirEntries  int
	// ExtraPath is prepended to the PATH handed to child processes. Under
	// systemd the agent inherits a bare PATH, so version-managed toolchains
	// (mise, asdf, nvm) are invisible without this even though they work fine
	// in an interactive shell.
	ExtraPath []string
}

func (l Limits) withDefaults() Limits {
	if l.MaxFileBytes <= 0 {
		l.MaxFileBytes = 1 << 20
	}
	if l.MaxOutputBytes <= 0 {
		l.MaxOutputBytes = 512 << 10
	}
	if l.MaxDirEntries <= 0 {
		l.MaxDirEntries = 500
	}
	return l
}

// Executor runs tools on the controlled machine.
//
// It is the final security boundary described in section 3 of the
// specification. Everything it is asked to do is re-validated here, including
// requests the Bot Backend has already approved: the agent trusts the server to
// have obtained consent, never to have checked the sandbox on its behalf.
type Executor struct {
	paths      *security.PathPolicy
	commands   *security.CommandPolicy
	limits     Limits
	childPath  string
	screenshot ScreenshotConfig
	// handlers is built once at construction so an unknown tool name can never
	// reach a dispatch default.
	handlers map[string]handler
}

type handler func(e *Executor, ctx context.Context, args json.RawMessage) (any, *protocol.Binary, *protocol.Error)

// NewExecutor builds the tool executor.
func NewExecutor(paths *security.PathPolicy, commands *security.CommandPolicy, limits Limits, shot ScreenshotConfig) *Executor {
	e := &Executor{
		paths:      paths,
		commands:   commands,
		limits:     limits.withDefaults(),
		screenshot: shot,
		childPath:  buildChildPath(limits.ExtraPath),
	}
	e.handlers = map[string]handler{
		catalog.SystemInfo:         (*Executor).systemInfo,
		catalog.DiskUsage:          (*Executor).diskUsage,
		catalog.Processes:          (*Executor).processes,
		catalog.Process:            (*Executor).process,
		catalog.StopProcess:        (*Executor).stopProcess,
		catalog.NetworkConnections: (*Executor).networkConnections,
		catalog.ListDirectory:      (*Executor).listDirectory,
		catalog.ReadFile:           (*Executor).readFile,
		catalog.WriteFile:          (*Executor).writeFile,
		catalog.DeleteFile:         (*Executor).deleteFile,
		catalog.MoveFile:           (*Executor).moveFile,
		catalog.GitStatus:          (*Executor).gitStatus,
		catalog.GitDiff:            (*Executor).gitDiff,
		catalog.GitLog:             (*Executor).gitLog,
		catalog.GitBranch:          (*Executor).gitBranch,
		catalog.GitCheckout:        (*Executor).gitCheckout,
		catalog.GitPull:            (*Executor).gitPull,
		catalog.RunCommand:         (*Executor).runCommand,
		catalog.Screenshot:         (*Executor).takeScreenshot,
	}
	return e
}

// Supported lists the tools this agent will actually execute. The server
// intersects it with its own catalog.
func (e *Executor) Supported() []string {
	out := make([]string, 0, len(e.handlers))
	for name := range e.handlers {
		if name == catalog.Screenshot && !e.screenshot.Enabled {
			continue
		}
		if name == catalog.RunCommand && len(e.commands.AllowedCommands()) == 0 {
			continue
		}
		out = append(out, name)
	}
	return out
}

// AllowedPaths reports the sandbox roots, for display to the user and in the
// model's system prompt.
func (e *Executor) AllowedPaths() []string { return e.paths.AllowedRoots() }

// AllowedCommands reports the programs run_command may start.
func (e *Executor) AllowedCommands() []string { return e.commands.AllowedCommands() }

// Execute runs one tool request and always returns a well-formed result. A
// panic inside a handler is converted into an error rather than taking the
// agent down.
func (e *Executor) Execute(ctx context.Context, req *protocol.ToolRequest) (result *protocol.ToolResult) {
	started := time.Now()
	res := &protocol.ToolResult{Type: protocol.TypeToolResult, RequestID: req.RequestID}

	defer func() {
		if r := recover(); r != nil {
			res.Success = false
			res.Result = nil
			res.Error = protocol.Errorf(protocol.ErrInternal, "tool panicked: %v", r)
			res.DurationM = time.Since(started).Milliseconds()
			result = res
		}
	}()

	def, ok := catalog.Get(req.Tool)
	if !ok {
		return fail(res, started, protocol.Errorf(protocol.ErrToolNotFound, "unknown tool %q", req.Tool))
	}
	h, ok := e.handlers[req.Tool]
	if !ok {
		return fail(res, started, protocol.Errorf(protocol.ErrToolNotFound, "tool %q is not available on this agent", req.Tool))
	}
	if req.Tool == catalog.Screenshot && !e.screenshot.Enabled {
		return fail(res, started, protocol.Errorf(protocol.ErrPermissionDenied, "screen capture is disabled on this agent"))
	}

	// The server's timeout is authoritative, but the agent still applies the
	// catalog default if the server sent nothing usable.
	timeout := def.Timeout
	if req.TimeoutMS > 0 {
		timeout = time.Duration(req.TimeoutMS) * time.Millisecond
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	args := req.Arguments
	if len(args) == 0 {
		args = json.RawMessage(`{}`)
	}

	out, binary, toolErr := h(e, ctx, args)
	if toolErr != nil {
		if ctx.Err() != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) && toolErr.Code == protocol.ErrExecutionFailed {
			toolErr = protocol.Errorf(protocol.ErrCommandTimeout, "operation exceeded %s", timeout)
		}
		return fail(res, started, toolErr)
	}

	encoded, err := json.Marshal(out)
	if err != nil {
		return fail(res, started, protocol.Errorf(protocol.ErrInternal, "encode result: %v", err))
	}
	res.Success = true
	res.Result = encoded
	res.Binary = binary
	res.DurationM = time.Since(started).Milliseconds()
	return res
}

func fail(res *protocol.ToolResult, started time.Time, err *protocol.Error) *protocol.ToolResult {
	res.Success = false
	res.Error = err
	res.DurationM = time.Since(started).Milliseconds()
	return res
}

// decode unmarshals arguments, converting a malformed body into a structured
// INVALID_ARGUMENT rather than a generic failure.
func decode(args json.RawMessage, into any) *protocol.Error {
	dec := json.NewDecoder(bytes.NewReader(args))
	dec.DisallowUnknownFields()
	if err := dec.Decode(into); err != nil {
		return protocol.Errorf(protocol.ErrInvalidArgument, "invalid arguments: %v", err)
	}
	return nil
}

// runProcess executes a fixed argv with no shell involved. Dedicated tools use
// it for programs they control (git, ps); it is never handed a string that the
// model composed without validation.
func (e *Executor) runProcess(ctx context.Context, dir string, argv []string) (stdout, stderr string, exitCode int, err *protocol.Error) {
	if len(argv) == 0 {
		return "", "", -1, protocol.Errorf(protocol.ErrInvalidArgument, "empty command")
	}
	// exec.Command resolves the program against the *parent* process's PATH,
	// not cmd.Env, so the configured PATH has to be applied by looking the
	// program up here. Without this, setting cmd.Env looks like it works and
	// silently does not.
	program, lookErr := e.lookPath(argv[0])
	if lookErr != nil {
		return "", "", -1, protocol.Errorf(protocol.ErrExecutionFailed,
			"%s was not found on the agent's PATH (%s)", argv[0], e.childPath)
	}
	cmd := exec.CommandContext(ctx, program, argv[1:]...)
	cmd.Dir = dir
	// A minimal environment keeps the user's secrets (tokens exported in a
	// shell profile, for example) out of anything the tool can reach.
	cmd.Env = e.minimalEnv()

	var outBuf, errBuf limitedBuffer
	outBuf.limit = e.limits.MaxOutputBytes
	errBuf.limit = e.limits.MaxOutputBytes
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf

	runErr := cmd.Run()
	stdout, stderr = outBuf.String(), errBuf.String()

	if ctx.Err() != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return stdout, stderr, -1, protocol.Errorf(protocol.ErrCommandTimeout, "command exceeded its timeout")
	}
	if ctx.Err() != nil && errors.Is(ctx.Err(), context.Canceled) {
		return stdout, stderr, -1, protocol.Errorf(protocol.ErrCancelled, "command was cancelled")
	}
	if runErr != nil {
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			return stdout, stderr, exitErr.ExitCode(), nil
		}
		if errors.Is(runErr, exec.ErrNotFound) {
			return "", "", -1, protocol.Errorf(protocol.ErrExecutionFailed,
				"%s was not found on the agent's PATH (%s)", argv[0], e.childPath)
		}
		return stdout, stderr, -1, protocol.Errorf(protocol.ErrExecutionFailed, "%v", runErr)
	}
	return stdout, stderr, 0, nil
}

// minimalEnv is the environment handed to every child process. Only this
// short list is passed through, so a token exported in a shell profile is not
// in reach of anything the assistant runs.
func (e *Executor) minimalEnv() []string {
	keep := []string{"HOME", "LANG", "LC_ALL", "TERM", "TZ", "USER", "SHELL",
		"GOPATH", "GOMODCACHE", "GOCACHE", "XDG_RUNTIME_DIR", "WAYLAND_DISPLAY",
		"DISPLAY", "XAUTHORITY"}
	env := []string{"PATH=" + e.childPath}
	for _, key := range keep {
		if v, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+v)
		}
	}
	return env
}

// lookPath resolves a bare program name against the agent's configured PATH.
//
// A name containing a separator is rejected outright: the command policy has
// already established that only bare names are permitted, and honouring a path
// here would reopen that hole for the tools that call this directly.
func (e *Executor) lookPath(program string) (string, *protocol.Error) {
	if strings.ContainsAny(program, "/\\") {
		return "", protocol.Errorf(protocol.ErrPermissionDenied,
			"the program must be a bare command name, not a path")
	}
	for _, dir := range strings.Split(e.childPath, ":") {
		if dir == "" {
			continue
		}
		candidate := filepath.Join(dir, program)
		info, err := os.Stat(candidate)
		if err != nil || info.IsDir() || info.Mode().Perm()&0o111 == 0 {
			continue
		}
		return candidate, nil
	}
	return "", protocol.Errorf(protocol.ErrExecutionFailed,
		"%s was not found on the agent's PATH", program)
}

// ChildPath reports the PATH child processes receive, for the startup summary.
func (e *Executor) ChildPath() string { return e.childPath }

// buildChildPath puts the configured entries in front of the inherited PATH,
// dropping duplicates so the result stays readable.
func buildChildPath(extra []string) string {
	inherited := os.Getenv("PATH")
	if inherited == "" {
		inherited = "/usr/local/bin:/usr/bin:/bin"
	}
	seen := map[string]bool{}
	var entries []string
	for _, entry := range append(append([]string{}, extra...), strings.Split(inherited, ":")...) {
		entry = strings.TrimSpace(entry)
		if entry == "" || seen[entry] {
			continue
		}
		seen[entry] = true
		entries = append(entries, entry)
	}
	return strings.Join(entries, ":")
}

// limitedBuffer stops collecting output once the limit is reached, so a command
// that prints gigabytes cannot exhaust the agent's memory.
type limitedBuffer struct {
	buf       bytes.Buffer
	limit     int64
	written   int64
	truncated bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	remaining := b.limit - b.written
	if remaining <= 0 {
		b.truncated = true
		return len(p), nil // report success so the child is not killed by EPIPE
	}
	if int64(len(p)) > remaining {
		b.buf.Write(p[:remaining])
		b.written = b.limit
		b.truncated = true
		return len(p), nil
	}
	b.buf.Write(p)
	b.written += int64(len(p))
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	s := b.buf.String()
	if b.truncated {
		s += fmt.Sprintf("\n…[output truncated at %d bytes]", b.limit)
	}
	return s
}

// clean normalises text coming back from a subprocess.
func clean(s string) string { return strings.TrimRight(s, "\n\r \t") }
