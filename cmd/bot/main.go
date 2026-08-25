// Command bot runs the Telegram Bot Backend: the Telegram interface, the AI
// orchestrator, the permission and approval gates, and the gateway that PC
// Agents connect back to.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"go.elastic.co/apm/module/apmhttp/v2"

	"telegram-pc-ai/internal/agent"
	"telegram-pc-ai/internal/ai"
	"telegram-pc-ai/internal/audit"
	"telegram-pc-ai/internal/config"
	"telegram-pc-ai/internal/jobs"
	"telegram-pc-ai/internal/security"
	"telegram-pc-ai/internal/storage"
	"telegram-pc-ai/internal/telegram"
	"telegram-pc-ai/internal/telemetry"
)

func main() {
	configPath := flag.String("config", "configs/config.yaml", "path to the configuration file")
	flag.Parse()

	if err := run(*configPath); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(configPath string) error {
	// A missing config file is not fatal: defaults plus environment variables
	// are enough to start.
	if _, err := os.Stat(configPath); err != nil {
		configPath = ""
	}
	cfg, err := config.LoadBot(configPath)
	if err != nil {
		return err
	}
	log := newLogger(cfg.Logging.Level)
	slog.SetDefault(log)

	store, err := storage.Open(cfg.Database.URL, cfg.Security.EncryptionKey)
	if err != nil {
		return err
	}
	defer store.Close()

	auditLog, err := audit.New(log, store, cfg.Logging.AuditFile)
	if err != nil {
		return err
	}
	defer auditLog.Close()

	// Errors and labels are redacted with the same rules as the audit log, so
	// a token in a command line cannot be copied into Elasticsearch.
	tracer, err := telemetry.New(telemetry.Config{
		Enabled:     cfg.APM.Enabled,
		ServerURL:   cfg.APM.ServerURL,
		SecretToken: cfg.APM.SecretToken,
		ServiceName: cfg.APM.ServiceName,
		Environment: cfg.APM.Environment,
		Version:     agent.Version,
		SampleRate:  cfg.APM.SampleRate,
		Redact:      audit.RedactText,
		Logger:      log,
	})
	if err != nil {
		return err
	}
	defer tracer.Close()

	overrides, err := cfg.Security.Overrides()
	if err != nil {
		return err
	}
	perms := security.NewPermissions(security.PermissionConfig{
		Overrides:      overrides,
		DisabledTools:  cfg.Security.DisabledTools,
		AllowDangerous: cfg.Security.AllowDangerous,
	})
	approvals := security.NewApprovalManager(cfg.Security.ApprovalTimeout.D(), store)
	authorizer := security.NewAuthorizer(cfg.Telegram.AllowedIDs)

	hub := agent.NewHub(agent.HubOptions{
		Logger:            log,
		HeartbeatInterval: cfg.Agent.HeartbeatInterval.D(),
		CallTimeout:       cfg.Agent.Timeout.D(),
		MaxInFlight:       cfg.Agent.MaxConcurrentRequests,
	})

	aiClient := ai.NewClient(ai.ClientOptions{
		BaseURL:     cfg.AI.BaseURL,
		APIKey:      cfg.AI.APIKey,
		Model:       cfg.AI.Model,
		Temperature: cfg.AI.Temp,
		Timeout:     cfg.AI.RequestTimeout.D(),
		Logger:      log,
		Tracer:      tracer,
	})

	// --- background jobs ---------------------------------------------------
	var (
		jobQueue   jobs.Queue
		jobManager *jobs.Manager
		jobWorker  *jobs.Worker
	)
	if cfg.Jobs.Enabled {
		jobQueue, err = openJobQueue(cfg, log)
		if err != nil {
			return err
		}
		defer jobQueue.Close()

		jobManager = jobs.NewManager(jobs.ManagerOptions{
			Store:           store,
			Queue:           jobQueue,
			BackgroundTools: cfg.Jobs.BackgroundTools,
			MaxOutstanding:  cfg.Jobs.MaxOutstanding,
			Logger:          log,
		})
	}

	orchestrator := ai.NewOrchestrator(ai.OrchestratorOptions{
		Client:        aiClient,
		Permissions:   perms,
		Approvals:     approvals,
		Runner:        hub,
		Store:         store,
		Audit:         auditLog,
		Logger:        log,
		Tracer:        tracer,
		Jobs:          jobManager,
		MaxIterations: cfg.AI.MaxIterations,
		MaxHistory:    cfg.AI.MaxHistoryMessages,
		MaxToolChars:  cfg.AI.MaxToolResultChars,
		VisionEnabled: cfg.AI.VisionEnabled,
		PromptContext: promptContextFor(hub, perms),
	})

	bot := telegram.New(telegram.Options{
		Config: cfg, Auth: authorizer, Approvals: approvals, Perms: perms,
		Hub: hub, Store: store, Orch: orchestrator, Audit: auditLog, Logger: log,
		Tracer: tracer, Jobs: jobManager,
	})

	gateway := agent.NewGateway(agent.GatewayOptions{
		Hub: hub, Store: store, Logger: log,
		PairingTTL: cfg.Security.PairingCodeTTL.D(),
		MaxFrame:   cfg.Agent.MaxFrameBytes,
		Heartbeat:  cfg.Agent.HeartbeatInterval.D(),
		Audit:      auditLog,
	})

	// A background job's prompt outlives the turn that raised it, so the answer
	// is handled here rather than by a waiting goroutine.
	approvals.OnSettled(bot.OnApprovalSettled)

	if jobManager != nil {
		var analyst jobs.Analyst
		if cfg.Jobs.AnalyseResults {
			analyst = orchestrator
		}
		jobWorker = jobs.NewWorker(jobs.WorkerOptions{
			Queue: jobQueue, Store: store, Runner: hub,
			Analyst: analyst, Notifier: bot, Auditor: bot, Logger: log,
			MaxConcurrent:    cfg.Jobs.MaxConcurrent,
			ProgressInterval: cfg.Jobs.ProgressEvery.D(),
			RedactResult:     audit.RedactJSON,
		})
		bot.SetWorker(jobWorker)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	gateway.Notify = func(p *storage.Pairing) {
		bot.NotifyPairing(context.WithoutCancel(ctx), p, cfg.Telegram.AllowedIDs)
	}
	hub.OnPresenceChange(func(agentID string, online bool) {
		bot.AnnouncePresence(context.WithoutCancel(ctx), agentID, online, cfg.Telegram.AllowedIDs)
	})

	mux := http.NewServeMux()
	gateway.Routes(mux)

	// Trace the agent gateway's request/response endpoints: pairing, status
	// polling, registration. The WebSocket upgrade is deliberately excluded,
	// because its handler runs for the life of the connection and would
	// otherwise produce a single transaction lasting hours.
	handler := http.Handler(mux)
	if apmTracer := tracer.APM(); apmTracer != nil {
		handler = apmhttp.Wrap(handler,
			apmhttp.WithTracer(apmTracer),
			apmhttp.WithServerRequestIgnorer(func(r *http.Request) bool {
				return r.URL.Path == "/agent/ws" || r.URL.Path == "/healthz"
			}),
		)
	}
	server := &http.Server{
		Addr:              cfg.Addr(),
		Handler:           handler,
		ReadHeaderTimeout: 15 * time.Second,
		// No overall write timeout: a WebSocket connection is long-lived by
		// design and would otherwise be cut mid-session.
		IdleTimeout: 120 * time.Second,
	}

	errs := make(chan error, 2)
	go func() {
		log.Info("agent gateway listening", "addr", cfg.Addr(), "tls", cfg.Server.TLSCert != "")
		var err error
		if cfg.Server.TLSCert != "" && cfg.Server.TLSKey != "" {
			err = server.ListenAndServeTLS(cfg.Server.TLSCert, cfg.Server.TLSKey)
		} else {
			err = server.ListenAndServe()
		}
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			errs <- fmt.Errorf("agent gateway: %w", err)
		}
	}()

	if cfg.Telegram.Enabled {
		go func() {
			if err := bot.Run(ctx); err != nil {
				errs <- fmt.Errorf("telegram: %w", err)
			}
		}()
	} else {
		log.Warn("telegram interface is disabled in configuration")
	}

	go expirePairings(ctx, store, log)
	go sweepApprovals(ctx, approvals, log)

	if jobWorker != nil {
		go func() {
			if err := jobWorker.Run(ctx); err != nil {
				errs <- fmt.Errorf("job worker: %w", err)
			}
		}()
		// Jobs left running by a previous process are reported, never retried:
		// re-running a half-finished command could repeat real side effects.
		if stranded, err := jobManager.RecoverInterrupted(ctx); err != nil {
			log.Warn("cannot recover interrupted jobs", "error", err)
		} else if len(stranded) > 0 {
			log.Warn("marking jobs interrupted by the previous run", "count", len(stranded))
			go bot.AnnounceInterrupted(context.WithoutCancel(ctx), stranded)
		}
	}

	select {
	case err := <-errs:
		stop()
		shutdown(server)
		return err
	case <-ctx.Done():
		log.Info("shutting down")
		shutdown(server)
		return nil
	}
}

func shutdown(server *http.Server) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = server.Shutdown(ctx)
}

