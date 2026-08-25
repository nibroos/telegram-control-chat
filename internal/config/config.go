// Package config loads and validates configuration for both binaries.
//
// Layering, lowest precedence first: built-in defaults, the YAML file, then
// environment variables (including a .env file if present). Secrets only ever
// come from the environment; the YAML file is safe to commit.
package config

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"telegram-pc-ai/internal/catalog"
)

// Duration is a time.Duration that unmarshals from strings like "30s".
type Duration time.Duration

// UnmarshalYAML accepts "5m", "30s" or a plain number of seconds.
//
// A bare scalar such as 600 decodes into a string as readily as into an int, so
// the numeric form is tried second rather than being treated as a parse error.
func (d *Duration) UnmarshalYAML(node *yaml.Node) error {
	var s string
	if err := node.Decode(&s); err == nil {
		if parsed, err := time.ParseDuration(s); err == nil {
			*d = Duration(parsed)
			return nil
		}
	}
	var n int64
	if err := node.Decode(&n); err != nil {
		return fmt.Errorf("invalid duration %q: use a value such as \"30s\" or \"5m\", or a plain number of seconds", node.Value)
	}
	*d = Duration(time.Duration(n) * time.Second)
	return nil
}

// D converts to a time.Duration.
func (d Duration) D() time.Duration { return time.Duration(d) }

// ---------------------------------------------------------------------------
// Bot Backend
// ---------------------------------------------------------------------------

// Bot is the Bot Backend configuration.
type Bot struct {
	Server   ServerConfig   `yaml:"server"`
	Telegram TelegramConfig `yaml:"telegram"`
	AI       AIConfig       `yaml:"ai"`
	Agent    AgentGateway   `yaml:"agent"`
	Security SecurityConfig `yaml:"security"`
	Database DatabaseConfig `yaml:"database"`
	Logging  LoggingConfig  `yaml:"logging"`
	APM      APMConfig      `yaml:"apm"`
	Jobs     JobsConfig     `yaml:"jobs"`
}

// JobsConfig controls background execution of long tool calls.
type JobsConfig struct {
	Enabled bool `yaml:"enabled"`
	// AMQPURL comes from the environment only; it carries credentials.
	AMQPURL string `yaml:"-"` // RABBITMQ_URL
	// Queue and DeadLetter name the RabbitMQ queues.
	Queue      string `yaml:"queue"`
	DeadLetter string `yaml:"dead_letter_queue"`
	// InMemory runs the queue inside the process instead of RabbitMQ. Queued
	// work is then lost on restart, so it is for development only.
	InMemory bool `yaml:"in_memory"`
	// BackgroundTools are the tools detached instead of run inline.
	BackgroundTools []string `yaml:"background_tools"`
	// MaxConcurrent bounds jobs running at once; MaxOutstanding bounds how
	// many a user may have waiting or running before submissions are refused.
	MaxConcurrent  int      `yaml:"max_concurrent"`
	MaxOutstanding int      `yaml:"max_outstanding"`
	Prefetch       int      `yaml:"prefetch"`
	ProgressEvery  Duration `yaml:"progress_every"`
	// AnalyseResults asks the model to explain a finished job's output.
	AnalyseResults bool `yaml:"analyse_results"`
}

// APMConfig points at an Elastic APM Server. Traces and errors go there;
// the audit log and the structured log are unaffected.
type APMConfig struct {
	Enabled   bool   `yaml:"enabled"`
	ServerURL string `yaml:"server_url"`
	// SecretToken comes from the environment only.
	SecretToken string `yaml:"-"` // ELASTIC_APM_SECRET_TOKEN
	ServiceName string `yaml:"service_name"`
	Environment string `yaml:"environment"`
	// SampleRate between 0 and 1 samples transactions; errors are always sent.
	SampleRate float64 `yaml:"sample_rate"`
}

// ServerConfig controls the HTTP listener that PC Agents connect back to.
type ServerConfig struct {
	Host string `yaml:"host"`
	Port int    `yaml:"port"`
	// PublicURL is shown to the user when pairing a new PC.
	PublicURL string `yaml:"public_url"`
	// TLSCert and TLSKey enable direct TLS. Leave empty when a reverse proxy
	// terminates TLS in front of this process.
	TLSCert string `yaml:"tls_cert"`
	TLSKey  string `yaml:"tls_key"`
}

