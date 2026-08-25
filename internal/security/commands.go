package security

import (
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"telegram-pc-ai/internal/catalog"
	"telegram-pc-ai/internal/protocol"
)

// Limits on the command line itself, to keep a malformed or adversarial model
// response from turning into a huge argv.
const (
	maxCommandLength = 4000
	maxCommandArgs   = 128
)

// DefaultAllowedCommands is the starting allow-list from the specification.
var DefaultAllowedCommands = []string{
	"go", "npm", "pnpm", "yarn", "bun", "git", "docker", "docker-compose",
	"make", "pytest", "cargo", "node", "python3", "gradle", "mvn", "mkdir",
}

// DefaultBlockedCommands can never be run, even if an operator adds them to the
// allow-list by mistake. The block-list wins.
var DefaultBlockedCommands = []string{
	"rm", "rmdir", "shutdown", "reboot", "halt", "poweroff", "init",
	"mkfs", "mkfs.ext4", "mkfs.xfs", "fdisk", "parted", "dd",
	"passwd", "chpasswd", "useradd", "usermod", "userdel", "visudo", "sudo", "su", "doas",
	"chmod", "chown", "chgrp", "setfacl",
	"iptables", "ip6tables", "nft", "ufw", "firewall-cmd",
	"systemctl", "service", "launchctl",
	"sh", "bash", "zsh", "fish", "dash", "ksh", "csh", "env", "eval", "exec", "xargs",
	"curl", "wget", "nc", "ncat", "netcat", "telnet", "ssh", "scp", "sftp", "rsync",
	"crontab", "at", "kill", "killall", "pkill",
	"mount", "umount", "swapoff", "sysctl", "modprobe", "insmod",
	"gpg", "openssl", "keytool", "security",
	"history", "printenv",
}

// blockedSubcommands are argument prefixes that are refused outright. Pushing
// to a remote is the headline case: the specification forbids it entirely in
// this version, and no approval prompt can enable it.
var blockedSubcommands = [][]string{
	{"git", "push"},
	{"git", "remote", "add"},
	{"git", "remote", "set-url"},
	{"git", "config", "--global"},
	{"git", "config", "--system"},
	{"git", "credential"},
	{"git", "filter-branch"},
	{"npm", "publish"},
	{"pnpm", "publish"},
	{"yarn", "publish"},
	{"bun", "publish"},
	{"cargo", "publish"},
	{"cargo", "login"},
	{"npm", "login"},
	{"npm", "token"},
	{"docker", "push"},
	{"docker", "login"},
	{"go", "clean", "-modcache"},
}

// dangerousSubcommands still run, but only after an explicit DANGEROUS
// confirmation that spells out what will be lost.
var dangerousSubcommands = []struct {
	prefix []string
	reason string
}{
	{[]string{"git", "reset", "--hard"}, "Discards all uncommitted changes in the working tree."},
	{[]string{"git", "clean"}, "Deletes untracked files from the working tree."},
	{[]string{"git", "checkout", "--force"}, "Overwrites local changes."},
	{[]string{"git", "rebase"}, "Rewrites commit history."},
	{[]string{"docker", "system", "prune"}, "Deletes stopped containers, unused networks, images and build cache."},
	{[]string{"docker", "volume", "rm"}, "Permanently deletes a Docker volume and its data."},
	{[]string{"docker", "volume", "prune"}, "Permanently deletes unused Docker volumes and their data."},
	{[]string{"docker", "rm"}, "Removes containers."},
	{[]string{"docker", "rmi"}, "Removes images."},
	{[]string{"make", "install"}, "Installs files outside the project directory."},
	{[]string{"npm", "install", "-g"}, "Installs a package globally, outside the project."},
	{[]string{"go", "install"}, "Installs a binary into the Go bin directory."},
}

// dangerousFlags escalate regardless of position in the argument list.
var dangerousFlags = map[string]string{
	"--privileged":       "Grants the container full access to the host.",
	"--force-delete":     "Deletes without confirmation.",
	"--no-preserve-root": "Removes the safety guard that protects the filesystem root.",
}

