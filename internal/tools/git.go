package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"telegram-pc-ai/internal/protocol"
)

// maxDiffChars bounds a diff before it is handed back. A large refactor can
// produce megabytes of patch, which is useless to the model and to Telegram.
const maxDiffChars = 60000

// GitResult is the shared payload shape of the read-only git tools.
type GitResult struct {
	Success   bool     `json:"success"`
	Path      string   `json:"path"`
	Branch    string   `json:"branch,omitempty"`
	Output    string   `json:"output"`
	Files     []string `json:"files,omitempty"`
	Truncated bool     `json:"truncated,omitempty"`
	ExitCode  int      `json:"exit_code"`
}

// repoRoot validates the path and confirms it is inside a git repository.
func (e *Executor) repoRoot(ctx context.Context, path string) (string, *protocol.Error) {
	resolved, pathErr := e.paths.Resolve(path, true)
	if pathErr != nil {
		return "", pathErr
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", protocol.Errorf(protocol.ErrFileNotFound, "cannot stat %s", path)
	}
	dir := resolved
	if !info.IsDir() {
		dir = filepath.Dir(resolved)
	}
	stdout, _, code, toolErr := e.runProcess(ctx, dir, []string{"git", "rev-parse", "--show-toplevel"})
	if toolErr != nil {
		return "", toolErr
	}
	if code != 0 {
		return "", protocol.Errorf(protocol.ErrInvalidArgument, "%s is not inside a git repository", path)
	}
	root := clean(stdout)
	// The repository root is re-checked against the sandbox: a repo may be
	// reachable from an allowed subdirectory while its root is not.
	if _, pathErr := e.paths.Resolve(root, true); pathErr != nil {
		return "", pathErr
	}
	return root, nil
}

// currentBranch returns the checked-out branch, or "" when detached.
func (e *Executor) currentBranch(ctx context.Context, root string) string {
	stdout, _, code, err := e.runProcess(ctx, root, []string{"git", "rev-parse", "--abbrev-ref", "HEAD"})
	if err != nil || code != 0 {
		return ""
	}
	return clean(stdout)
}

// git validates the repository and runs a fixed git argv inside it. The
// argument vector is assembled here, never taken from the model.
func (e *Executor) git(ctx context.Context, path string, argv []string) (*GitResult, *protocol.Error) {
	root, pathErr := e.repoRoot(ctx, path)
	if pathErr != nil {
		return nil, pathErr
	}
	return e.gitIn(ctx, root, argv)
}

// gitIn runs git in an already-validated repository root.
func (e *Executor) gitIn(ctx context.Context, root string, argv []string) (*GitResult, *protocol.Error) {
	stdout, stderr, code, toolErr := e.runProcess(ctx, root, append([]string{"git"}, argv...))
	if toolErr != nil {
		return nil, toolErr
	}
	output := clean(stdout)
	if code != 0 {
		output = strings.TrimSpace(output + "\n" + clean(stderr))
	}
	truncated := false
	if len(output) > maxDiffChars {
		output = output[:maxDiffChars]
		truncated = true
	}
	return &GitResult{
		Success: code == 0, Path: root, Branch: e.currentBranch(ctx, root),
		Output: output, Truncated: truncated, ExitCode: code,
	}, nil
}

type gitPathArgs struct {
	Path string `json:"path"`
}

func (e *Executor) gitStatus(ctx context.Context, args json.RawMessage) (any, *protocol.Binary, *protocol.Error) {
	var a gitPathArgs
	if err := decode(args, &a); err != nil {
		return nil, nil, err
	}
	res, toolErr := e.git(ctx, a.Path, []string{"status", "--short", "--branch"})
	if toolErr != nil {
		return nil, nil, toolErr
	}
	for _, line := range strings.Split(res.Output, "\n") {
		if len(line) > 3 && !strings.HasPrefix(line, "##") {
			res.Files = append(res.Files, strings.TrimSpace(line[2:]))
		}
	}
	if res.Output == "" {
		res.Output = "working tree clean"
	}
	return res, nil, nil
}

