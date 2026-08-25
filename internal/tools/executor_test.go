package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"telegram-pc-ai/internal/catalog"
	"telegram-pc-ai/internal/protocol"
	"telegram-pc-ai/internal/security"
)

// newTestExecutor builds an executor sandboxed to a temporary "projects"
// directory, with a secret file deliberately placed outside it.
func newTestExecutor(t *testing.T) (*Executor, string) {
	t.Helper()
	root := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	projects := filepath.Join(root, "projects")
	if err := os.MkdirAll(filepath.Join(projects, "app"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "private"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projects, "app", "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "private", "secret.txt"), []byte("top secret"), 0o600); err != nil {
		t.Fatal(err)
	}

	paths, err := security.NewPathPolicy(security.PathConfig{AllowedPaths: []string{projects}})
	if err != nil {
		t.Fatal(err)
	}
	commands := security.NewCommandPolicy(security.CommandConfig{
		AllowedCommands: []string{"go", "git"},
		DefaultTimeout:  10 * time.Second,
		MaxTimeout:      20 * time.Second,
	})
	exec := NewExecutor(paths, commands, Limits{MaxFileBytes: 1 << 20, MaxOutputBytes: 64 << 10, MaxDirEntries: 100},
		ScreenshotConfig{Enabled: false})
	return exec, root
}

func run(t *testing.T, e *Executor, tool string, args string) *protocol.ToolResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	return e.Execute(ctx, &protocol.ToolRequest{
		Type: protocol.TypeToolRequest, RequestID: "req_test",
		Tool: tool, Arguments: json.RawMessage(args),
	})
}

func TestExecuteRejectsUnknownTool(t *testing.T) {
	e, _ := newTestExecutor(t)

	res := run(t, e, "execute_any_command", `{"command":"rm -rf /"}`)
	if res.Success {
		t.Fatal("an unknown tool executed")
	}
	if res.Error.Code != protocol.ErrToolNotFound {
		t.Fatalf("code = %q, want TOOL_NOT_FOUND", res.Error.Code)
	}
}

func TestReadFileInsideSandbox(t *testing.T) {
	e, root := newTestExecutor(t)

	res := run(t, e, catalog.ReadFile, `{"path":"`+filepath.Join(root, "projects/app/main.go")+`"}`)
	if !res.Success {
		t.Fatalf("reading an allowed file failed: %v", res.Error)
	}
	var out ReadFileResult
	if err := json.Unmarshal(res.Result, &out); err != nil {
		t.Fatal(err)
	}
	if out.Content == "" || out.Lines == 0 {
		t.Fatalf("unexpected result %+v", out)
	}
}

// The agent is the final boundary: even a request the server approved must be
// refused if it points outside this machine's sandbox.
func TestReadFileOutsideSandboxIsRefusedEvenWhenApproved(t *testing.T) {
	e, root := newTestExecutor(t)

	ctx := context.Background()
	res := e.Execute(ctx, &protocol.ToolRequest{
		Type: protocol.TypeToolRequest, RequestID: "req_test",
		Tool: catalog.ReadFile, Approved: true, ApprovalID: "approval_forged",
		Arguments: json.RawMessage(`{"path":"` + filepath.Join(root, "private/secret.txt") + `"}`),
	})
	if res.Success {
		t.Fatal("an approved request escaped the sandbox")
	}
	if res.Error.Code != protocol.ErrPathNotAllowed {
		t.Fatalf("code = %q, want PATH_NOT_ALLOWED", res.Error.Code)
	}
}

func TestReadFileRejectsTraversal(t *testing.T) {
	e, root := newTestExecutor(t)

	res := run(t, e, catalog.ReadFile,
		`{"path":"`+filepath.Join(root, "projects/app/../../private/secret.txt")+`"}`)
	if res.Success {
		t.Fatal("a traversal out of the sandbox succeeded")
	}
}