// TelegramConfig controls the Telegram interface.
type TelegramConfig struct {
	Enabled     bool     `yaml:"enabled"`
	Token       string   `yaml:"-"` // TELEGRAM_BOT_TOKEN only
	AllowedIDs  []int64  `yaml:"-"` // TELEGRAM_ALLOWED_USER_IDS only
	PollTimeout Duration `yaml:"poll_timeout"`
	// MaxMessageChars bounds a single outgoing message; longer output is sent
	// as a file instead (specification section 37).
	MaxMessageChars int `yaml:"max_message_chars"`
}

// AIConfig points at the OpenAI-compatible gateway.
type AIConfig struct {
	BaseURL string  `yaml:"base_url"`
	APIKey  string  `yaml:"-"` // AI_API_KEY only
	Model   string  `yaml:"model"`
	Temp    float64 `yaml:"temperature"`
	// MaxIterations bounds the tool-calling loop (specification section 47).
	MaxIterations  int      `yaml:"max_iterations"`
	RequestTimeout Duration `yaml:"request_timeout"`
	// MaxHistoryMessages bounds how much conversation is replayed to the model.
	MaxHistoryMessages int `yaml:"max_history_messages"`
	// VisionEnabled lets screenshots be passed back to the model for analysis.
	VisionEnabled bool `yaml:"vision_enabled"`
	// MaxToolResultChars truncates a tool result before it reaches the model.
	MaxToolResultChars int `yaml:"max_tool_result_chars"`
}

// AgentGateway controls the WebSocket gateway for PC Agents.
type AgentGateway struct {
	HeartbeatInterval Duration `yaml:"heartbeat_interval"`
	Timeout           Duration `yaml:"timeout"`
	// MaxConcurrentRequests bounds in-flight tool calls per agent.
	MaxConcurrentRequests int `yaml:"max_concurrent_requests"`
	// MaxFrameBytes bounds one inbound WebSocket message.
	MaxFrameBytes int64 `yaml:"max_frame_bytes"`
}

// SecurityConfig holds the bot-side enforcement knobs.
type SecurityConfig struct {
	ApprovalTimeout    Duration          `yaml:"approval_timeout"`
	AllowDangerous     bool              `yaml:"allow_dangerous"`
	RateLimitPerMinute int               `yaml:"rate_limit_per_minute"`
	DisabledTools      []string          `yaml:"disabled_tools"`
	PermissionOverride map[string]string `yaml:"permission_overrides"`
	PairingCodeTTL     Duration          `yaml:"pairing_code_ttl"`
	PairingMaxAttempts int               `yaml:"pairing_max_attempts"`
	// EncryptionKey is the pepper used when hashing agent tokens at rest.
	EncryptionKey string `yaml:"-"` // ENCRYPTION_KEY only
}

// DatabaseConfig selects the store. SQLite is the MVP default.
type DatabaseConfig struct {
	URL string `yaml:"url"`
}

// LoggingConfig controls observability output.
type LoggingConfig struct {
	Level string `yaml:"level"`
	// AuditFile receives one JSON object per tool execution. Empty means the
	// audit log goes to the database and standard output only.
	AuditFile string `yaml:"audit_file"`
}

// Overrides returns the permission overrides as parsed tiers.
func (s SecurityConfig) Overrides() (map[string]catalog.Permission, error) {
	out := map[string]catalog.Permission{}
	for name, level := range s.PermissionOverride {
		if _, ok := catalog.Get(name); !ok {
			return nil, fmt.Errorf("permission_overrides: unknown tool %q", name)
		}
		p, err := catalog.ParsePermission(level)
		if err != nil {
			return nil, fmt.Errorf("permission_overrides[%s]: %w", name, err)
		}
		out[name] = p
	}
	return out, nil
}