// CommandPolicy validates a command line before it is ever handed to the OS.
type CommandPolicy struct {
	allowed        map[string]bool
	blocked        map[string]bool
	defaultTimeout time.Duration
	maxTimeout     time.Duration
}

// CommandConfig is the operator-supplied configuration.
type CommandConfig struct {
	AllowedCommands []string
	BlockedCommands []string
	DefaultTimeout  time.Duration
	MaxTimeout      time.Duration
}

// NewCommandPolicy builds a command policy. An empty allow-list means no
// command may run at all, which is a safe default rather than an error: the
// terminal tool simply becomes unavailable.
func NewCommandPolicy(cfg CommandConfig) *CommandPolicy {
	p := &CommandPolicy{
		allowed:        map[string]bool{},
		blocked:        map[string]bool{},
		defaultTimeout: cfg.DefaultTimeout,
		maxTimeout:     cfg.MaxTimeout,
	}
	if p.defaultTimeout <= 0 {
		p.defaultTimeout = 120 * time.Second
	}
	if p.maxTimeout <= 0 {
		p.maxTimeout = 300 * time.Second
	}
	for _, c := range cfg.AllowedCommands {
		p.allowed[strings.ToLower(strings.TrimSpace(c))] = true
	}
	for _, c := range DefaultBlockedCommands {
		p.blocked[c] = true
	}
	for _, c := range cfg.BlockedCommands {
		p.blocked[strings.ToLower(strings.TrimSpace(c))] = true
	}
	return p
}

// AllowedCommands lists the permitted programs, for display in /help.
func (p *CommandPolicy) AllowedCommands() []string {
	out := make([]string, 0, len(p.allowed))
	for c := range p.allowed {
		if !p.blocked[c] {
			out = append(out, c)
		}
	}
	return out
}

// CommandDecision is the validated result of a command line.
type CommandDecision struct {
	// Argv is what will actually be executed. There is no shell involved, so
	// this is exactly the process and arguments the kernel receives.
	Argv []string
	// Permission is at least PermApproval for every command.
	Permission catalog.Permission
	// Reason explains the risk to the human approving it.
	Reason  string
	Timeout time.Duration
}

// Validate parses and authorises a command line. It never executes anything.
func (p *CommandPolicy) Validate(cmdline string, requestedTimeout time.Duration) (*CommandDecision, *protocol.Error) {
	if len(cmdline) > maxCommandLength {
		return nil, protocol.Errorf(protocol.ErrInvalidArgument,
			"command is too long (%d bytes, limit %d)", len(cmdline), maxCommandLength)
	}
	argv, err := Tokenize(cmdline)
	if err != nil {
		return nil, protocol.Errorf(protocol.ErrInvalidArgument, "%s", err.Error())
	}
	if len(argv) == 0 {
		return nil, protocol.Errorf(protocol.ErrInvalidArgument, "command is empty")
	}
	if len(argv) > maxCommandArgs {
		return nil, protocol.Errorf(protocol.ErrInvalidArgument,
			"command has too many arguments (%d, limit %d)", len(argv), maxCommandArgs)
	}

	program := argv[0]
	// A program name with a path separator would let the allow-list be bypassed
	// by spelling out /bin/sh or ./script.sh. Only bare names are accepted and
	// they are resolved against PATH at execution time.
	if strings.ContainsAny(program, "/\\") || program != filepath.Base(program) {
		return nil, protocol.Errorf(protocol.ErrPermissionDenied,
			"the program must be a bare command name, not a path: %q", program)
	}
	key := strings.ToLower(program)
	if p.blocked[key] {
		return nil, protocol.Errorf(protocol.ErrPermissionDenied,
			"%q is on the blocked command list", program)
	}
	if !p.allowed[key] {
		return nil, protocol.Errorf(protocol.ErrPermissionDenied,
			"%q is not on the allowed command list", program)
	}

	lower := lowerAll(argv)
	for _, blockedPrefix := range blockedSubcommands {
		if hasSubcommand(lower, blockedPrefix) {
			return nil, protocol.Errorf(protocol.ErrPermissionDenied,
				"%q is not permitted", strings.Join(blockedPrefix, " "))
		}
	}

	decision := &CommandDecision{
		Argv:       argv,
		Permission: catalog.PermApproval,
		Reason:     "Executes: " + strings.Join(argv, " "),
		Timeout:    p.resolveTimeout(requestedTimeout),
	}
	for _, d := range dangerousSubcommands {
		if hasSubcommand(lower, d.prefix) {
			decision.Permission = catalog.PermDangerous
			decision.Reason = d.reason
			return decision, nil
		}
	}
	for _, arg := range lower {
		if reason, ok := dangerousFlags[arg]; ok {
			decision.Permission = catalog.PermDangerous
			decision.Reason = reason
			return decision, nil
		}
	}
	// Bind-mounting a host directory into a container escapes the filesystem
	// sandbox entirely, so it is treated as dangerous rather than routine.
	if key == "docker" || key == "docker-compose" {
		for _, arg := range lower {
			if arg == "-v" || arg == "--volume" || strings.HasPrefix(arg, "--volume=") ||
				arg == "--mount" || strings.HasPrefix(arg, "--mount=") {
				decision.Permission = catalog.PermDangerous
				decision.Reason = "Mounts a host directory into a container, which bypasses the filesystem restrictions."
				return decision, nil
			}
		}
	}
	return decision, nil
}