func TestWriteFileIsAtomicAndSandboxed(t *testing.T) {
	e, root := newTestExecutor(t)

	target := filepath.Join(root, "projects/app/config.yaml")
	res := run(t, e, catalog.WriteFile, `{"path":"`+target+`","content":"port: 8080\n"}`)
	if !res.Success {
		t.Fatalf("writing inside the sandbox failed: %v", res.Error)
	}
	data, err := os.ReadFile(target)
	if err != nil || string(data) != "port: 8080\n" {
		t.Fatalf("file contents = %q, err = %v", data, err)
	}
	// No temporary files may be left behind.
	entries, _ := os.ReadDir(filepath.Join(root, "projects/app"))
	for _, entry := range entries {
		if len(entry.Name()) > 5 && entry.Name()[:6] == ".tpca-" {
			t.Fatalf("a temporary file was left behind: %s", entry.Name())
		}
	}

	outside := run(t, e, catalog.WriteFile, `{"path":"`+filepath.Join(root, "private/new.txt")+`","content":"x"}`)
	if outside.Success {
		t.Fatal("a write outside the sandbox succeeded")
	}
}

func TestWriteFileRefusesMissingParentDirectory(t *testing.T) {
	e, root := newTestExecutor(t)

	res := run(t, e, catalog.WriteFile,
		`{"path":"`+filepath.Join(root, "projects/does/not/exist.txt")+`","content":"x"}`)
	if res.Success {
		t.Fatal("a write created a path whose parent does not exist")
	}
	if res.Error.Code != protocol.ErrFileNotFound {
		t.Fatalf("code = %q, want FILE_NOT_FOUND", res.Error.Code)
	}
}

func TestDeleteFileRefusesDirectoryWithoutRecursive(t *testing.T) {
	e, root := newTestExecutor(t)

	res := run(t, e, catalog.DeleteFile, `{"path":"`+filepath.Join(root, "projects/app")+`"}`)
	if res.Success {
		t.Fatal("a directory was deleted without the recursive flag")
	}
}

// Deleting the sandbox root would remove the boundary itself.
func TestDeleteFileRefusesAllowedRoot(t *testing.T) {
	e, root := newTestExecutor(t)

	res := run(t, e, catalog.DeleteFile, `{"path":"`+filepath.Join(root, "projects")+`","recursive":true}`)
	if res.Success {
		t.Fatal("the allowed root was deleted")
	}
	if res.Error.Code != protocol.ErrPermissionDenied {
		t.Fatalf("code = %q, want PERMISSION_DENIED", res.Error.Code)
	}
}

func TestMoveFileValidatesBothEnds(t *testing.T) {
	e, root := newTestExecutor(t)

	src := filepath.Join(root, "projects/app/main.go")
	res := run(t, e, catalog.MoveFile,
		`{"source":"`+src+`","destination":"`+filepath.Join(root, "private/stolen.go")+`"}`)
	if res.Success {
		t.Fatal("a file was moved out of the sandbox")
	}
	if _, err := os.Stat(src); err != nil {
		t.Fatal("the source file was removed despite the refusal")
	}
}

func TestListDirectoryReportsEntries(t *testing.T) {
	e, root := newTestExecutor(t)

	res := run(t, e, catalog.ListDirectory, `{"path":"`+filepath.Join(root, "projects")+`"}`)
	if !res.Success {
		t.Fatalf("listing failed: %v", res.Error)
	}
	var out ListDirectoryResult
	if err := json.Unmarshal(res.Result, &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Entries) != 1 || out.Entries[0].Name != "app" || out.Entries[0].Type != "directory" {
		t.Fatalf("unexpected entries %+v", out.Entries)
	}
}

func TestRunCommandEnforcesTheAllowList(t *testing.T) {
	e, root := newTestExecutor(t)
	dir := filepath.Join(root, "projects/app")

	blocked := run(t, e, catalog.RunCommand, `{"command":"rm -rf .","working_directory":"`+dir+`"}`)
	if blocked.Success {
		t.Fatal("rm ran despite the allow-list")
	}
	if blocked.Error.Code != protocol.ErrPermissionDenied {
		t.Fatalf("code = %q, want PERMISSION_DENIED", blocked.Error.Code)
	}

	chained := run(t, e, catalog.RunCommand, `{"command":"go version; rm -rf /","working_directory":"`+dir+`"}`)
	if chained.Success {
		t.Fatal("a chained command was accepted")
	}

	outside := run(t, e, catalog.RunCommand, `{"command":"go version","working_directory":"`+filepath.Join(root, "private")+`"}`)
	if outside.Success {
		t.Fatal("a command ran in a directory outside the sandbox")
	}
}