// sweepApprovals expires approvals nobody is waiting on. A turn blocked in
// Wait times itself out, but a background job's prompt has no waiter, so its
// deadline has to be enforced from outside.
func sweepApprovals(ctx context.Context, approvals *security.ApprovalManager, log *slog.Logger) {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if n := approvals.Sweep(ctx); n > 0 {
				log.Info("expired approvals", "count", n)
			}
		}
	}
}

// openJobQueue connects the job queue. RabbitMQ is the real path; the
// in-process queue exists for development, and loses queued work on restart.
func openJobQueue(cfg *config.Bot, log *slog.Logger) (jobs.Queue, error) {
	if cfg.Jobs.InMemory {
		log.Warn("using the in-process job queue; queued jobs are lost on restart")
		return jobs.NewMemoryQueue(64), nil
	}
	return jobs.NewRabbitQueue(jobs.RabbitConfig{
		URL:        cfg.Jobs.AMQPURL,
		Queue:      cfg.Jobs.Queue,
		DeadLetter: cfg.Jobs.DeadLetter,
		Prefetch:   cfg.Jobs.Prefetch,
		Logger:     log,
	})
}

// expirePairings retires stale pairing codes so an unclaimed code cannot sit
// around indefinitely.
func expirePairings(ctx context.Context, store *storage.Store, log *slog.Logger) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := store.ExpirePairings(ctx); err != nil {
				log.Warn("cannot expire pairings", "error", err)
			}
		}
	}
}

