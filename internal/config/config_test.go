package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func setEnv(t *testing.T, pairs map[string]string) {
	t.Helper()
	for key, value := range pairs {
		t.Setenv(key, value)
	}
}

func validBotEnv() map[string]string {
	return map[string]string{
		"TELEGRAM_BOT_TOKEN":        "123:abc",
		"TELEGRAM_ALLOWED_USER_IDS": "123456789",
		"AI_API_KEY":                "key",
		"AI_MODEL":                  "some-model",
		"ENCRYPTION_KEY":            "0123456789abcdef0123",
	}
}

func TestLoadBotAppliesDefaults(t *testing.T) {
	setEnv(t, validBotEnv())

	cfg, err := LoadBot("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AI.BaseURL != "https://ai.nibros.space/v1" {
		t.Fatalf("base_url = %q", cfg.AI.BaseURL)
	}
	if cfg.AI.MaxIterations != 20 {
		t.Fatalf("max_iterations = %d, want 20", cfg.AI.MaxIterations)
	}
	if cfg.Security.ApprovalTimeout.D() != 5*time.Minute {
		t.Fatalf("approval_timeout = %v, want 5m", cfg.Security.ApprovalTimeout.D())
	}
	// Dangerous operations must be opt-in.
	if cfg.Security.AllowDangerous {
		t.Fatal("allow_dangerous defaults to true")
	}
}

// Every one of these would leave the PC exposed, so the bot refuses to start.
func TestLoadBotRefusesUnsafeConfigurations(t *testing.T) {
	cases := map[string]map[string]string{
		"no bot token":        {"TELEGRAM_BOT_TOKEN": ""},
		"no allowed users":    {"TELEGRAM_ALLOWED_USER_IDS": ""},
		"no ai key":           {"AI_API_KEY": ""},
		"no model":            {"AI_MODEL": ""},
		"no encryption key":   {"ENCRYPTION_KEY": ""},
		"weak encryption key": {"ENCRYPTION_KEY": "short"},
	}
	for name, override := range cases {
		t.Run(name, func(t *testing.T) {
			env := validBotEnv()
			for key, value := range override {
				env[key] = value
			}
			setEnv(t, env)
			if _, err := LoadBot(""); err == nil {
				t.Fatal("the configuration was accepted")
			}
		})
	}
}

func TestParseIDsHandlesSeparatorsAndJunk(t *testing.T) {
	got := parseIDs("123, 456;789 0 abc -1")

	want := []int64{123, 456, 789, -1}
	if len(got) != len(want) {
		t.Fatalf("parsed %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("parsed %v, want %v", got, want)
		}
	}
}

func TestLoadBotRejectsUnknownToolNames(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("security:\n  disabled_tools:\n    - not_a_tool\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	setEnv(t, validBotEnv())

	if _, err := LoadBot(path); err == nil {
		t.Fatal("an unknown tool name in disabled_tools was accepted")
	}
}

func TestLoadBotParsesPermissionOverrides(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(
		"security:\n  permission_overrides:\n    read_file: APPROVAL\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	setEnv(t, validBotEnv())

	cfg, err := LoadBot(path)
	if err != nil {
		t.Fatal(err)
	}
	overrides, err := cfg.Security.Overrides()
	if err != nil {
		t.Fatal(err)
	}
	if len(overrides) != 1 {
		t.Fatalf("overrides = %v", overrides)
	}
}

func writeAgentConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "agent.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// An agent with no allowed paths would have unrestricted filesystem access,
// which the specification forbids outright.
func TestLoadAgentRefusesEmptyAllowList(t *testing.T) {
	path := writeAgentConfig(t, "server:\n  url: wss://example.com/agent/ws\n")

	if _, err := LoadAgent(path); err == nil {
		t.Fatal("an agent with no allowed paths was accepted")
	}
}

// Plaintext to a remote host would expose the agent token on the wire.
func TestLoadAgentRequiresTLSForRemoteServers(t *testing.T) {
	remote := writeAgentConfig(t,
		"server:\n  url: ws://example.com/agent/ws\nfilesystem:\n  allowed_paths:\n    - /tmp\n")
	if _, err := LoadAgent(remote); err == nil {
		t.Fatal("a plaintext connection to a remote host was accepted")
	}

	// Loopback is allowed, so local development does not need certificates.
	local := writeAgentConfig(t,
		"server:\n  url: ws://127.0.0.1:8080/agent/ws\nfilesystem:\n  allowed_paths:\n    - /tmp\n")
	if _, err := LoadAgent(local); err != nil {
		t.Fatalf("a loopback connection was rejected: %v", err)
	}
}

func TestLoadAgentRejectsNonWebSocketURLs(t *testing.T) {
	path := writeAgentConfig(t,
		"server:\n  url: https://example.com/agent\nfilesystem:\n  allowed_paths:\n    - /tmp\n")

	if _, err := LoadAgent(path); err == nil {
		t.Fatal("an https:// server URL was accepted")
	}
}

func TestDurationParsesStringsAndSeconds(t *testing.T) {
	path := writeAgentConfig(t, "server:\n  url: wss://example.com/agent/ws\n"+
		"filesystem:\n  allowed_paths:\n    - /tmp\n"+
		"terminal:\n  default_timeout: 45s\n  max_timeout: 600\n")

	cfg, err := LoadAgent(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Terminal.DefaultTimeout.D() != 45*time.Second {
		t.Fatalf("default_timeout = %v", cfg.Terminal.DefaultTimeout.D())
	}
	if cfg.Terminal.MaxTimeout.D() != 600*time.Second {
		t.Fatalf("max_timeout = %v", cfg.Terminal.MaxTimeout.D())
	}
}

func TestLoadDotEnvDoesNotOverrideRealEnvironment(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".env")
	if err := os.WriteFile(path, []byte(
		"# a comment\nexport FROM_FILE=\"file value\"\nALREADY_SET=file value\n\nMALFORMED\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ALREADY_SET", "environment value")

	LoadDotEnv(path)

	if os.Getenv("FROM_FILE") != "file value" {
		t.Fatalf("FROM_FILE = %q", os.Getenv("FROM_FILE"))
	}
	if os.Getenv("ALREADY_SET") != "environment value" {
		t.Fatal("the .env file overrode a variable that was already set")
	}
}
