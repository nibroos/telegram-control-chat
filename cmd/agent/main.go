// Command agent runs the PC Agent on the machine being controlled.
//
// It makes one outbound connection to the Bot Backend and executes the tool
// requests that arrive over it. Nothing listens on this machine, and every
// request is re-validated here against this machine's own policy before
// anything runs.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"telegram-pc-ai/internal/agent"
	"telegram-pc-ai/internal/config"
	"telegram-pc-ai/internal/security"
	"telegram-pc-ai/internal/tools"
)

func main() {
	configPath := flag.String("config", "configs/agent.yaml", "path to the agent configuration file")
	showConfig := flag.Bool("check", false, "validate the configuration and print the effective sandbox, then exit")
	flag.Parse()

	if err := run(*configPath, *showConfig); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(configPath string, checkOnly bool) error {
	if _, err := os.Stat(configPath); err != nil {
		return fmt.Errorf("configuration file %s not found: the agent will not start without an explicit sandbox", configPath)
	}
	cfg, err := config.LoadAgent(configPath)
	if err != nil {
		return err
	}
	log := newLogger(cfg.Logging.Level)
	slog.SetDefault(log)

	paths, err := security.NewPathPolicy(security.PathConfig{
		AllowedPaths:      cfg.Filesystem.AllowedPaths,
		DeniedPaths:       cfg.Filesystem.DeniedPaths,
		DenyPatterns:      cfg.Filesystem.DenyPatterns,
		ExtraDenyPatterns: cfg.Filesystem.ExtraDeny,
	})
	if err != nil {
		return err
	}
	commands := security.NewCommandPolicy(security.CommandConfig{
		AllowedCommands: cfg.Terminal.AllowedCommands,
		BlockedCommands: cfg.Terminal.BlockedCommands,
		DefaultTimeout:  cfg.Terminal.DefaultTimeout.D(),
		MaxTimeout:      cfg.Terminal.MaxTimeout.D(),
	})
	executor := tools.NewExecutor(paths, commands, tools.Limits{
		MaxFileBytes:   cfg.Limits.MaxFileBytes,
		MaxOutputBytes: cfg.Limits.MaxOutputBytes,
		MaxDirEntries:  cfg.Limits.MaxDirEntries,
		ExtraPath:      cfg.Terminal.ExtraPath,
	}, tools.ScreenshotConfig{
		Enabled: cfg.Screenshot.Enabled,
		Command: cfg.Screenshot.Command,
	})

	printSandbox(cfg, executor)
	if checkOnly {
		return nil
	}

	client, err := agent.NewClient(agent.ClientOptions{
		WebSocketURL:    cfg.Server.URL,
		PairURL:         cfg.Server.PairURL,
		Name:            cfg.Identity.Name,
		CredentialsFile: cfg.Identity.CredentialsFile,
		AgentID:         cfg.Identity.ID,
		AgentToken:      cfg.Identity.Token,
		Insecure:        cfg.Server.InsecureSkipVerify,
		ReconnectMin:    cfg.Server.ReconnectMin.D(),
		ReconnectMax:    cfg.Server.ReconnectMax.D(),
		Executor:        executor,
		Logger:          log,
	})
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	return client.Run(ctx)
}

// printSandbox states plainly what this agent will and will not do, so the
// person starting it can see the boundary before anything connects.
func printSandbox(cfg *config.Agent, executor *tools.Executor) {
	fmt.Printf("\n  PC Agent — %s\n", cfg.Identity.Name)
	fmt.Printf("  Server:            %s\n", cfg.Server.URL)
	fmt.Printf("  Readable/writable: %s\n", strings.Join(executor.AllowedPaths(), ", "))
	if denied := cfg.Filesystem.DeniedPaths; len(denied) > 0 {
		fmt.Printf("  Never touched:     %s\n", strings.Join(denied, ", "))
	}
	allowed := executor.AllowedCommands()
	if len(allowed) == 0 {
		fmt.Printf("  Commands:          none (run_command is disabled)\n")
	} else {
		fmt.Printf("  Commands:          %s\n", strings.Join(allowed, ", "))
	}
	if len(executor.AllowedCommands()) > 0 {
		fmt.Printf("  Command PATH:      %s\n", executor.ChildPath())
	}
	fmt.Printf("  Screen capture:    %v\n", cfg.Screenshot.Enabled)
	fmt.Printf("  Tools offered:     %d\n\n", len(executor.Supported()))
}

func newLogger(level string) *slog.Logger {
	var lvl slog.Level
	if err := lvl.UnmarshalText([]byte(level)); err != nil {
		lvl = slog.LevelInfo
	}
	return slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: lvl}))
}
