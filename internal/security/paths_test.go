package security

import (
	"os"
	"path/filepath"
	"testing"

	"telegram-pc-ai/internal/protocol"
)

// newTestPolicy builds a sandbox rooted at a temporary directory laid out like
// a small home directory:
//
//	root/projects        allowed
//	root/documents       allowed
//	root/.ssh/id_rsa     outside the allow-list and on the deny-list
//	root/secrets/api.key outside the allow-list
func newTestPolicy(t *testing.T) (*PathPolicy, string) {
	t.Helper()
	root := t.TempDir()
	// The temp directory itself may be a symlink (/tmp -> /private/tmp on some
	// systems), so resolve it before using it in expectations.
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	for _, dir := range []string{"projects/app", "documents", ".ssh", "secrets"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, file := range []string{"projects/app/main.go", ".ssh/id_rsa", "secrets/api.key", "projects/.env"} {
		if err := os.WriteFile(filepath.Join(root, file), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	policy, err := NewPathPolicy(PathConfig{
		AllowedPaths: []string{filepath.Join(root, "projects"), filepath.Join(root, "documents")},
		DeniedPaths:  []string{filepath.Join(root, ".ssh")},
	})
	if err != nil {
		t.Fatal(err)
	}
	return policy, root
}

func TestResolveAllowsPathsInsideSandbox(t *testing.T) {
	policy, root := newTestPolicy(t)

	got, err := policy.Resolve(filepath.Join(root, "projects/app/main.go"), true)
	if err != nil {
		t.Fatalf("expected the file to be readable, got %v", err)
	}
	if want := filepath.Join(root, "projects/app/main.go"); got != want {
		t.Fatalf("resolved to %q, want %q", got, want)
	}
}

// The example from specification section 13: a traversal that lands on a
// private key must be judged by where it points, not by how it is spelled.
func TestResolveRejectsDotDotTraversal(t *testing.T) {
	policy, root := newTestPolicy(t)

	_, err := policy.Resolve(filepath.Join(root, "projects/app/../../.ssh/id_rsa"), true)
	if err == nil {
		t.Fatal("traversal to the private key was allowed")
	}
	if err.Code != protocol.ErrPathNotAllowed && err.Code != protocol.ErrPermissionDenied {
		t.Fatalf("unexpected error code %q", err.Code)
	}
}

func TestResolveRejectsSymlinkEscape(t *testing.T) {
	policy, root := newTestPolicy(t)

	link := filepath.Join(root, "projects", "escape")
	if err := os.Symlink(filepath.Join(root, ".ssh"), link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if _, err := policy.Resolve(filepath.Join(link, "id_rsa"), true); err == nil {
		t.Fatal("a symlink out of the sandbox was followed")
	}
}

func TestResolveRejectsSymlinkedParentDirectory(t *testing.T) {
	policy, root := newTestPolicy(t)

	// A symlink partway up the path must be resolved too, not just the leaf.
	link := filepath.Join(root, "projects", "up")
	if err := os.Symlink(root, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if _, err := policy.Resolve(filepath.Join(link, "secrets", "api.key"), true); err == nil {
		t.Fatal("a symlinked parent directory was used to escape the sandbox")
	}
}

func TestResolveRejectsPathsOutsideAllowList(t *testing.T) {
	policy, root := newTestPolicy(t)

	for _, path := range []string{
		filepath.Join(root, "secrets/api.key"),
		"/etc/passwd",
		root,
	} {
		if _, err := policy.Resolve(path, true); err == nil {
			t.Fatalf("%s was allowed but is outside the sandbox", path)
		}
	}
}

// A sibling directory whose name merely starts with an allowed root must not
// match: "/root/projects-evil" is not inside "/root/projects".
func TestResolveRejectsPrefixSiblings(t *testing.T) {
	policy, root := newTestPolicy(t)

	sibling := filepath.Join(root, "projects-evil")
	if err := os.MkdirAll(sibling, 0o755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(sibling, "notes.txt")
	if err := os.WriteFile(target, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := policy.Resolve(target, true); err == nil {
		t.Fatal("a sibling directory sharing the allowed root's prefix was allowed")
	}
}

// Sensitive names are refused even when they sit inside an allowed directory.
func TestResolveRejectsSensitiveFilesInsideSandbox(t *testing.T) {
	policy, root := newTestPolicy(t)

	cases := []string{"projects/.env", "projects/app/id_rsa", "projects/app/server.pem", "projects/app/credentials.json"}
	for _, rel := range cases {
		full := filepath.Join(root, rel)
		_, err := policy.Resolve(full, false)
		if err == nil {
			t.Fatalf("%s was allowed but matches a sensitive pattern", rel)
		}
		if err.Code != protocol.ErrPermissionDenied {
			t.Fatalf("%s: got code %q, want PERMISSION_DENIED", rel, err.Code)
		}
	}
}

func TestResolveRejectsRelativeAndMalformedPaths(t *testing.T) {
	policy, _ := newTestPolicy(t)

	for _, path := range []string{"", "projects/app", "./main.go", "../etc/passwd", "a\x00b"} {
		if _, err := policy.Resolve(path, false); err == nil {
			t.Fatalf("%q was accepted", path)
		}
	}
}

// A file that does not exist yet is still judged by where it would land, which
// is what makes write_file safe to validate before creating anything.
func TestResolveAllowsMissingLeafForWrites(t *testing.T) {
	policy, root := newTestPolicy(t)

	target := filepath.Join(root, "projects/app/new-file.txt")
	got, err := policy.Resolve(target, false)
	if err != nil {
		t.Fatalf("a new file inside the sandbox was rejected: %v", err)
	}
	if got != target {
		t.Fatalf("resolved to %q, want %q", got, target)
	}
	if _, err := policy.Resolve(filepath.Join(root, "secrets/new-file.txt"), false); err == nil {
		t.Fatal("a new file outside the sandbox was allowed")
	}
}

func TestResolveReportsMissingFile(t *testing.T) {
	policy, root := newTestPolicy(t)

	_, err := policy.Resolve(filepath.Join(root, "projects/app/absent.go"), true)
	if err == nil || err.Code != protocol.ErrFileNotFound {
		t.Fatalf("got %v, want FILE_NOT_FOUND", err)
	}
}

func TestNewPathPolicyRefusesEmptyAllowList(t *testing.T) {
	if _, err := NewPathPolicy(PathConfig{}); err == nil {
		t.Fatal("a policy with no allowed paths was accepted")
	}
}

func TestWithinRespectsPathBoundaries(t *testing.T) {
	cases := []struct {
		base, target string
		want         bool
	}{
		{"/a/b", "/a/b", true},
		{"/a/b", "/a/b/c", true},
		{"/a/b", "/a/bc", false},
		{"/a/b", "/a", false},
		{"/", "/anything", true},
	}
	for _, tc := range cases {
		if got := within(tc.base, tc.target); got != tc.want {
			t.Errorf("within(%q, %q) = %v, want %v", tc.base, tc.target, got, tc.want)
		}
	}
}
