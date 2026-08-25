// Package security implements the enforcement layers that sit between the AI
// and the machine: who may talk to the bot, which paths and commands are
// reachable, which operations need a human, and when approvals expire.
package security

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"telegram-pc-ai/internal/protocol"
)

// DefaultDenyPatterns are matched case-insensitively against every component of
// a resolved path. They exist so that a mistakenly broad allowed_paths entry
// still cannot hand the AI credentials (specification section 35).
var DefaultDenyPatterns = []string{
	".ssh",
	".gnupg",
	".aws",
	".azure",
	".kube",
	".netrc",
	".npmrc",
	".pypirc",
	".git-credentials",
	".password-store",
	".env",
	".env.*",
	"*.env",
	"id_rsa",
	"id_dsa",
	"id_ecdsa",
	"id_ed25519",
	"*.pem",
	"*.key",
	"*.p12",
	"*.pfx",
	"*.jks",
	"*.keystore",
	"*.kdbx",
	"*.ppk",
	"credentials",
	"credentials.json",
	"service-account*.json",
	"secrets.*",
	"shadow",
	"gshadow",
	"cookies.sqlite",
	"Cookies",
	"Login Data",
	"key4.db",
	"logins.json",
}

// PathPolicy decides whether a filesystem path may be touched at all.
//
// Every decision is made on the *resolved* path: symlinks are followed and
// "../" is collapsed first, so a request for
// /home/x/projects/app/../../.ssh/id_rsa is judged as /home/x/.ssh/id_rsa.
type PathPolicy struct {
	allowed      []string
	denied       []string
	denyPatterns []string
	home         string
}

// PathConfig is the raw, user-supplied configuration.
type PathConfig struct {
	AllowedPaths []string
	DeniedPaths  []string
	// DenyPatterns replaces the defaults when non-empty; ExtraDenyPatterns is
	// always appended.
	DenyPatterns      []string
	ExtraDenyPatterns []string
}

// NewPathPolicy builds a policy. Allowed and denied roots are themselves
// resolved at construction time so that a symlinked allow-root cannot be used
// to smuggle a path past the prefix check later.
func NewPathPolicy(cfg PathConfig) (*PathPolicy, error) {
	home, _ := os.UserHomeDir()
	p := &PathPolicy{home: home}

	if len(cfg.AllowedPaths) == 0 {
		return nil, errors.New("filesystem.allowed_paths is empty: refusing to start with unrestricted filesystem access")
	}
	for _, raw := range cfg.AllowedPaths {
		abs, err := p.absolute(raw)
		if err != nil {
			return nil, fmt.Errorf("allowed path %q: %w", raw, err)
		}
		if resolved, err := filepath.EvalSymlinks(abs); err == nil {
			abs = resolved
		}
		p.allowed = append(p.allowed, filepath.Clean(abs))
	}
	for _, raw := range cfg.DeniedPaths {
		abs, err := p.absolute(raw)
		if err != nil {
			return nil, fmt.Errorf("denied path %q: %w", raw, err)
		}
		if resolved, err := filepath.EvalSymlinks(abs); err == nil {
			abs = resolved
		}
		p.denied = append(p.denied, filepath.Clean(abs))
	}

	p.denyPatterns = append([]string{}, DefaultDenyPatterns...)
	if len(cfg.DenyPatterns) > 0 {
		p.denyPatterns = append([]string{}, cfg.DenyPatterns...)
	}
	p.denyPatterns = append(p.denyPatterns, cfg.ExtraDenyPatterns...)
	return p, nil
}

// AllowedRoots exposes the configured roots for display in /help.
func (p *PathPolicy) AllowedRoots() []string { return append([]string{}, p.allowed...) }

// absolute expands "~", makes the path absolute and lexically cleans it. It
// does not touch the filesystem.
func (p *PathPolicy) absolute(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errors.New("empty path")
	}
	if strings.ContainsRune(s, 0) {
		return "", errors.New("path contains a NUL byte")
	}
	if s == "~" {
		s = p.home
	} else if strings.HasPrefix(s, "~/") {
		if p.home == "" {
			return "", errors.New("cannot expand ~: home directory is unknown")
		}
		s = filepath.Join(p.home, s[2:])
	}
	if !filepath.IsAbs(s) {
		// Relative paths are rejected rather than resolved against the process
		// working directory: the AI has no reliable notion of "current
		// directory", and guessing one would silently widen the surface.
		return "", fmt.Errorf("path must be absolute, got %q", s)
	}
	return filepath.Clean(s), nil
}