func (p *CommandPolicy) resolveTimeout(requested time.Duration) time.Duration {
	if requested <= 0 {
		return p.defaultTimeout
	}
	if requested > p.maxTimeout {
		return p.maxTimeout
	}
	return requested
}

func lowerAll(in []string) []string {
	out := make([]string, len(in))
	for i, s := range in {
		out[i] = strings.ToLower(s)
	}
	return out
}

// hasSubcommand reports whether argv starts with the given program and then
// contains the remaining prefix tokens in order, skipping over flags. This
// catches "git -C /repo push" as well as plain "git push".
func hasSubcommand(argv, prefix []string) bool {
	if len(prefix) == 0 || len(argv) == 0 || argv[0] != prefix[0] {
		return false
	}
	want := prefix[1:]
	idx := 0
	for _, arg := range argv[1:] {
		if idx >= len(want) {
			break
		}
		if arg == want[idx] {
			idx++
		}
	}
	return idx == len(want)
}

// shellMetacharacters are rejected when they appear unquoted. Commands are
// executed directly rather than through a shell, so an unquoted ";" or "|"
// cannot actually chain anything — but it does mean the caller believed it
// would, and that intent is refused rather than silently passed through as a
// literal argument.
const shellMetacharacters = "|&;<>()$`\n\r"

// Tokenize splits a command line into argv using POSIX-like quoting rules,
// without invoking a shell and without performing any expansion.
func Tokenize(s string) ([]string, error) {
	var (
		tokens  []string
		current strings.Builder
		started bool
		quote   rune
	)
	flush := func() {
		if started {
			tokens = append(tokens, current.String())
			current.Reset()
			started = false
		}
	}
	runes := []rune(s)
	for i := 0; i < len(runes); i++ {
		c := runes[i]
		switch {
		case quote != 0:
			if c == quote {
				quote = 0
				continue
			}
			if quote == '"' && c == '\\' && i+1 < len(runes) {
				next := runes[i+1]
				if next == '"' || next == '\\' || next == '$' || next == '`' {
					current.WriteRune(next)
					i++
					continue
				}
			}
			current.WriteRune(c)
		case c == '\'' || c == '"':
			quote = c
			started = true
		case c == '\\':
			if i+1 >= len(runes) {
				return nil, fmt.Errorf("command ends with a dangling backslash")
			}
			i++
			current.WriteRune(runes[i])
			started = true
		case c == ' ' || c == '\t':
			flush()
		case strings.ContainsRune(shellMetacharacters, c):
			return nil, fmt.Errorf("shell metacharacter %q is not allowed: commands run without a shell, so pipes, redirection, chaining and substitution are unavailable", string(c))
		default:
			current.WriteRune(c)
			started = true
		}
	}
	if quote != 0 {
		return nil, fmt.Errorf("unterminated %s quote", string(quote))
	}
	flush()
	return tokens, nil
}