// promptContextFor supplies the model with an accurate picture of what the
// connected PC actually allows. The values come from the agent's own handshake
// and are used for wording only; nothing here grants access.
func promptContextFor(hub *agent.Hub, perms *security.Permissions) func(string) ai.SystemPromptContext {
	return func(agentID string) ai.SystemPromptContext {
		promptCtx := ai.SystemPromptContext{}
		for _, def := range perms.EnabledTools() {
			decision, err := perms.Decide(def.Name, []byte(`{}`))
			if err != nil {
				continue
			}
			if decision.RequiresApproval() {
				promptCtx.ApprovalTool = append(promptCtx.ApprovalTool, def.Name)
			} else {
				promptCtx.SafeTools = append(promptCtx.SafeTools, def.Name)
			}
		}
		if conn, ok := hub.Get(agentID); ok {
			promptCtx.AgentOS = conn.Info.OS
			promptCtx.AllowedPaths = conn.Info.AllowedPaths
			promptCtx.AllowedCmds = conn.Info.AllowedCommands
		}
		return promptCtx
	}
}

func newLogger(level string) *slog.Logger {
	var lvl slog.Level
	if err := lvl.UnmarshalText([]byte(level)); err != nil {
		lvl = slog.LevelInfo
	}
	return slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: lvl}))
}