// Resolve validates a requested path and returns the canonical path that the
// caller must use for the actual operation.
//
// mustExist=false is used for write and move destinations: the leaf may not
// exist yet, but every existing ancestor is still resolved and checked.
func (p *PathPolicy) Resolve(raw string, mustExist bool) (string, *protocol.Error) {
	abs, err := p.absolute(raw)
	if err != nil {
		return "", protocol.Errorf(protocol.ErrInvalidArgument, "%s", err.Error())
	}

	resolved, err := resolveExisting(abs)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", protocol.Errorf(protocol.ErrFileNotFound, "no such file or directory: %s", raw)
		}
		return "", protocol.Errorf(protocol.ErrInternal, "cannot resolve path: %v", err)
	}

	if mustExist {
		if _, statErr := os.Lstat(resolved); statErr != nil {
			// Report the resolution failure only after the allow-list check
			// below, so a probe outside the sandbox cannot be used to discover
			// whether a file exists.
			if decision := p.check(resolved); decision != nil {
				return "", decision
			}
			return "", protocol.Errorf(protocol.ErrFileNotFound, "no such file or directory: %s", raw)
		}
	}

	if decision := p.check(resolved); decision != nil {
		return "", decision
	}
	return resolved, nil
}

// check applies the allow-list, the deny-list and the sensitive-name patterns
// to an already-resolved absolute path.
func (p *PathPolicy) check(resolved string) *protocol.Error {
	inAllowed := false
	for _, root := range p.allowed {
		if within(root, resolved) {
			inAllowed = true
			break
		}
	}
	if !inAllowed {
		return protocol.Errorf(protocol.ErrPathNotAllowed,
			"path is outside the allowed directories")
	}
	for _, root := range p.denied {
		if within(root, resolved) {
			return protocol.Errorf(protocol.ErrPermissionDenied,
				"path is inside a denied directory")
		}
	}
	if name, ok := p.matchSensitive(resolved); ok {
		return protocol.Errorf(protocol.ErrPermissionDenied,
			"sensitive file access is blocked (%s)", name)
	}
	return nil
}

// matchSensitive reports whether any component of the path looks like a
// credential store. Matching every component, not just the base name, stops
// reads of files *inside* a sensitive directory such as ~/.ssh/config.
func (p *PathPolicy) matchSensitive(resolved string) (string, bool) {
	parts := strings.Split(filepath.ToSlash(resolved), "/")
	for _, part := range parts {
		if part == "" {
			continue
		}
		lower := strings.ToLower(part)
		for _, pattern := range p.denyPatterns {
			if ok, _ := filepath.Match(strings.ToLower(pattern), lower); ok {
				return part, true
			}
		}
	}
	return "", false
}

// within reports whether target is base or lives underneath it. The separator
// check is what stops "/home/x/projects-evil" from matching the allowed root
// "/home/x/projects".
func within(base, target string) bool {
	base = filepath.Clean(base)
	target = filepath.Clean(target)
	if base == target {
		return true
	}
	if base == string(filepath.Separator) {
		return strings.HasPrefix(target, base)
	}
	return strings.HasPrefix(target, base+string(filepath.Separator))
}

// resolveExisting fully resolves symlinks for the deepest existing ancestor of
// path and re-appends the missing components. This lets a not-yet-created file
// be validated without ever trusting an unresolved parent.
func resolveExisting(path string) (string, error) {
	var missing []string
	cur := path
	for {
		resolved, err := filepath.EvalSymlinks(cur)
		if err == nil {
			for i := len(missing) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, missing[i])
			}
			return filepath.Clean(resolved), nil
		}
		if !errors.Is(err, fs.ErrNotExist) && !isNotDir(err) {
			return "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			// Reached the root without finding anything that exists.
			return filepath.Clean(path), nil
		}
		missing = append(missing, filepath.Base(cur))
		cur = parent
	}
}

func isNotDir(err error) bool {
	var perr *os.PathError
	if errors.As(err, &perr) {
		return strings.Contains(strings.ToLower(perr.Err.Error()), "not a directory")
	}
	return false
}