func defaultBot() Bot {
	return Bot{
		Server: ServerConfig{Host: "0.0.0.0", Port: 8090},
		Telegram: TelegramConfig{
			Enabled:         true,
			PollTimeout:     Duration(30 * time.Second),
			MaxMessageChars: 3500,
		},
		AI: AIConfig{
			BaseURL:            "https://ai.nibros.space/v1",
			Temp:               0.2,
			MaxIterations:      20,
			RequestTimeout:     Duration(120 * time.Second),
			MaxHistoryMessages: 40,
			VisionEnabled:      true,
			MaxToolResultChars: 24000,
		},
		Agent: AgentGateway{
			HeartbeatInterval:     Duration(15 * time.Second),
			Timeout:               Duration(30 * time.Second),
			MaxConcurrentRequests: 4,
			MaxFrameBytes:         16 << 20,
		},
		Security: SecurityConfig{
			ApprovalTimeout:    Duration(5 * time.Minute),
			AllowDangerous:     false,
			RateLimitPerMinute: 30,
			PairingCodeTTL:     Duration(10 * time.Minute),
			PairingMaxAttempts: 5,
		},
		Jobs: JobsConfig{
			Enabled:         false,
			Queue:           "telegram_pc_jobs_queue",
			DeadLetter:      "telegram_pc_jobs_dlq",
			BackgroundTools: nil, // nil means the jobs package default
			MaxConcurrent:   2,
			MaxOutstanding:  5,
			Prefetch:        1,
			ProgressEvery:   Duration(20 * time.Second),
			AnalyseResults:  true,
		},
		Database: DatabaseConfig{URL: "file:data/bot.db"},
		Logging:  LoggingConfig{Level: "info"},
		APM: APMConfig{
			Enabled:     false,
			ServerURL:   "http://127.0.0.1:8200",
			ServiceName: "telegram-pc-bot",
			Environment: "production",
			SampleRate:  1.0,
		},
	}
}

// LoadBot reads the bot configuration. path may be empty, in which case only
// defaults and the environment are used.
func LoadBot(path string) (*Bot, error) {
	LoadDotEnv(".env")
	cfg := defaultBot()
	if path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read config %s: %w", path, err)
		}
		if err := yaml.Unmarshal(data, &cfg); err != nil {
			return nil, fmt.Errorf("parse config %s: %w", path, err)
		}
	}

	cfg.Telegram.Token = os.Getenv("TELEGRAM_BOT_TOKEN")
	cfg.Telegram.AllowedIDs = parseIDs(os.Getenv("TELEGRAM_ALLOWED_USER_IDS"))
	cfg.AI.APIKey = os.Getenv("AI_API_KEY")
	if v := os.Getenv("AI_BASE_URL"); v != "" {
		cfg.AI.BaseURL = v
	}
	if v := os.Getenv("AI_MODEL"); v != "" {
		cfg.AI.Model = v
	}
	if v := os.Getenv("DATABASE_URL"); v != "" {
		cfg.Database.URL = v
	}
	if v := os.Getenv("ENCRYPTION_KEY"); v != "" {
		cfg.Security.EncryptionKey = v
	}
	if v := os.Getenv("SERVER_PORT"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.Server.Port = n
		}
	}
	if v := os.Getenv("LOG_LEVEL"); v != "" {
		cfg.Logging.Level = v
	}
	cfg.APM.SecretToken = os.Getenv("ELASTIC_APM_SECRET_TOKEN")
	if v := os.Getenv("ELASTIC_APM_SERVER_URL"); v != "" {
		cfg.APM.ServerURL = v
	}
	if v := os.Getenv("ELASTIC_APM_ENVIRONMENT"); v != "" {
		cfg.APM.Environment = v
	}
	if v := os.Getenv("ELASTIC_APM_SERVICE_NAME"); v != "" {
		cfg.APM.ServiceName = v
	}
	if v := os.Getenv("APM_ENABLED"); v != "" {
		cfg.APM.Enabled = v == "true" || v == "1" || v == "yes"
	}
	cfg.Jobs.AMQPURL = os.Getenv("RABBITMQ_URL")
	if v := os.Getenv("JOBS_ENABLED"); v != "" {
		cfg.Jobs.Enabled = v == "true" || v == "1" || v == "yes"
	}

	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func (c *Bot) validate() error {
	if c.Telegram.Enabled && c.Telegram.Token == "" {
		return fmt.Errorf("TELEGRAM_BOT_TOKEN is required")
	}
	if c.Telegram.Enabled && len(c.Telegram.AllowedIDs) == 0 {
		// Starting with an empty allow-list would expose the PC to every
		// Telegram user who finds the bot.
		return fmt.Errorf("TELEGRAM_ALLOWED_USER_IDS is required and must list at least one numeric user ID")
	}
	if c.AI.APIKey == "" {
		return fmt.Errorf("AI_API_KEY is required")
	}
	if c.AI.Model == "" {
		return fmt.Errorf("AI_MODEL is required")
	}
	if c.AI.BaseURL == "" {
		return fmt.Errorf("ai.base_url is required")
	}
	if c.Security.EncryptionKey == "" {
		return fmt.Errorf("ENCRYPTION_KEY is required: it peppers the agent token hashes at rest")
	}
	if len(c.Security.EncryptionKey) < 16 {
		return fmt.Errorf("ENCRYPTION_KEY must be at least 16 characters")
	}
	if c.AI.MaxIterations <= 0 || c.AI.MaxIterations > 100 {
		return fmt.Errorf("ai.max_iterations must be between 1 and 100")
	}
	if c.APM.Enabled {
		if c.APM.ServerURL == "" {
			return fmt.Errorf("apm.server_url is required when apm.enabled is true")
		}
		if c.APM.SampleRate < 0 || c.APM.SampleRate > 1 {
			return fmt.Errorf("apm.sample_rate must be between 0 and 1")
		}
	}
	if c.Jobs.Enabled {
		if c.Jobs.AMQPURL == "" && !c.Jobs.InMemory {
			return fmt.Errorf("RABBITMQ_URL is required when jobs.enabled is true (or set jobs.in_memory for development)")
		}
		for _, name := range c.Jobs.BackgroundTools {
			if _, ok := catalog.Get(name); !ok {
				return fmt.Errorf("jobs.background_tools: unknown tool %q", name)
			}
		}
		if c.Jobs.MaxConcurrent <= 0 {
			return fmt.Errorf("jobs.max_concurrent must be at least 1")
		}
	}
	if _, err := c.Security.Overrides(); err != nil {
		return err
	}
	for _, name := range c.Security.DisabledTools {
		if _, ok := catalog.Get(name); !ok {
			return fmt.Errorf("security.disabled_tools: unknown tool %q", name)
		}
	}
	return nil
}