func (e *Executor) gitDiff(ctx context.Context, args json.RawMessage) (any, *protocol.Binary, *protocol.Error) {
	var a struct {
		Path   string `json:"path"`
		Staged bool   `json:"staged"`
		File   string `json:"file"`
	}
	if err := decode(args, &a); err != nil {
		return nil, nil, err
	}
	root, pathErr := e.repoRoot(ctx, a.Path)
	if pathErr != nil {
		return nil, nil, pathErr
	}

	argv := []string{"diff", "--no-color"}
	if a.Staged {
		argv = append(argv, "--staged")
	}
	if a.File != "" {
		// A file is commonly named relative to the repository, which is how it
		// appears in git's own output, so resolve it that way before checking
		// it against the sandbox.
		target := a.File
		if !filepath.IsAbs(target) {
			target = filepath.Join(root, target)
		}
		resolved, pathErr := e.paths.Resolve(target, false)
		if pathErr != nil {
			return nil, nil, pathErr
		}
		// "--" stops git reading a name that begins with a dash as a flag,
		// which is the one place a caller-supplied string reaches argv.
		argv = append(argv, "--", resolved)
	}
	res, toolErr := e.gitIn(ctx, root, argv)
	if toolErr != nil {
		return nil, nil, toolErr
	}
	if res.Output == "" {
		res.Output = "no changes"
	}
	return res, nil, nil
}

func (e *Executor) gitLog(ctx context.Context, args json.RawMessage) (any, *protocol.Binary, *protocol.Error) {
	var a struct {
		Path  string `json:"path"`
		Limit int    `json:"limit"`
	}
	if err := decode(args, &a); err != nil {
		return nil, nil, err
	}
	limit := a.Limit
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	res, toolErr := e.git(ctx, a.Path, []string{
		"log", "--no-color", "-n", strconv.Itoa(limit), "--pretty=format:%h %ad %an: %s", "--date=short",
	})
	if toolErr != nil {
		return nil, nil, toolErr
	}
	return res, nil, nil
}

func (e *Executor) gitBranch(ctx context.Context, args json.RawMessage) (any, *protocol.Binary, *protocol.Error) {
	var a gitPathArgs
	if err := decode(args, &a); err != nil {
		return nil, nil, err
	}
	res, toolErr := e.git(ctx, a.Path, []string{"branch", "--no-color", "--list"})
	if toolErr != nil {
		return nil, nil, toolErr
	}
	for _, line := range strings.Split(res.Output, "\n") {
		name := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "*"))
		if name != "" {
			res.Files = append(res.Files, name)
		}
	}
	return res, nil, nil
}

func (e *Executor) gitCheckout(ctx context.Context, args json.RawMessage) (any, *protocol.Binary, *protocol.Error) {
	var a struct {
		Path   string `json:"path"`
		Branch string `json:"branch"`
	}
	if err := decode(args, &a); err != nil {
		return nil, nil, err
	}
	if err := validateRef(a.Branch); err != nil {
		return nil, nil, err
	}
	// Only branches that already exist may be checked out. Verifying first
	// means a crafted name can never be interpreted as an option such as "-b",
	// and it produces a clear error instead of a detached HEAD.
	check, toolErr := e.git(ctx, a.Path, []string{"rev-parse", "--verify", "--quiet", "refs/heads/" + a.Branch})
	if toolErr != nil {
		return nil, nil, toolErr
	}
	if !check.Success {
		return nil, nil, protocol.Errorf(protocol.ErrInvalidArgument,
			"branch %q does not exist locally", a.Branch)
	}

	out, toolErr := e.git(ctx, a.Path, []string{"checkout", a.Branch})
	if toolErr != nil {
		return nil, nil, toolErr
	}
	if !out.Success {
		return out, nil, protocol.Errorf(protocol.ErrExecutionFailed, "git checkout failed: %s", out.Output)
	}
	return out, nil, nil
}

func (e *Executor) gitPull(ctx context.Context, args json.RawMessage) (any, *protocol.Binary, *protocol.Error) {
	var a gitPathArgs
	if err := decode(args, &a); err != nil {
		return nil, nil, err
	}
	// --ff-only keeps a pull from silently creating a merge commit or leaving
	// the repository in a conflicted state that nobody asked for.
	res, toolErr := e.git(ctx, a.Path, []string{"pull", "--ff-only"})
	if toolErr != nil {
		return nil, nil, toolErr
	}
	if !res.Success {
		return res, nil, protocol.Errorf(protocol.ErrExecutionFailed, "git pull failed: %s", res.Output)
	}
	return res, nil, nil
}

// validateRef rejects branch names that could be read as options or paths.
func validateRef(ref string) *protocol.Error {
	if ref == "" {
		return protocol.Errorf(protocol.ErrInvalidArgument, "branch is required")
	}
	if strings.HasPrefix(ref, "-") {
		return protocol.Errorf(protocol.ErrInvalidArgument, "branch name may not start with '-'")
	}
	if strings.ContainsAny(ref, " \t\n\r~^:?*[\\") || strings.Contains(ref, "..") {
		return protocol.Errorf(protocol.ErrInvalidArgument, "branch name contains invalid characters")
	}
	if len(ref) > 255 {
		return protocol.Errorf(protocol.ErrInvalidArgument, "branch name is too long")
	}
	return nil
}
