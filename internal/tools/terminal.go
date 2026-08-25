package tools

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"time"

	"telegram-pc-ai/internal/protocol"
)

// RunCommandResult is the payload of run_command.
type RunCommandResult struct {
	Success    bool     `json:"success"`
	Command    []string `json:"command"`
	Directory  string   `json:"working_directory"`
	ExitCode   int      `json:"exit_code"`
	Stdout     string   `json:"stdout"`
	Stderr     string   `json:"stderr"`
	DurationMS int64    `json:"duration_ms"`
	TimedOut   bool     `json:"timed_out,omitempty"`
}

// runCommand is the highest-risk tool in the system, so it re-derives its
// decision from the command policy here on the agent rather than trusting the
// server's approval. An approved request is still refused if this machine's own
// policy forbids it.
func (e *Executor) runCommand(ctx context.Context, args json.RawMessage) (any, *protocol.Binary, *protocol.Error) {
	var a struct {
		Command   string `json:"command"`
		Directory string `json:"working_directory"`
		Timeout   int    `json:"timeout_seconds"`
	}
	if err := decodeRunArgs(args, &a); err != nil {
		return nil, nil, err
	}
	if len(e.commands.AllowedCommands()) == 0 {
		return nil, nil, protocol.Errorf(protocol.ErrPermissionDenied,
			"the terminal tool is disabled on this agent: no commands are allow-listed")
	}
	decision, policyErr := e.commands.Validate(a.Command, time.Duration(a.Timeout)*time.Second)
	if policyErr != nil {
		return nil, nil, policyErr
	}
	dir, pathErr := e.paths.Resolve(a.Directory, true)
	if pathErr != nil {
		return nil, nil, pathErr
	}
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return nil, nil, protocol.Errorf(protocol.ErrInvalidArgument,
			"working_directory %s is not a directory", a.Directory)
	}

	runCtx, cancel := context.WithTimeout(ctx, decision.Timeout)
	defer cancel()

	started := time.Now()
	stdout, stderr, code, toolErr := e.runProcess(runCtx, dir, decision.Argv)
	elapsed := time.Since(started)

	if toolErr != nil && toolErr.Code == protocol.ErrCommandTimeout {
		return &RunCommandResult{
				Success: false, Command: decision.Argv, Directory: dir, ExitCode: -1,
				Stdout: clean(stdout), Stderr: clean(stderr),
				DurationMS: elapsed.Milliseconds(), TimedOut: true,
			}, nil, protocol.Errorf(protocol.ErrCommandTimeout,
				"command exceeded %s", decision.Timeout)
	}
	if toolErr != nil {
		return nil, nil, toolErr
	}
	return &RunCommandResult{
		Success: code == 0, Command: decision.Argv, Directory: dir, ExitCode: code,
		Stdout: clean(stdout), Stderr: clean(stderr), DurationMS: elapsed.Milliseconds(),
	}, nil, nil
}

// decodeRunArgs accepts the documented field names and the aliases a model is
// most likely to reach for, so a small naming slip does not surface to the user
// as an unexplained failure.
func decodeRunArgs(args json.RawMessage, into *struct {
	Command   string `json:"command"`
	Directory string `json:"working_directory"`
	Timeout   int    `json:"timeout_seconds"`
}) *protocol.Error {
	var loose map[string]any
	if err := json.Unmarshal(args, &loose); err != nil {
		return protocol.Errorf(protocol.ErrInvalidArgument, "invalid arguments: %v", err)
	}
	for key, value := range loose {
		switch strings.ToLower(key) {
		case "command", "cmd":
			if s, ok := value.(string); ok {
				into.Command = s
			}
		case "working_directory", "cwd", "directory", "workdir":
			if s, ok := value.(string); ok {
				into.Directory = s
			}
		case "timeout_seconds", "timeout":
			if f, ok := value.(float64); ok {
				into.Timeout = int(f)
			}
		default:
			return protocol.Errorf(protocol.ErrInvalidArgument, "unknown argument %q", key)
		}
	}
	if strings.TrimSpace(into.Command) == "" {
		return protocol.Errorf(protocol.ErrInvalidArgument, "command is required")
	}
	if strings.TrimSpace(into.Directory) == "" {
		return protocol.Errorf(protocol.ErrInvalidArgument, "working_directory is required")
	}
	return nil
}