// Addr is the listen address for the agent gateway.
func (c *Bot) Addr() string { return fmt.Sprintf("%s:%d", c.Server.Host, c.Server.Port) }

// ---------------------------------------------------------------------------
// PC Agent
// ---------------------------------------------------------------------------

// Agent is the PC Agent configuration. It lives on the controlled machine and
// is the last word on what may be executed there.
type Agent struct {
	Server     AgentServer     `yaml:"server"`
	Identity   AgentIdentity   `yaml:"identity"`
	Filesystem FilesystemLimit `yaml:"filesystem"`
	Terminal   TerminalLimit   `yaml:"terminal"`
	Screenshot ScreenshotLimit `yaml:"screenshot"`
	Limits     AgentLimits     `yaml:"limits"`
	Logging    LoggingConfig   `yaml:"logging"`
}

// AgentServer describes how to reach the Bot Backend.
type AgentServer struct {
	// URL is the WebSocket endpoint, for example wss://ai.nibros.space/agent.
	URL string `yaml:"url"`
	// PairURL is the HTTPS base used once, during pairing. Derived from URL
	// when empty.
	PairURL string `yaml:"pair_url"`
	// InsecureSkipVerify is for local development against a self-signed cert.
	InsecureSkipVerify bool     `yaml:"insecure_skip_verify"`
	ReconnectMin       Duration `yaml:"reconnect_min"`
	ReconnectMax       Duration `yaml:"reconnect_max"`
}

// AgentIdentity is how this PC identifies itself.
type AgentIdentity struct {
	Name string `yaml:"name"`
	// CredentialsFile stores the agent ID and token issued at pairing time.
	CredentialsFile string `yaml:"credentials_file"`
	ID              string `yaml:"-"` // AGENT_ID
	Token           string `yaml:"-"` // AGENT_TOKEN
}

// FilesystemLimit is the agent-side path sandbox.
type FilesystemLimit struct {
	AllowedPaths []string `yaml:"allowed_paths"`
	DeniedPaths  []string `yaml:"denied_paths"`
	DenyPatterns []string `yaml:"deny_patterns"`
	ExtraDeny    []string `yaml:"extra_deny_patterns"`
}

// TerminalLimit is the agent-side command sandbox.
type TerminalLimit struct {
	AllowedCommands []string `yaml:"allowed_commands"`
	BlockedCommands []string `yaml:"blocked_commands"`
	DefaultTimeout  Duration `yaml:"default_timeout"`
	MaxTimeout      Duration `yaml:"max_timeout"`
	// ExtraPath is prepended to the PATH used for run_command. Set it when the
	// agent runs under systemd and your toolchains come from a version manager.
	ExtraPath []string `yaml:"extra_path"`
}

// ScreenshotLimit controls screen capture.
type ScreenshotLimit struct {
	Enabled bool `yaml:"enabled"`
	// Command overrides auto-detection, for example ["grim", "-"].
	Command []string `yaml:"command"`
}