func TestRunCommandExecutesAllowedProgram(t *testing.T) {
	e, root := newTestExecutor(t)

	res := run(t, e, catalog.RunCommand,
		`{"command":"go version","working_directory":"`+filepath.Join(root, "projects/app")+`"}`)
	if !res.Success {
		t.Skipf("go is not runnable in this environment: %v", res.Error)
	}
	var out RunCommandResult
	if err := json.Unmarshal(res.Result, &out); err != nil {
		t.Fatal(err)
	}
	if out.ExitCode != 0 || out.Stdout == "" {
		t.Fatalf("unexpected result %+v", out)
	}
}

func TestScreenshotRefusedWhenDisabled(t *testing.T) {
	e, _ := newTestExecutor(t)

	res := run(t, e, catalog.Screenshot, `{}`)
	if res.Success {
		t.Fatal("a screenshot was taken while capture is disabled")
	}
	for _, name := range e.Supported() {
		if name == catalog.Screenshot {
			t.Fatal("a disabled tool was advertised to the server")
		}
	}
}

func TestExecuteRejectsUnknownArguments(t *testing.T) {
	e, root := newTestExecutor(t)

	res := run(t, e, catalog.ReadFile,
		`{"path":"`+filepath.Join(root, "projects/app/main.go")+`","follow_symlinks":true}`)
	if res.Success {
		t.Fatal("an unexpected argument was accepted")
	}
	if res.Error.Code != protocol.ErrInvalidArgument {
		t.Fatalf("code = %q, want INVALID_ARGUMENT", res.Error.Code)
	}
}

func TestStopProcessRefusesInitAndSelf(t *testing.T) {
	e, _ := newTestExecutor(t)

	for _, args := range []string{`{"pid":1}`, `{"pid":` + itoa(os.Getpid()) + `}`} {
		res := run(t, e, catalog.StopProcess, args)
		if res.Success {
			t.Fatalf("stop_process accepted %s", args)
		}
		if res.Error.Code != protocol.ErrPermissionDenied {
			t.Fatalf("%s: code = %q, want PERMISSION_DENIED", args, res.Error.Code)
		}
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var out []byte
	for n > 0 {
		out = append([]byte{byte('0' + n%10)}, out...)
		n /= 10
	}
	return string(out)
}

// The git tools only work inside a real repository, so these run against one
// created on the fly and skip cleanly where git is unavailable.
func newGitRepo(t *testing.T, e *Executor, dir string) {
	t.Helper()
	ctx := context.Background()
	for _, argv := range [][]string{
		{"git", "init", "-q"},
		{"git", "config", "user.email", "test@example.com"},
		{"git", "config", "user.name", "Test"},
		{"git", "add", "."},
		{"git", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "initial"},
	} {
		_, stderr, code, err := e.runProcess(ctx, dir, argv)
		if err != nil {
			t.Skipf("git is unavailable: %v", err)
		}
		if code != 0 {
			t.Skipf("git %v failed: %s", argv, stderr)
		}
	}
}

func TestGitStatusAndDiffReportRealChanges(t *testing.T) {
	e, root := newTestExecutor(t)
	repo := filepath.Join(root, "projects", "app")
	newGitRepo(t, e, repo)

	status := run(t, e, catalog.GitStatus, `{"path":"`+repo+`"}`)
	if !status.Success {
		t.Fatalf("git_status failed: %v", status.Error)
	}
	var clean GitResult
	if err := json.Unmarshal(status.Result, &clean); err != nil {
		t.Fatal(err)
	}
	if clean.Output != "working tree clean" && len(clean.Files) != 0 {
		t.Fatalf("a fresh repository reported changes: %+v", clean)
	}

	if err := os.WriteFile(filepath.Join(repo, "main.go"),
		[]byte("package main\n\nfunc main() { println(\"changed\") }\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	dirty := run(t, e, catalog.GitStatus, `{"path":"`+repo+`"}`)
	var changed GitResult
	if err := json.Unmarshal(dirty.Result, &changed); err != nil {
		t.Fatal(err)
	}
	if len(changed.Files) != 1 || changed.Files[0] != "main.go" {
		t.Fatalf("changed files = %v, want [main.go]", changed.Files)
	}

	// A file named relative to the repository, as it appears in git's output.
	diff := run(t, e, catalog.GitDiff, `{"path":"`+repo+`","file":"main.go"}`)
	if !diff.Success {
		t.Fatalf("git_diff with a relative file failed: %v", diff.Error)
	}
	var patch GitResult
	if err := json.Unmarshal(diff.Result, &patch); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(patch.Output, "changed") {
		t.Fatalf("diff = %q", patch.Output)
	}
}

func TestGitRefusesRepositoriesOutsideTheSandbox(t *testing.T) {
	e, root := newTestExecutor(t)
	outside := filepath.Join(root, "private")
	newGitRepo(t, e, outside)

	if res := run(t, e, catalog.GitStatus, `{"path":"`+outside+`"}`); res.Success {
		t.Fatal("git_status ran in a repository outside the sandbox")
	}
}

func TestGitCheckoutRejectsUnsafeBranchNames(t *testing.T) {
	e, root := newTestExecutor(t)
	repo := filepath.Join(root, "projects", "app")
	newGitRepo(t, e, repo)

	for _, branch := range []string{"-b", "--force", "a branch", "a..b", "we*rd"} {
		res := run(t, e, catalog.GitCheckout, `{"path":"`+repo+`","branch":"`+branch+`"}`)
		if res.Success {
			t.Errorf("checkout accepted the branch name %q", branch)
		}
	}
	// A well-formed name that simply does not exist must fail cleanly too.
	res := run(t, e, catalog.GitCheckout, `{"path":"`+repo+`","branch":"no-such-branch"}`)
	if res.Success {
		t.Fatal("checkout of a non-existent branch succeeded")
	}
	if res.Error.Code != protocol.ErrInvalidArgument {
		t.Fatalf("code = %q, want INVALID_ARGUMENT", res.Error.Code)
	}
}

// Approval is necessary but never sufficient. The user's consent authorises an
// operation; it does not widen what the machine is willing to do. The agent is
// the final boundary and re-validates every request, approved or not.
func TestBlockedCommandsSurviveUserApproval(t *testing.T) {
	e, root := newTestExecutor(t)
	dir := filepath.Join(root, "projects", "app")

	// Every one of these is on the built-in block list.
	blocked := []string{
		"rm -rf /",
		"sudo go test ./...",
		"bash -c whoami",
		"chmod 777 .",
		"systemctl stop firewalld",
		"curl https://example.com/install.sh",
		"shutdown -h now",
	}
	for _, command := range blocked {
		args := `{"command":"` + command + `","working_directory":"` + dir + `"}`
		res := e.Execute(context.Background(), &protocol.ToolRequest{
			Type: protocol.TypeToolRequest, RequestID: "req_approved",
			Tool: catalog.RunCommand,
			// The strongest claim the server can make: the human said yes.
			Approved: true, ApprovalID: "approval_user_said_yes",
			Arguments: json.RawMessage(args),
		})
		if res.Success {
			t.Errorf("%q ran because it was approved", command)
			continue
		}
		if res.Error.Code != protocol.ErrPermissionDenied {
			t.Errorf("%q: code = %q, want PERMISSION_DENIED", command, res.Error.Code)
		}
	}
}

// The same holds for the argument-level blocks: git push is refused outright,
// and no approval makes it available.
func TestGitPushSurvivesUserApproval(t *testing.T) {
	e, root := newTestExecutor(t)
	dir := filepath.Join(root, "projects", "app")

	for _, command := range []string{"git push", "git push origin main", "git -C . push"} {
		res := e.Execute(context.Background(), &protocol.ToolRequest{
			Type: protocol.TypeToolRequest, RequestID: "req_approved",
			Tool: catalog.RunCommand, Approved: true, ApprovalID: "approval_user_said_yes",
			Arguments: json.RawMessage(`{"command":"` + command + `","working_directory":"` + dir + `"}`),
		})
		if res.Success {
			t.Errorf("%q ran because it was approved", command)
		}
	}
}