// AgentLimits bound the size of anything sent back over the wire.
type AgentLimits struct {
	MaxFileBytes   int64 `yaml:"max_file_bytes"`
	MaxOutputBytes int64 `yaml:"max_output_bytes"`
	MaxDirEntries  int   `yaml:"max_dir_entries"`
}

func defaultAgent() Agent {
	home, _ := os.UserHomeDir()
	return Agent{
		Server: AgentServer{
			ReconnectMin: Duration(time.Second),
			ReconnectMax: Duration(60 * time.Second),
		},
		Identity: AgentIdentity{
			CredentialsFile: filepath.Join(home, ".config", "telegram-pc-agent", "credentials.json"),
		},
		Filesystem: FilesystemLimit{
			DeniedPaths: []string{
				filepath.Join(home, ".ssh"),
				filepath.Join(home, ".gnupg"),
				filepath.Join(home, ".aws"),
				"/etc/shadow",
			},
		},
		Terminal: TerminalLimit{
			DefaultTimeout: Duration(120 * time.Second),
			MaxTimeout:     Duration(300 * time.Second),
		},
		Screenshot: ScreenshotLimit{Enabled: true},
		Limits: AgentLimits{
			MaxFileBytes:   1 << 20,
			MaxOutputBytes: 512 << 10,
			MaxDirEntries:  500,
		},
		Logging: LoggingConfig{Level: "info"},
	}
}

// LoadAgent reads the PC Agent configuration.
func LoadAgent(path string) (*Agent, error) {
	LoadDotEnv(".env")
	cfg := defaultAgent()
	if path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read config %s: %w", path, err)
		}
		if err := yaml.Unmarshal(data, &cfg); err != nil {
			return nil, fmt.Errorf("parse config %s: %w", path, err)
		}
	}
	if v := os.Getenv("AGENT_SERVER_URL"); v != "" {
		cfg.Server.URL = v
	}
	cfg.Identity.ID = os.Getenv("AGENT_ID")
	cfg.Identity.Token = os.Getenv("AGENT_TOKEN")
	if v := os.Getenv("AGENT_NAME"); v != "" {
		cfg.Identity.Name = v
	}
	if cfg.Identity.Name == "" {
		if host, err := os.Hostname(); err == nil {
			cfg.Identity.Name = host
		} else {
			cfg.Identity.Name = "pc"
		}
	}
	if len(cfg.Terminal.AllowedCommands) == 0 {
		cfg.Terminal.AllowedCommands = nil // terminal tool stays unavailable
	}
	if cfg.Server.URL == "" {
		return nil, fmt.Errorf("server.url is required (or set AGENT_SERVER_URL)")
	}
	if len(cfg.Filesystem.AllowedPaths) == 0 {
		return nil, fmt.Errorf("filesystem.allowed_paths is required: refusing to start with unrestricted filesystem access")
	}
	if !strings.HasPrefix(cfg.Server.URL, "wss://") && !strings.HasPrefix(cfg.Server.URL, "ws://") {
		return nil, fmt.Errorf("server.url must be a ws:// or wss:// URL")
	}
	if strings.HasPrefix(cfg.Server.URL, "ws://") && !isLoopback(cfg.Server.URL) {
		return nil, fmt.Errorf("server.url must use wss:// for non-loopback hosts: plaintext would expose the agent token")
	}
	return &cfg, nil
}

func isLoopback(rawURL string) bool {
	rest := strings.TrimPrefix(rawURL, "ws://")
	host := rest
	if i := strings.IndexAny(rest, "/:"); i >= 0 {
		host = rest[:i]
	}
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func parseIDs(raw string) []int64 {
	var out []int64
	for _, part := range strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ' ' || r == ';'
	}) {
		if n, err := strconv.ParseInt(strings.TrimSpace(part), 10, 64); err == nil && n != 0 {
			out = append(out, n)
		}
	}
	return out
}

// LoadDotEnv reads KEY=VALUE lines from a file into the environment without
// overwriting variables that are already set. Missing files are not an error.
func LoadDotEnv(path string) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		value = strings.TrimSpace(value)
		if len(value) >= 2 {
			if (value[0] == '"' && value[len(value)-1] == '"') ||
				(value[0] == '\'' && value[len(value)-1] == '\'') {
				value = value[1 : len(value)-1]
			}
		}
		if _, exists := os.LookupEnv(key); !exists {
			_ = os.Setenv(key, value)
		}
	}
}
