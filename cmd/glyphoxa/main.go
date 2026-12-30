// Command glyphoxa is the Glyphoxa v2 binary. In v1.0 it runs one Mode at a
// time; this MVP slice ships the `voice` mode that joins a Discord voice
// channel and gives one Character NPC a live voice loop (issue #1–#5), plus the
// `migrate` subcommand (ADR-0031) that applies the schema migrations.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1/managementv1connect"
	"github.com/MrWong99/Glyphoxa/internal/appassist"
	"github.com/MrWong99/Glyphoxa/internal/appearance"
	"github.com/MrWong99/Glyphoxa/internal/assist"
	"github.com/MrWong99/Glyphoxa/internal/audit"
	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/billing"
	"github.com/MrWong99/Glyphoxa/internal/blob"
	"github.com/MrWong99/Glyphoxa/internal/bridge"
	"github.com/MrWong99/Glyphoxa/internal/bundle"
	"github.com/MrWong99/Glyphoxa/internal/embedworker"
	"github.com/MrWong99/Glyphoxa/internal/foundry"
	"github.com/MrWong99/Glyphoxa/internal/highlight"
	"github.com/MrWong99/Glyphoxa/internal/idleclose"
	"github.com/MrWong99/Glyphoxa/internal/jobs"
	"github.com/MrWong99/Glyphoxa/internal/journal"
	"github.com/MrWong99/Glyphoxa/internal/kgfacts"
	"github.com/MrWong99/Glyphoxa/internal/knowledge"
	"github.com/MrWong99/Glyphoxa/internal/limits"
	"github.com/MrWong99/Glyphoxa/internal/llmbuild"
	"github.com/MrWong99/Glyphoxa/internal/mapgen"
	"github.com/MrWong99/Glyphoxa/internal/mcp"
	"github.com/MrWong99/Glyphoxa/internal/mixdown"
	"github.com/MrWong99/Glyphoxa/internal/nodeportrait"
	"github.com/MrWong99/Glyphoxa/internal/observe"
	"github.com/MrWong99/Glyphoxa/internal/planchat"
	"github.com/MrWong99/Glyphoxa/internal/portraitgen"
	"github.com/MrWong99/Glyphoxa/internal/presence"
	"github.com/MrWong99/Glyphoxa/internal/recall"
	"github.com/MrWong99/Glyphoxa/internal/recap"
	"github.com/MrWong99/Glyphoxa/internal/recording"
	"github.com/MrWong99/Glyphoxa/internal/rpc"
	"github.com/MrWong99/Glyphoxa/internal/scenebackdrop"
	"github.com/MrWong99/Glyphoxa/internal/search"
	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/spa"
	"github.com/MrWong99/Glyphoxa/internal/speaker"
	"github.com/MrWong99/Glyphoxa/internal/spend"
	"github.com/MrWong99/Glyphoxa/internal/standin"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/storage/crypto"
	"github.com/MrWong99/Glyphoxa/internal/theme"
	"github.com/MrWong99/Glyphoxa/internal/themegen"
	"github.com/MrWong99/Glyphoxa/internal/transcript"
	"github.com/MrWong99/Glyphoxa/internal/web"
	"github.com/MrWong99/Glyphoxa/internal/websearch"
	"github.com/MrWong99/Glyphoxa/internal/wirenpc"
	"github.com/MrWong99/Glyphoxa/internal/worldmap"
	"github.com/MrWong99/Glyphoxa/pkg/tool"
	"github.com/MrWong99/Glyphoxa/pkg/voice/address"
	"github.com/MrWong99/Glyphoxa/pkg/voice/embeddings"
	llmgemini "github.com/MrWong99/Glyphoxa/pkg/voice/llm/gemini"
	"github.com/MrWong99/Glyphoxa/pkg/voice/safego"
	"github.com/MrWong99/Glyphoxa/pkg/voice/tts"
	ttselevenlabs "github.com/MrWong99/Glyphoxa/pkg/voice/tts/elevenlabs"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

// defaultMode is the process Mode when no -mode flag is given. Per ADR-0005 and
// ADR-0034 the self-host default is `all` (web + in-process voice) with startup
// auto-migrate: the operator's whole story is "point it at Postgres + provider
// keys, start it." An explicit -mode voice|web still overrides it (issue #282).
const defaultMode = "all"

func main() {
	// The Prometheus adapter is built first so its log-filter counter hooks can
	// feed the slog filter: A1 suppresses the benign disgo noise from the console
	// but preserves the information as glyphoxa_voice_dave_decrypt_errors_total
	// (observability.md §1 — "nothing is actually lost"), and #623 counts disgo's
	// rate-limited audio-send failures as glyphoxa_voice_audio_send_errors_total.
	metrics := observe.NewPrometheusRecorder()
	// Route recovered voice-goroutine panics without an explicit scope counter
	// into glyphoxa_voice_panics_total (#828).
	safego.SetDefaultRecorder(metrics.VoicePanic)

	// ADR-0032: mode-selected handler (JSON prod / text dev) replacing the old
	// hardcoded TextHandler/Info, with the disgo DAVE-decrypt noise filtered (A1).
	// slog.SetDefault routes ANY library on the default logger — not just disgo's
	// bot logger — through the same handler (observability.md §1.5).
	format := observe.ParseLogFormat(os.Getenv("GLYPHOXA_LOG_FORMAT"))
	log := observe.NewLogger(os.Stderr, format, slog.LevelInfo, observe.LogHooks{
		OnDAVEDecrypt:    metrics.DAVEDecryptHook(),
		OnAudioSendError: metrics.AudioSendErrorHook(),
	})
	slog.SetDefault(log)

	// Gateway IDENTIFY-budget observer (#486): registers the identify/resume
	// counters on the metrics registry and warns when one bot application's 24h
	// IDENTIFYs cross the configured threshold (default 500, below Discord's
	// 1000/token/24h token-reset limit). Attached to the standing presence client
	// and to per-cycle voice clients below.
	gatewayBudget := observe.NewGatewayBudget(metrics.Registry(), gatewayIdentifyWarnThreshold(os.Getenv), log)

	// `migrate` and `seed` are subcommands with their own argument grammar,
	// dispatched before flag parsing. `voice`, `web`, and `all` are the Modes
	// (ADR-0005). The default Mode is now `all` (ADR-0005/ADR-0034 self-host
	// target, issue #282): a bare `glyphoxa` boots web + the in-process voice
	// loop with startup auto-migrate. An explicit -mode voice|web still wins, and
	// voice mode continues to demand -guild/-channel (requireVoiceTarget).
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "migrate":
			if err := RunMigrate(context.Background(), os.Args[2:]); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			return
		case "seed":
			if err := RunSeed(context.Background(), log, os.Args[2:]); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			return
		case "export":
			if err := RunExport(context.Background(), os.Args[2:]); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			return
		case "backup":
			if err := RunBackup(os.Args[2:], os.Stdin, os.Stdout); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			return
		case "convert":
			if err := RunConvert(context.Background(), os.Args[2:]); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			return
		case "billing":
			if err := RunBilling(context.Background(), os.Args[2:]); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			return
		case "user":
			if err := RunUser(context.Background(), os.Args[2:]); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			return
		case "version":
			runVersion(os.Stdout)
			return
		}
	}

	mode := flag.String("mode", defaultMode, "process mode: voice|web|all")
	var cfg wirenpc.Config
	flag.StringVar(&cfg.Guild, "guild", "", "Discord guild (server) snowflake ID")
	flag.StringVar(&cfg.Channel, "channel", "", "Discord voice channel snowflake ID")
	// The voice loop's env knobs: streaming STT (ADR-0042) and keyterms (#701) on
	// by default, the Campaign Language hint and the TTS websocket transport
	// (#702) opt-in. See applyVoiceEnv.
	applyVoiceEnv(&cfg, os.Getenv, log)
	// The deployment-default LLM (#702), read once for every Mode: the session
	// Config carries it to the voice loop, and runWeb hands the same value to the
	// off-session engines and the Configuration RPCs.
	if err := applyLLMDefault(&cfg, os.Getenv, log); err != nil {
		log.Error("invalid deployment-default LLM", "err", err)
		os.Exit(1)
	}
	// The privacy-policy page the Bot links from its Voice Session transcription
	// disclosure (#519). Shared by voice/web/all — the Manager copies it onto every
	// session Config it starts. Unset posts the disclosure without a link.
	cfg.PrivacyPolicyURL = privacyPolicyURL(os.Getenv)
	hardcoded := flag.Bool("hardcoded", false, "use the in-code NPC instead of loading from the database — no Postgres needed, for smoke-testing audio without a seeded DB")
	metricsAddr := flag.String("metrics-addr", ":9090", "address for the /metrics + /healthz + /readyz listener (all Modes; kept off the public web API port, ADR-0032); empty disables it")
	webAddr := flag.String("web-addr", ":8080", "address for the web/all-mode Connect RPC API listener (ADR-0039); observability is on -metrics-addr")
	flag.Parse()

	// Instrument per-cycle (owned) voice clients with the IDENTIFY-budget observer
	// (#486). In `all` mode the voice loop borrows the standing presence client
	// (instrumented in runWeb), so this only bites in standalone `voice` mode where
	// each cycle dials its own client; the borrow path leaves it unused.
	cfg.GatewayBudget = gatewayBudget

	logBuildInfo(log, *mode)

	switch *mode {
	case "voice":
		if err := runVoice(log, cfg, *hardcoded, metrics, *metricsAddr); err != nil {
			log.Error("voice mode exited with error", "err", err)
			os.Exit(1)
		}
	case "web":
		if err := runWeb(log, cfg, metrics, *webAddr, *metricsAddr, false); err != nil {
			log.Error("web mode exited with error", "err", err)
			os.Exit(1)
		}
	case "all":
		if err := runWeb(log, cfg, metrics, *webAddr, *metricsAddr, true); err != nil {
			log.Error("all mode exited with error", "err", err)
			os.Exit(1)
		}
	default:
		fmt.Fprintf(os.Stderr, "unknown mode %q (one of voice|web|all)\n", *mode)
		os.Exit(2)
	}
}

// newTracedPool opens a pgxpool with the storage QueryTracer attached, so every
// query the pool runs feeds glyphoxa_db_query_seconds under its bounded
// statement family (#605, ADR-0032). Used for the three LONG-LIVED server pools
// (voice node, voice worker, web) — the CLI one-shots (seed/billing/export/user)
// stay untraced: they run once and exit, with no /metrics to scrape.
func newTracedPool(ctx context.Context, dsn string, rec storage.QueryMetrics) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("parse db dsn: %w", err)
	}
	cfg.ConnConfig.Tracer = storage.NewQueryTracer(rec)
	return pgxpool.NewWithConfig(ctx, cfg)
}

// armFlightRecorder arms the #607 execution-trace recorder if
// GLYPHOXA_FLIGHT_TRACE_THRESHOLD_MS says so (off by default) and returns the
// shutdown func, so a caller writes `defer armFlightRecorder(log, metrics)()`.
// It is called from EVERY entrypoint that hosts the voice hot path — the
// standalone node, the claim-plane worker and `all` mode — and from none that
// does not: a web-only replica records no response_latency span, so arming it
// there would buy nothing for ~1-2% CPU.
//
// Call it at boot, before anything starts a bus subscriber: that ordering is
// what makes [observe.PrometheusRecorder.SetResponseLatencyHook]'s plain field
// safe. The returned func is a no-op when the recorder is off.
func armFlightRecorder(log *slog.Logger, metrics *observe.PrometheusRecorder) func() {
	fr := observe.StartFlightRecorder(os.Getenv, log)
	if fr == nil {
		return func() {}
	}
	metrics.SetResponseLatencyHook(fr.LatencyBreach)
	return fr.Close
}

// runVoice resolves runtime credentials from the environment, builds the live
// NPC voice loop, and runs it until SIGINT/SIGTERM. Credentials are never
// compiled in: DISCORD_BOT_TOKEN, plus the provider keys the STT/TTS/LLM
// adapters read from their own env vars / keyring (the encrypted provider_config
// credential is the web-app BYOK path, not the self-host voice path).
//
// By default the NPC's Persona/Voice/identity load from Postgres
// ($GLYPHOXA_DATABASE_URL) via the task-#5 path. The -hardcoded escape hatch
// uses the in-code NPC instead, so audio can be smoke-tested without a seeded DB.
//
// metrics is the process Prometheus adapter; when metricsAddr is non-empty a
// metrics-only /metrics listener is served for its lifetime (ADR-0032 §2.3,
// voice mode). The single adapter satisfies both recorder interfaces, so it
// drives the hot-path plumbing counters (Config.Metrics → Manager) AND the
// orchestrator stage/turn latency + provider series (Config.StageMetrics →
// buildConversation: the bus subscriber + the agenttool provider adapter).
func runVoice(log *slog.Logger, cfg wirenpc.Config, hardcoded bool, metrics *observe.PrometheusRecorder, metricsAddr string) error {
	// #491 (ADR-0057): -mode voice WITHOUT -guild/-channel and WITH a database is
	// the claim-plane worker — DB-driven assignment, no static target flags. WITH
	// -guild/-channel (or -hardcoded) it stays the legacy standalone node below,
	// byte-for-byte unchanged.
	if !hardcoded && cfg.Guild == "" && cfg.Channel == "" && databaseURL() != "" {
		return runVoiceWorker(log, cfg, metrics, metricsAddr)
	}

	cfg.Token = os.Getenv("DISCORD_BOT_TOKEN")
	if cfg.Token == "" {
		return fmt.Errorf("DISCORD_BOT_TOKEN is not set")
	}
	if err := requireVoiceTarget(cfg); err != nil {
		return err
	}
	cfg.Logger = log
	// Inject the recorder into the pipeline; without this the live Manager + stage
	// recorders get the nil zero-value and every glyphoxa_voice_* series stays
	// empty except the DAVE counter and the process collectors.
	cfg.Metrics = metrics
	cfg.StageMetrics = metrics
	cfg.MediaStallWindow = voiceMediaStallWindow(os.Getenv) // #633
	defer armFlightRecorder(log, metrics)()                 // #607

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// -hardcoded runs with no DB: no pool, and the readiness probe is nil
	// (always-ready — see observe.ReadinessProbe). The default path resolves the
	// DSN and opens ONE pgxpool that serves BOTH the /readyz probe (pool.Ping) and
	// the NPC load inside RunFromDB — the voice node no longer opens a separate
	// standalone readiness handle alongside RunFromDB's own pool (issue #77).
	if hardcoded {
		if metricsAddr != "" {
			observe.NewMetricsServer(metricsAddr, metrics, nil, log).Start(ctx)
		}
		return wirenpc.Run(ctx, cfg)
	}

	dsn := databaseURL()
	if dsn == "" {
		return fmt.Errorf("voice mode loads the NPC from the DB by default; set $GLYPHOXA_DATABASE_URL (or $DATABASE_URL), or pass -hardcoded to use the in-code NPC")
	}

	pool, err := newTracedPool(ctx, dsn, metrics)
	if err != nil {
		return fmt.Errorf("voice: open db pool: %w", err)
	}
	defer pool.Close()

	if metricsAddr != "" {
		observe.NewMetricsServer(metricsAddr, metrics, observe.ReadinessProbe(pool.Ping), log).Start(ctx)
	}

	// The BYOK credential cipher (ADR-0004) is best-effort, mirroring runWeb: a
	// self-host voice node with no $GLYPHOXA_SECRET still runs on the seeded "env"
	// placeholder configs (which resolve to the adapters' env vars — today's
	// behavior). A real saved key WITH no cipher is the only failure, and
	// RunFromDB surfaces it clearly (issue #69) rather than silently using ENV.
	cipher, err := appCipher()
	if err != nil {
		log.Warn("provider credential decryption is disabled; the voice loop will "+
			"use env-var API keys unless a saved BYOK key requires $GLYPHOXA_SECRET", "err", err)
		cipher = nil
	}

	// ADR-0031 fail-fast: verify the schema is current BEFORE any other DB query.
	// The campaign resolution below is now the first query this entrypoint makes, so
	// the stale-schema guard has to run ahead of it — otherwise a fresh, unmigrated
	// DB yields a raw "relation campaign does not exist" instead of the actionable
	// `migrate up` message. RunFromDB re-checks (it is the invariant for all its
	// callers, incl. the in-proc all-mode runner), but this early check keeps the
	// ordering correct for the standalone path (#323).
	if err := wirenpc.EnsureSchemaCurrent(ctx, dsn); err != nil {
		return err
	}

	// Resolve the campaign this standalone voice node voices BEFORE handing off to
	// RunFromDB (#323): the loop is campaign-scoped now, so it needs the bound
	// Active Campaign in cfg.CampaignID. This node has no logged-in operator ctx, so
	// it applies the same durable→recent policy the web tier's resolveActiveCampaign
	// uses (minus the live-session step, which no standalone boot has): the sole
	// operator's /glyphoxa use selection first, else the most-recently-created
	// campaign — so the standalone node and all-mode voice the SAME campaign. A
	// fresh, empty DB fails loudly with an actionable message.
	st := storage.New(pool)
	active, err := resolveStandaloneCampaign(ctx, st)
	if err != nil {
		return err
	}
	cfg.CampaignID = active.ID

	// Butler GM-only voice-address gate (#280, ADR-0024): arm the previously
	// nil/fail-open standalone gate from the shared GM identity (ADR-0055) —
	// see [armVoiceGMGate]. Note one deliberate side effect of arming: an
	// UNATTRIBUTED (empty-SpeakerID) utterance naming the Butler no longer
	// routes — the armed gate fails closed on an empty SpeakerID (ADR-0024),
	// where the old nil gate let it through.
	// On an `allowlist` deployment only an ADMITTED operator is GM (ADR-0065).
	// Like the voice worker this node reads the posture and the Platform Admin
	// list the web tier records — live, not once at boot — and requires
	// nothing while neither was recorded ([workerAccessPolicy]).
	installWorkerAccessPolicy(st, devMode(os.Getenv), os.Getenv)
	cfg.GMSpeaker = armVoiceGMGate(ctx, st, os.Getenv, log)

	// Standalone voice mode wires no knowledge-Tool sources (cfg.ToolDeps stays
	// zero): the transcript_search / kg_query built-ins are still registered and
	// grantable, but a call reports "unavailable in this mode" rather than reading
	// the DB (#296). Only the web/all boot builds the adapter (over the session
	// Manager). Log it once so an operator who granted an NPC a knowledge Tool and
	// runs a pure `-mode voice` node knows why it stays silent.
	log.Info("standalone voice mode: knowledge Tools (transcript_search, kg_query) are unavailable; run -mode all or web to enable them")

	// Idle Close (ADR-0061) for the standalone node. It has no session Manager, so
	// there is no voice_sessions row to stamp an end_reason onto — the close is a
	// ctx cancel plus a log line, which is exactly what "end this process's one
	// session" means here. The Guard, its policy and its enrollment are otherwise
	// identical to the Manager-backed paths, so a self-host node running a single
	// static channel gets the same protection the fleet does.
	runCtx, closeSession := context.WithCancel(ctx)
	defer closeSession()
	idlePolicy := voiceIdleClosePolicy(os.Getenv)
	warnIdleClosePolicy(idlePolicy, log)
	guard := idleclose.New(idlePolicy, log)
	go guard.Run(runCtx)
	if h := guard.Enroll(cfg.CampaignID.String(), func(reason string) {
		log.Warn("standalone voice mode: closing the Voice Session on an Idle Close policy breach", "reason", reason)
		closeSession()
	}); h != nil {
		defer h.Release()
		cfg.Activity = h.Mark
		cfg.ConnectCycle = h.CycleStarted
		cfg.MediaSuspect = h.MediaSuspect // #633: dead media path ≠ quiet table
		// This node has no commit step — the session is live the moment RunFromDB
		// runs — so admit it to the sweep as soon as the config carries its marks.
		h.Activate()
	}

	err = wirenpc.RunFromDB(runCtx, cfg, pool, cipher)
	// A cancelled runCtx with the OUTER ctx still live is this node's Idle Close, not
	// a shutdown: RunFromDB returns nil there (runWithReconnect treats a cancelled
	// ctx as a clean stop), and returning that nil would exit 0 as if SIGTERM had
	// arrived. That is the honest outcome for a policy stop, so say so plainly
	// rather than letting the exit code imply an operator asked for it.
	if err == nil && runCtx.Err() != nil && ctx.Err() == nil {
		log.Info("standalone voice mode: the Voice Session was closed by the Idle Close policy; exiting")
	}
	return err
}

// runVoiceWorker is the -mode voice claim-plane worker (#491, ADR-0057): instead
// of a single static guild/channel it polls the voice_session_intents table,
// claims the oldest pending intent (FOR UPDATE SKIP LOCKED, ADR-0049), runs it
// through the tenant-aware Manager (#488) over the per-Tenant Discord client
// registry (#489), heartbeats while live, and finishes the row on end. No
// mid-session takeover (ADR-0006): a stale heartbeat marks the claim dead and the
// Tenant restarts. SIGTERM stops claiming and drains live sessions cleanly within
// the window. The voice role reads $GLYPHOXA_SECRET to decrypt BYOK Tenant tokens
// (ADR-0057 (d)).
//
// Interactions are dispatched by exactly ONE elected presence owner (#492,
// ADR-0057 (c)): every gateway session on the shared central token receives every
// INTERACTION_CREATE (P5), so with replicas > 1 each worker would otherwise handle
// the same slash command. The presence Registry boots INACTIVE and an OwnerElector,
// running beside the ClaimLoop on this same instanceID, flips it active only while
// this Instance holds the singleton presence_owner claim; a non-owner drops the
// duplicate events it still receives. Voice itself needs no such election — a pod
// holding no connection for a guild simply ignores that guild's voice events (P6).
func runVoiceWorker(log *slog.Logger, cfg wirenpc.Config, metrics *observe.PrometheusRecorder, metricsAddr string) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfg.Logger = log
	cfg.Metrics = metrics
	cfg.StageMetrics = metrics
	cfg.Token = os.Getenv("DISCORD_BOT_TOKEN")              // central-token fallback; BYOK tenants override per-session
	cfg.MediaStallWindow = voiceMediaStallWindow(os.Getenv) // #633
	defer armFlightRecorder(log, metrics)()                 // #607

	dsn := databaseURL()
	// ADR-0031: the worker never migrates (only -mode all does); verify the schema
	// is current and fail loud with the actionable message if behind.
	if err := wirenpc.EnsureSchemaCurrent(ctx, dsn); err != nil {
		return err
	}

	pool, err := newTracedPool(ctx, dsn, metrics)
	if err != nil {
		return fmt.Errorf("voice worker: open db pool: %w", err)
	}
	defer pool.Close()
	store := storage.New(pool)
	blobKeys, err := blobKeyring()
	if err != nil {
		return fmt.Errorf("voice worker: %w", err)
	}
	warnPlaintextBlobs(log, blobKeys)
	blobStore := blob.NewPostgres(pool).WithKeyring(blobKeys)

	// The BYOK credential cipher (ADR-0004/0057 (d)): the voice role now decrypts
	// per-Tenant Bot tokens itself. Best-effort — a worker with no $GLYPHOXA_SECRET
	// still serves central-token Tenants on the env fallback.
	cipher, err := appCipher()
	if err != nil {
		log.Warn("provider credential decryption disabled; the worker serves only env-token tenants until $GLYPHOXA_SECRET is set", "err", err)
		cipher = nil
	}

	if metricsAddr != "" {
		observe.NewMetricsServer(metricsAddr, metrics, observe.ReadinessProbe(pool.Ping), log).Start(ctx)
	}

	// Worker-scoped boot reconciliation (#491, reviewer-flagged): a plain
	// ReconcileOrphanedVoiceSessions is process-blind — two workers booting would
	// close each other's live 'running' rows. Close ONLY rows whose owning intent
	// went terminal (a crashed worker's leftovers), never one an intent still holds
	// live. Required before replicas > 1 (#492).
	if n, err := store.ReconcileWorkerOrphanedVoiceSessions(ctx); err != nil {
		return fmt.Errorf("voice worker: reconcile orphaned sessions: %w", err)
	} else if n > 0 {
		log.Warn("voice worker: closed orphaned voice sessions behind terminal intents", "count", n)
	}

	instanceID := newVoiceInstanceID()
	log.Info("voice worker starting", "instance", instanceID)

	// ONE process bus; each session gets its own bus Forwarded onto this (#487).
	eventBus := voiceevent.NewBus()
	cfg.Bus = eventBus
	sessions := session.NewRegistry()

	// Effective Admission Mode (ADR-0055) drives the plan-allowance + platform-key
	// entitlement gates the session Manager applies at Start — the worker READS the
	// posture the web tier records; it does not record it. GM identity below does
	// NOT hang off this boot-time value ([workerAccessPolicy]).
	admission := auth.AdmissionAllowlist
	if res, aerr := resolveAdmissionMode(ctx, store, os.Getenv); aerr != nil {
		log.Warn("voice worker: resolve admission mode; defaulting to allowlist gates for the Voice Sessions and Planning Calls hosted here", "err", aerr)
	} else {
		admission = res.Effective
	}
	// Highlight clips count toward max_blob_bytes (ADR-0069 S3).
	blobStore = quotaBlobStore(blobStore, newPlanQuota(store, admission)).WithQuotaMetrics(metrics)

	// GM identity (ADR-0055): the per-Tenant Butler voice-address gate + transcript
	// GM labels. A failed load degrades to the env allowlist alone, never a boot
	// failure. On an `allowlist` deployment only ADMITTED operators are GM
	// (ADR-0065): the worker usually has no GLYPHOXA_OPERATOR_IDS, so the Platform
	// Admins — and the Admission Mode that decides whether a grant is needed at
	// all — come from what the web tier records, read live. Set before the store
	// is shared with anything concurrent.
	allow := installWorkerAccessPolicy(store, false, os.Getenv)
	gmID := auth.NewGMIdentity(store, allow, log)
	if err := gmID.Refresh(ctx); err != nil {
		log.Warn("voice worker: loading tenant-operator GM bindings failed; falling back to the allowlist", "err", err)
	}
	cfg.GMSpeaker = gmSpeakerGate(false, gmID.IsGM)
	keyEnt := entitlementForMode(admission, store)
	cfg.KeyEntitlement = keyEnt

	// Per-Tenant Discord client registry (#489): the standing client keyed by each
	// Tenant's resolved Bot token, plus the tenant command surface. The Registry
	// boots INACTIVE (#492): the OwnerElector below flips it active only while this
	// Instance wins the presence_owner election, so exactly one worker on the shared
	// central token dispatches each interaction (ADR-0057 (c)).
	gate := presence.NewGate(gmID, presence.NewStorageTenantResolver(store))
	reg := presence.NewRegistry(gate, log)
	reg.SetActive(false)
	// Audit Trail (ADR-0068): every slash command this Instance dispatches.
	auditRec := audit.NewRecorder(store, log, audit.WithMetrics(metrics))
	reg.SetAudit(auditRec)
	// Rate Limits (ADR-0069): a per-Discord-user slash command budget.
	slashLimiter, slashLimits := newRateLimiter(ctx, log, metrics)
	reg.SetLimiter(slashLimiter, slashLimits.Slash)
	reg.Register(presence.RollCommand(tool.NewDice()))
	reg.RegisterComponentHandler(presence.NewConsentButtons(store, blobStore, sessions, log).HandleComponent)
	clients := presence.NewClients(store, cipher, reg, cfg.Token, log)
	clients.SetGatewayBudget(cfg.GatewayBudget)
	clients.SetVoiceMetrics(cfg.Metrics) // #633: keepalive counters on the standing clients

	// The Manager's persistence deps (the buildVoiceDeps set, #491): the relay's
	// headless line writer/finalizer, the chunk writer, the Highlight saver, NPC
	// recall + KG-facts, the knowledge Tools, the durable Usage ledger, the
	// plan-allowance gate, and the per-Campaign speaker resolver. The relay is
	// headless here — no SSE mounts (ADR-0014 Hop-A stays deferred on the voice
	// tier); it exists only to persist transcript lines and finalize them at Stop.
	// The set is built by the SAME helper the web/all boot uses (#483) so the two
	// paths cannot drift; the worker has no dev mode, so dev is false.
	vd := buildVoiceDeps(store, cipher, metrics, log, keyEnt, admission, eventBus, sessions, blobStore, clients, gmID, false, cfg.LLMDefault)
	recapEngine, deps := vd.recapEngine, vd.deps

	// Start this Voice Instance's Idle Close watchdog (ADR-0061). One goroutine per
	// process, scoped to ctx so SIGTERM stops it before the drain; it returns at once
	// when the policy arms no check, so a deployment with Idle Close off runs no
	// ticker at all.
	go vd.idleGuard.Run(ctx)

	// NPC memory recall (#122): resolved once over the shared embeddings provider.
	// An unavailable provider leaves recall off (loud-but-non-fatal), exactly as in
	// the web/all boot. The provider and its model are kept for the Planning
	// Call's campaign search below; without them that search degrades to the
	// keyword Line search.
	var embedProvider embeddings.Provider
	var embedModel string
	if provider, model, err := embedworker.ResolveProvider(ctx, store); err != nil {
		log.Error("voice worker: embeddings provider unavailable; NPC memory recall disabled", "err", err)
	} else {
		embedProvider, embedModel = provider, model
		recaller := recall.New(provider, store, sessions, eventBus, metrics, log, recall.Config{
			Budget: envDuration(os.Getenv, "GLYPHOXA_RECALL_BUDGET", 0),
		})
		go recaller.Warm(ctx)
		context.AfterFunc(ctx, recaller.Close)
		// The Agents' recall and the Stand-ins' (ADR-0066), from the one recaller.
		withMemoryRecall(&deps, recaller)
	}

	// Planning Call (ADR-0074): in a split deployment the call is hosted here.
	// The Manager gets the runner all Mode gives it, built by the same
	// constructors over the same collaborators, and the claim loop below is
	// told to claim the offers the web tier writes. Both hang off
	// GLYPHOXA_PLANNING_CALL_PLANE: with it off this instance is given no
	// runner and claims no offer (it still sweeps the planning rows), and an
	// offer waits for another one.
	planningPlane := planningCallPlaneEnabled(os.Getenv)
	logPlanningCallPlane(log, os.Getenv)
	voiceSessionHolder := &sessionControlHolder{}
	voiceGxt := newGlyphoxaToolsService(store, newHeldSessionControlAdapter(store, voiceSessionHolder), cipher, keyEnt, vd.speakerResolver, blobStore)
	deps.Tools.GlyphoxaTools = voiceGxt.ToolRunner()
	if planningPlane {
		planEngine := newPlanningChatEngine(store, cipher, newCampaignSearch(store, log, embedProvider, embedModel),
			recapEngine, vd.offSession, metrics, log, keyEnt, cfg.LLMDefault,
			planchat.WithGlyphoxaTools(voiceGxt, true))
		deps.PlanningRun = newPlanningRunner(store, pool, cipher, planEngine, log)
	}

	runner := func(rctx context.Context, c wirenpc.Config) error {
		return wirenpc.RunFromDB(rctx, c, pool, cipher)
	}
	mgr := vd.newManager(store, runner, cfg, cipher, log, true, deps)
	voiceSessionHolder.Set(mgr)

	// The claim-plane session control (#491 review item 1): in WORKER mode
	// /glyphoxa start and end must NOT drive the Manager directly — that would run a
	// slash-started session with NO intent row (no heartbeat, the one-live-per-tenant
	// invariant false, IntentControl/archive guards blind, an unreconcilable crash
	// row). Route them through IntentControl so /glyphoxa start writes an intent this
	// same worker's loop claims (typically within one poll) and /glyphoxa end
	// requests the stop the loop honors — exactly the plane the web tier uses. The
	// live controls (mute/say) drive the LOCAL Manager when THIS worker hosts the
	// session, and otherwise RELAY through intentControl's voice_session_controls
	// queue (#503) to the hosting worker — so at replicas > 1 the presence owner
	// dispatching the interaction controls a session it does not host. search and
	// recap resolve their Active Campaign through intentControl (the pool-wide
	// Active), so they work regardless of which worker hosts the session; a
	// `voiced` recap speaks locally when this worker hosts the session and relays
	// via the ButlerControl otherwise.
	intentControl := session.NewIntentControl(store, log, voiceIntentControlConfig(os.Getenv))
	intentControl.SetScenes(store) // names a relayed Scene switch's result (ADR-0072)

	// Register the full tenant command surface (start/end/search/mute/say/recap/
	// standin/record), then seed the standing clients so the commands appear with
	// no session live.
	reg.Register(voiceWorkerCommands(mgr, store, intentControl, recapEngine, publicBaseURL(os.Getenv), recordingTTLFromEnv(os.Getenv))...)
	// Seed + reconcile the standing clients in the background (#642): Run ensures
	// every Tenant at once, and an unreachable Discord must not hold up the claim
	// loop below — a claimed session ensures its Tenant's client on demand.
	startPresence(ctx, clients)

	// Presence-owner election (#492, ADR-0057 (c)): runs beside the claim loop on the
	// SAME instanceID, flipping the Registry active only while this Instance owns the
	// singleton presence_owner row. It runs on its OWN context so the drain can
	// sequence its Release AFTER the Manager finishes its rows (below) — releasing
	// the owner claim is the LAST coordination write, so a survivor takes over
	// interaction dispatch only once this instance has cleanly wound its sessions
	// down.
	electorCfg := voicePresenceElectorConfig(os.Getenv)
	warnElectorCadence(electorCfg, log)
	elector := presence.NewOwnerElector(store, instanceID, reg.SetActive, log, electorCfg)
	electorCtx, electorStop := context.WithCancel(context.Background())
	electorDone := make(chan struct{})
	go func() { defer close(electorDone); elector.Run(electorCtx) }()

	// Run the claim loop until SIGTERM. It stops claiming on ctx cancel and drains
	// its live sessions cleanly (AC5). Drain order (ADR-0006/0057): stop claiming →
	// Manager Shutdown (Finish the live rows) → release the presence-owner claim →
	// close the standing clients. The Manager finishes its rows BEFORE the owner
	// claim is released so no survivor starts dispatching for this instance's guilds
	// mid-teardown.
	// The loop sweeps the planning rows (stale offers, settled calls) on every
	// instance; it claims offers only over a Manager with a Planning Call
	// runner, which the plane switch decided above.
	loop := newVoiceWorkerClaimLoop(store, mgr, instanceID, metrics, planningPlane, os.Getenv, log)
	drainVoiceWorker(
		func() { loop.Run(ctx) },
		mgr.Shutdown,
		func() { electorStop(); <-electorDone },
		clients.Close,
	)
	// Drain queued slash-command audit rows after clients stop dispatching,
	// before the deferred pool.Close (#749).
	auditRec.Shutdown()
	return nil
}

// startPresence seeds and then reconciles the standing Discord clients on
// their own goroutine and returns at once (#642). The seed opens one gateway
// per Bot token, and disgo retries an unreachable Discord for as long as it is
// allowed to: run synchronously it kept the web listener from binding (and a
// worker's claim loop from starting) for the whole outage.
func startPresence(ctx context.Context, clients *presence.Clients) {
	go clients.Run(ctx)
}

// voiceDeps is the buildVoiceDeps set (#491): the session Manager's
// construction-time Deps plus the collaborators the caller still wires
// individually — the recap engine (slash command + RPC consumers), the speaker
// resolver (Character CRUD invalidation hook), and the relay (SSE mounts +
// shutdown hook on the web tier).
type voiceDeps struct {
	recapEngine *recap.Engine
	// offSession is the process's ONE off-session metering seam (#658): built
	// here because the recap engine needs it, surfaced so the web tier hands
	// the SAME value to every other off-session paid call.
	offSession      *billing.OffSession
	speakerResolver *speaker.Resolver
	relay           *transcript.Relay
	deps            session.Deps
	// idleGuard is this Voice Instance's Idle Close watchdog (ADR-0061), already on
	// deps.IdleGuard. It is surfaced separately because it needs a context the
	// builder does not have: the caller starts its single goroutine with
	// `go vd.idleGuard.Run(ctx)` against the same ctx that scopes the process.
	idleGuard *idleclose.Guard
	// standInCampaigns is the Stand-in facts recaller's campaign lookup
	// (ADR-0066), already inside deps.StandInFacts and still unbound: newManager
	// points it at the Manager it builds.
	standInCampaigns *standInCampaigns
}

// buildVoiceDeps assembles the Manager's shared persistence collaborators — the
// recap engine, the per-Campaign speaker resolver (#281/#488), the headless
// transcript relay + chunk writer (#487), the Highlight saver (#308), KG-facts
// recall (#126), the knowledge Tools (#296), the Usage ledger (ADR-0054) and
// the plan-allowance gate (ADR-0055) — IDENTICALLY for the -mode voice worker
// and the web/all boot (#483), so the two paths cannot drift.
//
// Mode-specific seams stay with the caller: the web tier adds the relay's
// tenant scope + SSE mounts and the boot gauge seed, and each caller resolves
// Deps.Memory against its own embeddings-provider posture. clients may be nil
// (web-only mode): then no guild-name fallback, and Deps.Clients /
// Deps.GMSpeakerForTenant stay true nils — a typed-nil *presence.Clients would
// make the Manager panic at Start (#489), and web-only starts no sessions
// anyway. dev admits every speaker in the per-Tenant Butler GM overlay (#490,
// mirrors dev auto-auth); the worker has no dev mode and passes false.
func buildVoiceDeps(store *storage.Store, cipher *crypto.Cipher, metrics *observe.PrometheusRecorder, log *slog.Logger, keyEnt llmbuild.PlatformKeyEntitlement, admission auth.AdmissionMode, eventBus *voiceevent.Bus, sessions *session.Registry, blobStore blob.Store, clients *presence.Clients, gmID *auth.GMIdentity, dev bool, llmDefault llmbuild.DeploymentDefault) voiceDeps {
	// The one-shot recap Engine (#272), constructed ONCE so its consumers share
	// it: the /glyphoxa recap slash command (#273), the GenerateRecap RPC (#274,
	// web tier), and the recap knowledge Tool (Deps.Tools below). It reads
	// transcripts via the store, decrypts a BYOK LLM key with cipher, meters
	// usage into the process metrics — but never persists a recap (ADR-0040).
	// A recap no caller meters (the slash command, the RPC) is an off-session
	// paid call: gated on the plan allowance and ledgered through the seam.
	offSession := newOffSessionMetering(admission, store, log)
	if pa, ok := offSession.Allowance().(spend.PlanAllowance); ok && pa.Ceiling != nil {
		pa.Ceiling.Metrics = metrics
	}
	recapEngine := recap.NewEngine(store, cipher, offSession, metrics, log, recap.WithKeyEntitlement(keyEnt), recap.WithLLMDefault(llmDefault))

	// The speaker resolver (#281, E4) resolves a Speaker Lane snowflake to its
	// Character/GM display name for the relay + chunk prefix, falling back to the
	// Discord guild display name via the standing presence for an unmapped
	// speaker (web-only replicas have no presence: a true nil namer, generic
	// label). GM is the shared GM-identity checker (ADR-0055).
	var namer speaker.MemberNamer
	if clients != nil {
		namer = clients
	}
	speakerResolver := speaker.NewResolver(store, namer, gmID, log)

	// The transcript relay (issue #73, ADR-0040) subscribes to the process bus
	// once and reads each event's session from the session Registry (#487); the
	// Manager finalizes its writer queue on Stop (Deps.Transcript).
	relay := transcript.NewRelay(eventBus, sessions, store, log)
	relay.SetResolver(speakerResolver) // #281: resolve who/GM per line (nil-safe, off if unset)
	relay.SetMetrics(metrics)          // #612: SSE subscriber gauge + lagged-drop counter

	// The Transcript Chunk writer (#104, ADR-0011) folds utterances into
	// 3–6-utterance chunks written with embedding NULL (the async pipeline #116
	// fills them later). This CHUNK grain is independent of the relay's line
	// grain (ADR-0040).
	chunker := transcript.NewChunker(eventBus, sessions, store, metrics, log, transcript.ChunkerConfig{})
	chunker.SetResolver(speakerResolver) // #281: resolved name as each human line's chunk prefix

	// Knowledge Tools' read sources (#296, S1): storage-backed, UNCONDITIONAL —
	// no embeddings provider needed, so a keyless deployment still lets a granted
	// NPC recall the transcript and its own Node neighbourhood. SearchFacts drops
	// gm_private (ADR-0008).
	knowledgeAdapter := knowledge.New(store, store.PromptKG())

	// This Voice Instance's Idle Close watchdog (ADR-0061). Its policy is read from
	// the environment in the composition root; warnIdleClosePolicy surfaces a
	// configuration that will surprise the operator (a window short enough to end a
	// session over a coffee break, or the whole protection switched off).
	idlePolicy := voiceIdleClosePolicy(os.Getenv)
	warnIdleClosePolicy(idlePolicy, log)
	idleGuard := idleclose.New(idlePolicy, log)

	// Bound to the Manager once it exists (voiceDeps.newManager).
	standInCampaigns := &standInCampaigns{}

	deps := session.Deps{
		Registry:   sessions,
		Transcript: relay,
		Chunker:    chunker,
		// Session Highlights persistence (#308, ADR-0051): #307's detector Sink,
		// Begun/Finalized per session by the Manager. metrics feeds the persist-
		// outcome funnel next to the detector's classify counter.
		Highlights: highlight.NewSaver(store, blobStore, jobEnqueuer{store}, metrics, log),
		// Voice Session audio recordings (ADR-0081): chunked encrypted Ogg/Opus
		// blob storage + configurable retention TTL, wired identically for both
		// -mode voice workers and -mode all.
		BlobStore:    blobStore,
		RecordingTTL: recordingTTLFromEnv(os.Getenv),
		// Per-Campaign Speaker-Lane attribution (#488): the Manager rebinds
		// cfg.SpeakerName per Start with the session's Campaign so N concurrent
		// sessions each attribute user lines against their own roster.
		SpeakerNameForCampaign: func(campaignID uuid.UUID, speakerID string) string {
			return speakerResolver.Lookup(campaignID, speakerID).Name
		},
		// The transcript's GM label is scoped to the Campaign's Tenant: the Manager
		// announces that pair at Start so the label is right from the first line.
		SpeakerTenants: speakerResolver,
		// Process-wide cap on concurrent Voice Sessions (#488, ADR-0057 K).
		// Default 1; raising it >1 is soak-gated (#493, DAVE).
		MaxSessions: maxVoiceSessions(os.Getenv),
		// Idle Close (ADR-0061): the watchdog that ends a Voice Session which has
		// processed no audio for the Idle Close Window, churned through too many
		// connect cycles, or is the quietest session on a Voice Instance over its
		// resource ceiling. Built here so BOTH the -mode voice worker and the
		// web/`all` boot get it from the same helper and cannot drift.
		IdleGuard: idleGuard,
		// Durable Usage Ledger (ADR-0054): attribution only; gating stays with the
		// spend meter (ADR-0046).
		Usage: store,
		// Index this session's mentions when it ends (#545). An enqueue, not the
		// work — the matching runs on the job runner.
		Appearances: appearanceIndexer{jobEnqueuer{store}},
		// Write each player's Session Journal when the session ends (ADR-0066).
		// An enqueue too: the model call runs on the web tier's job runner.
		Journals: journalScheduler{jobEnqueuer{store}},
		// The Stand-in track (ADR-0066): its storage, its channel notices and the
		// facts a Stand-in speaks from. The notifier is a true nil without Discord
		// clients, and the Manager then refuses to switch a Stand-in on.
		StandIns:      standInStore{store},
		StandInNotice: newStandInNotifier(clients),
		// The Scene a live switch snapshots (ADR-0072), plus automatic Discord
		// backdrop posting on live Scene switches (ADR-0072 amendment).
		Scenes:         store,
		SceneAnnouncer: scenebackdrop.NewDiscordAnnouncer(store, blobStore, cipher, os.Getenv("DISCORD_BOT_TOKEN"), log),
		StandInFacts:   standin.NewFacts(standInStore{store}, standInCampaigns.campaignOf, log),
		// Monthly plan-allowance gate (ADR-0055 gate (b)): store-backed only in
		// `open` Admission Mode; nil (a no-op) in allowlist mode. The SAME gate
		// the off-session seam holds, so the Platform Spend Ceiling (#685) is one
		// instance per process.
		Allowance: offSession.Allowance(),
		// NPC KG-facts recall (#126, ADR-0008): UNCONDITIONAL — needs only the
		// process store, never the embeddings provider.
		Facts: kgfacts.New(store.PromptKG(), metrics, log, kgfacts.Config{}),
		// Where the party is (#540, ADR-0060): one clause in the VOLATILE Hot Context
		// tail, read per turn from the session's Party Marker. Storage-backed and
		// unconditional, like Facts — it needs no provider.
		Location: worldmap.NewLocator(store, log),
		Tools: tool.Deps{
			Transcripts: knowledgeAdapter,
			KG:          knowledgeAdapter,
			KGW:         knowledgeAdapter,
			Recap:       knowledge.NewRecap(recapEngine, store),
			// locate_entity / whats_nearby (#539, ADR-0060). Without this the Tools are
			// registered — the grant editor's catalog is mode-independent — but every
			// call returns "unavailable", and an error is exactly what makes a model
			// invent a location.
			Spatial: worldmap.NewSpatialAdapter(store),
		},
	}
	// The Butler's web search (ADR-0071), wired here so the -mode voice worker and
	// the web/`all` boot cannot drift. GLYPHOXA_WEB_SEARCH_BACKEND=off leaves both
	// seams unset: the Tool stays registered (the catalog is mode-independent) but
	// is offered to no one. An unknown value is OFF and logged, never fatal.
	searchBackend, err := webSearchBackend(os.Getenv)
	if err != nil {
		log.Error("GLYPHOXA_WEB_SEARCH_BACKEND is not a known backend; the Butler's web search stays off", "err", err)
	}
	if ws := newWebSearch(searchBackend, store, cipher, keyEnt, log); ws != nil {
		// Assigned only when non-nil: a typed-nil *websearch.Service in the
		// tool.WebSearcher interface would pass the Tool's nil check and panic on
		// the first search.
		deps.Tools.WebSearch = ws
		deps.WebSearchAvailable = ws.Available
	}
	if clients != nil {
		// Per-tenant Discord client registry (#489): every manager-started Voice
		// Session borrows the standing client keyed by its own Tenant's resolved
		// Bot token.
		deps.Clients = clients
		// Per-Tenant Butler GM-address gate (#490, ADR-0055): the Manager overlays
		// cfg.GMSpeaker per Start with the session's Tenant, so a Tenant A operator
		// is not GM in a Tenant B session.
		deps.GMSpeakerForTenant = func(tenantID uuid.UUID, discordUserID string) bool {
			if dev {
				return true
			}
			return discordUserID != "" && gmID.IsGMInTenant(tenantID, discordUserID)
		}
		// Planning Call (ADR-0074): who is heard is the Tenant's own operator,
		// without the Platform Admin override of the gate above.
		deps.PlanningSpeakerForTenant = planningGMPredicate(dev, gmID.IsOperatorOfTenant)
	}
	return voiceDeps{recapEngine: recapEngine, offSession: offSession, speakerResolver: speakerResolver, relay: relay, deps: deps, idleGuard: idleGuard, standInCampaigns: standInCampaigns}
}

// newWebSearch builds the Butler's web-search Service for a backend choice
// (ADR-0071), or nil when the deployment switched web search off.
//   - "auto" (default): Gemini Google Search grounding first, falling back to
//     Anthropic server-side web search when no Gemini key resolves.
//   - "gemini": Gemini Google Search grounding only.
//   - "anthropic": Anthropic server-side web search only.
//
// Usage is metered through the Voice Session's own recorder (found on the
// call's context), so the Service holds no recorder of its own.
func newWebSearch(backend websearch.Backend, store providerConfigReader, cipher *crypto.Cipher, keyEnt llmbuild.PlatformKeyEntitlement, log *slog.Logger) *websearch.Service {
	switch backend {
	case websearch.BackendOff:
		return nil
	case websearch.BackendGemini:
		return websearch.New(
			websearch.NewGemini(),
			newWebSearchKeysFor(llmgemini.ProviderID, llmgemini.APIKeyEnv, store, cipher, keyEnt),
			log,
		)
	case websearch.BackendAnthropic:
		return websearch.New(websearch.NewAnthropic(), newWebSearchKeys(store, cipher, keyEnt), log)
	default: // BackendAuto
		return websearch.NewMulti(log,
			websearch.BackendEntry{
				Provider: websearch.NewGemini(),
				Keys:     newWebSearchKeysFor(llmgemini.ProviderID, llmgemini.APIKeyEnv, store, cipher, keyEnt),
			},
			websearch.BackendEntry{
				Provider: websearch.NewAnthropic(),
				Keys:     newWebSearchKeys(store, cipher, keyEnt),
			},
		)
	}
}

// drainVoiceWorker runs the -mode voice worker to SIGTERM and then tears it down in
// the ONE correct order (#492, ADR-0006/0057): run blocks claiming the plane and
// serving until ctx cancel; then stopClaimingAndFinish (the Manager's Shutdown)
// Finishes every live intent row; then releaseOwner drops the presence-owner claim;
// then closeClients tears the standing Discord clients down. The owner claim is the
// LAST coordination write before the clients go — a survivor must not begin
// dispatching interactions for this instance's guilds until its sessions are wound
// down, so releaseOwner strictly follows stopClaimingAndFinish. Extracted from
// runVoiceWorker so this ordering is unit-testable without a live DB or Discord.
func drainVoiceWorker(run, stopClaimingAndFinish, releaseOwner, closeClients func()) {
	run()
	stopClaimingAndFinish()
	releaseOwner()
	closeClients()
}

// ensureSchemaReady runs the boot schema preflight for the web/all entrypoint
// (ADR-0031). In `all` Mode (withVoice) it auto-applies the embedded migrations
// under the advisory lock — the self-host "start it and go" story (ADR-0034). A
// web-only replica (withVoice false) never migrates: it only verifies the schema
// is current and returns the actionable `migrate up` error if behind, so N web
// replicas can never race the migration and a behind DB fails the boot loudly
// instead of surfacing raw "relation does not exist" at first query.
func ensureSchemaReady(ctx context.Context, dsn string, withVoice bool) error {
	if withVoice {
		return autoMigrate(ctx, dsn)
	}
	// Web-only: verify, never migrate. The wrap keeps a stable checkpoint marker
	// while preserving the storage layer's verbatim actionable `migrate up`
	// message via %w.
	if err := wirenpc.EnsureSchemaCurrent(ctx, dsn); err != nil {
		return fmt.Errorf("schema preflight: %w", err)
	}
	return nil
}

// requireVoiceTarget enforces that explicit voice mode names BOTH a Discord
// guild and a voice channel (issue #282, AC3): the default Mode flipped to `all`,
// but a standalone voice node still has no way to pick a channel on its own, so
// -guild and -channel remain mandatory. `all` mode sources them per-session from
// the saved deployment config instead and never calls this.
func requireVoiceTarget(cfg wirenpc.Config) error {
	if cfg.Guild == "" || cfg.Channel == "" {
		return fmt.Errorf("-guild and -channel are required for voice mode")
	}
	return nil
}

// standaloneCampaignResolver is the narrow store surface the standalone voice
// node's Active-Campaign resolution reads (#323): the single operator's durable
// /glyphoxa use selection, and the most-recently-created campaign fallback.
// *storage.Store satisfies it; the ordering test injects a fake.
type standaloneCampaignResolver interface {
	GetOperatorActiveCampaign(ctx context.Context) (storage.Campaign, error)
	GetActiveCampaign(ctx context.Context) (storage.Campaign, error)
}

// resolveStandaloneCampaign applies the durable→recent Active-Campaign policy for
// a boot with no logged-in operator context (the standalone voice node, #323). It
// mirrors the web tier's resolveActiveCampaign (internal/rpc) minus the live
// Voice Session step — a standalone boot has none: the sole operator's durable
// selection wins, else the most-recently-created campaign, else an actionable
// no-campaign error (never a silent fall back to the seed roster).
func resolveStandaloneCampaign(ctx context.Context, store standaloneCampaignResolver) (storage.Campaign, error) {
	c, err := store.GetOperatorActiveCampaign(ctx)
	if err == nil {
		return c, nil
	}
	if !errors.Is(err, storage.ErrNotFound) {
		return storage.Campaign{}, fmt.Errorf("voice: resolve durable active campaign: %w", err)
	}
	c, err = store.GetActiveCampaign(ctx)
	if err == nil {
		return c, nil
	}
	if errors.Is(err, storage.ErrNotFound) {
		return storage.Campaign{}, fmt.Errorf("voice mode: no Active Campaign to voice; create a campaign in the web UI, select one with /glyphoxa use, or run `glyphoxa seed` to install the demo campaign")
	}
	return storage.Campaign{}, fmt.Errorf("voice: resolve active campaign: %w", err)
}

// runWeb is the web/all-mode entrypoint (ADR-0039). It resolves the required DB
// DSN, opens a pgxpool-backed storage.Store, and runs two listeners until
// SIGINT/SIGTERM: the public Connect API (CampaignService) on webAddr, and the
// metrics + k8s probes (/metrics, /healthz, /readyz) on the separate internal
// metricsAddr — so the actuator endpoints stay off the public API surface.
//
// When withVoice is set (-mode=all) the process drives the voice loop in-process
// via the SessionManager (ADR-0039): the Session screen starts/stops it, the
// loop is not run at boot, and SIGTERM stops both the web tier and any active
// session. A web-only run (withVoice false) still serves SessionService but
// rejects Start — it does not drive the loop. The single Prometheus recorder
// feeds both halves.
func runWeb(log *slog.Logger, cfg wirenpc.Config, metrics *observe.PrometheusRecorder, webAddr, metricsAddr string, withVoice bool) error {
	// Boot preflight (ADR-0041, issue #112): a web/all-Mode Web Instance with no
	// usable login must fail loud, not look healthy. Unless the GLYPHOXA_DEV_MODE
	// opt-out is set, the three DISCORD_OAUTH_* vars AND a non-empty operator
	// allowlist are mandatory; requireWebEnv names every missing one. Run before
	// opening the pool so a mis-configured deploy fails fast. Dev-mode skips this
	// and instead auto-authenticates on a forced loopback bind (below).
	dev := devMode(os.Getenv)
	// The env half of the Admission Mode switch (ADR-0055) parses BEFORE the
	// preflight: an unparsable posture refuses to boot even in dev mode (a
	// posture typo should never ship dark), and the preflight relaxes its
	// allowlist branches only on an EXPLICIT env `open`. The effective posture
	// (env, falling back to the DB record) resolves after the store opens.
	envAdmission, envAdmissionSet, err := admissionModeEnv(os.Getenv)
	if err != nil {
		return err
	}
	if !dev {
		if err := requireWebEnv(os.Getenv, envAdmissionSet && envAdmission == auth.AdmissionOpen); err != nil {
			return err
		}
	}

	dsn := databaseURL()
	if dsn == "" {
		return fmt.Errorf("web/all modes require a database; set $GLYPHOXA_DATABASE_URL (or $DATABASE_URL)")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Boot schema preflight (ADR-0031/ADR-0034): the self-host default `all` Mode
	// applies pending migrations at boot under the advisory lock, so a bare
	// `glyphoxa -mode all` — what `docker compose up` and `systemctl start` run —
	// reaches a current schema with no manual `migrate up` step (issue #282). A
	// web-only replica does NOT auto-migrate: it verifies the schema is current and
	// fails fast with an actionable message if behind, so N web replicas never race
	// the migration — the migrate hook / all-Mode owns it. Runs BEFORE the boot
	// sweep + any query below, which all need the schema present.
	if err := ensureSchemaReady(ctx, dsn, withVoice); err != nil {
		return fmt.Errorf("web: %w", err)
	}

	pool, err := newTracedPool(ctx, dsn, metrics)
	if err != nil {
		return fmt.Errorf("web: open db pool: %w", err)
	}
	defer pool.Close()
	store := storage.New(pool)
	// The blob seam (ADR-0048): the v1 Postgres bytea backend, shared by the Voice
	// process (Session Highlight clip writes) and the Web process (clip serve). Both
	// meet only through Postgres, never shared memory (#308).
	// Payloads are sealed in front of it (ADR-0073).
	blobKeys, err := blobKeyring()
	if err != nil {
		return fmt.Errorf("web: %w", err)
	}
	warnPlaintextBlobs(log, blobKeys)
	blobStore := blob.NewPostgres(pool).WithKeyring(blobKeys)
	go sealExistingBlobs(ctx, log, blobStore, blobKeys, blobSweepInterval)

	// Highlight voice replay (#310, Epic 8, ADR-0051): the clip loader the ClipReplay
	// reactor uses to resolve a ReplayRequested's blob KEY back into playable chunks
	// (ADR-0005 — the event never carries audio). It rides the base voice config the
	// Manager copies per session, so a live replay plays the promoted clip through the
	// session's outbound pump. Web-only mode never starts a session, so it stays inert.
	cfg.ClipReplayLoader = func(ctx context.Context, clipKey string) ([]tts.AudioChunk, error) {
		rc, _, err := blobStore.Get(ctx, clipKey)
		if err != nil {
			return nil, err
		}
		defer rc.Close()
		data, rerr := io.ReadAll(rc)
		if rerr != nil {
			return nil, rerr
		}
		return mixdown.DecodeWAV(data)
	}

	// The operator allowlist is parsed ONCE and shared by the boot sweep and the
	// GM-identity fallback below (one source of truth; dev mode usually has none).
	allow := auth.ParseOperatorAllowlist(os.Getenv("GLYPHOXA_OPERATOR_IDS"))

	// The EFFECTIVE Admission Mode (ADR-0055): env switch, falling back to the
	// DB-persisted posture, recorded back for visibility. GLYPHOXA_DEV_MODE
	// preempts Admission Mode entirely (dev auto-auth + loopback force are the
	// backstop) — the dev boot neither reads nor records the posture.
	admission := auth.AdmissionAllowlist
	var admissionRes admissionResolution
	if !dev {
		admissionRes, err = resolveAdmissionMode(ctx, store, os.Getenv)
		if err != nil {
			return err
		}
		admission = admissionRes.Effective
	} else if envAdmissionSet {
		log.Info("GLYPHOXA_DEV_MODE preempts Admission Mode: the admission switch is ignored on a dev instance (ADR-0055)")
	}
	// The Plan Limits on blob bytes (ADR-0069 S3), once the mode is known.
	blobStore = quotaBlobStore(blobStore, newPlanQuota(store, admission)).WithQuotaMetrics(metrics)
	if admission == auth.AdmissionOpen && allow.Len() == 0 {
		log.Warn("open admission with an EMPTY allowlist: this deployment has NO platform admins — " +
			"billing CLI parity and lock-down still work, but no web identity is platform-privileged (ADR-0055)")
	}

	// Platform Admin identity (ADR-0065): built ONCE here and handed to
	// everything that asks "is this person a Platform Admin" — the OAuth
	// callback, GetCurrentUser and the AdminService — so they cannot disagree.
	// The env list is its only source; on a dev instance the synthetic dev
	// operator counts too, so the Admin screen is reachable there.
	admins := auth.PlatformAdmins{Allowlist: allow, Dev: dev}
	// The same two facts, for the reads that hang off a Tenant's OPERATOR
	// rather than off a browser session — GM identity on Discord and the host
	// standing of a Campaign's guests (storage.AccessPolicy). Set before the
	// store is shared with anything concurrent.
	installWebAccessPolicy(store, dev, admission, allow)

	// Boot-time session sweep (ADR-0041 amendment, issue #184): the Platform
	// Admin list gates only NEW logins at the OAuth callback, so sessions
	// issued before the gate existed — or before a snowflake was removed —
	// would stay valid for up to 30 days. The list is parsed at boot, so a
	// restart is exactly when a change to it takes effect: revoke every session
	// whose owner is no longer admitted (including leftover GLYPHOXA_DEV_MODE
	// sessions). "Admitted" also means holding an Access Grant or being a
	// Campaign Guest (ADR-0065): those are managed from the web and revoked
	// there immediately, so the sweep spares them. Dev mode has no allowlist
	// and skips the sweep. The sweep SPLITS by Admission Mode (ADR-0055): in
	// `open` mode it must not run — it would log out every signup on every
	// restart — and revocation is suspension-based instead (users.suspended_at,
	// enforced per-request by AuthenticateSession). Flipping open -> allowlist
	// plus a restart therefore evicts every signup without a grant: the
	// deliberate lock-down escape hatch.
	if err := sweepAllowlistSessions(ctx, store, dev, admission, allow, log); err != nil {
		return err
	}
	// Expired-session and bridge pairing-code housekeeping (#643, #729): one
	// pass now, then daily, in every posture — allowlist, open and dev mode
	// alike. Rides the process signal ctx, so SIGTERM stops them.
	go purgeExpiredSessions(ctx, store, sessionPurgeInterval, log)
	go purgeExpiredPairingCodes(ctx, store, sessionPurgeInterval, log)

	// The Audit Trail (ADR-0068): one recorder for every entry point this
	// process serves — Connect mutations and plain mounts (the policy below),
	// sign-ins (the OAuth callback) and slash commands (the presence). Rows
	// carry client addresses, so they are purged after the retention window,
	// on the same daily cadence as expired sessions.
	auditRec := audit.NewRecorder(store, log, audit.WithMetrics(metrics))
	auditRetention := envDuration(os.Getenv, "GLYPHOXA_AUDIT_RETENTION", defaultAuditRetention)
	go purgeAuditEvents(ctx, store, auditRetention, sessionPurgeInterval, log)

	// Signup default plan (ADR-0055): resolved once here, preflighted FATALLY in
	// `open` mode — a bad slug must fail the boot, not every signup after OAuth.
	signupPlanSlug := strings.TrimSpace(os.Getenv("GLYPHOXA_SIGNUP_PLAN_SLUG"))
	// The Signup Throttle (ADR-0069) bounds open-mode foundings; its fallback
	// Plan is preflighted the same way.
	signups := signupPolicyFromEnv(os.Getenv)
	if !dev && admission == auth.AdmissionOpen {
		if err := signupPlanPreflight(ctx, store, signupPlanSlug); err != nil {
			return err
		}
		if err := signupThrottlePreflight(ctx, store, signupPlanSlug, &signups, log); err != nil {
			return err
		}
	}
	// Record the posture only now — AFTER the open-mode preflights — so a flip
	// to `open` that refuses to boot never becomes the deployment's recorded
	// state (a config revert then restores service without a manual override).
	// With it goes a copy of the Platform Admin list: the voice workers are
	// given neither and read both from here (storage.AccessPolicy.RecordedAdmins).
	if err := recordWebAccessPosture(ctx, store, dev, admissionRes, allow, log); err != nil {
		return err
	}

	// GM identity (ADR-0055, amending ADR-0050's allowlist-membership clause):
	// the tenant-operator binding union the env allowlist, snapshot-cached so the
	// three GM consumers below (Butler voice gate, slash-command gate, transcript
	// GM labels) never block on the DB. A failed boot load degrades to the
	// allowlist alone — never a boot failure.
	gmID := auth.NewGMIdentity(store, allow, log)
	if err := gmID.Refresh(ctx); err != nil {
		log.Warn("web: loading tenant-operator GM bindings failed; GM identity falls back to GLYPHOXA_OPERATOR_IDS alone until the next refresh", "err", err)
	}

	// Platform-key entitlement (ADR-0054 seam (a), ADR-0055, ADR-0065): the ONE
	// construction point every tenant-facing key resolution shares (voice
	// sessions, recap, image enrichment, and the RPC tier's provider-key
	// resolution via managementMounts). `allowlist` Admission Mode gates the env
	// fallback on the Tenant's Platform Keys switch (on for every Tenant that
	// predates it; a Platform Admin decides for everyone they admit). `open`
	// mode gates it on the subscription: only a tenant with an active
	// platform-key-source subscription may spend the deployment's env keys.
	keyEnt := entitlementForMode(admission, store)
	cfg.KeyEntitlement = keyEnt

	// The BYOK credential cipher (ADR-0004) is best-effort at boot: without
	// $GLYPHOXA_SECRET the web tier still serves (Configuration reads work), but
	// saving a provider key / Bot token fails loudly (CodeFailedPrecondition) —
	// the #44 keyless-degradation posture, not a hard boot failure.
	cipher, err := appCipher()
	if err != nil {
		log.Warn("provider credential encryption is disabled; saving keys in "+
			"Configuration will fail until $GLYPHOXA_SECRET is set", "err", err)
		cipher = nil
	}

	// Metrics + k8s probes (/metrics, /healthz, /readyz) listen on their OWN port
	// (metricsAddr), separate from the public web API — so they are scrapeable by
	// Prometheus and the kubelet but never exposed on the external API surface.
	// /readyz pings the request pool directly: the web tier owns its pool here
	// (unlike the voice node, whose live pool is unreachable from main, so it
	// needs a standalone handle).
	if metricsAddr != "" {
		observe.NewMetricsServer(metricsAddr, metrics, observe.ReadinessProbe(pool.Ping), log).Start(ctx)
	}

	// Base voice config for manager-driven sessions (ADR-0039): the Session screen
	// starts/stops the live loop in-process via the SessionManager. The base
	// Discord token is the env fallback (the deployment-shared Bot); a saved
	// deployment token (decrypted via cipher) overrides it per-session (#87). The
	// guild and voice channel are sourced per-session from the saved deployment
	// config, not these flags (#72). The credential-bridge keys (#69) are resolved
	// inside RunFromDB. enabled = withVoice: only `all` mode drives the loop — a
	// web-only replica answers GetSession (idle) but rejects Start.
	cfg.Token = os.Getenv("DISCORD_BOT_TOKEN")
	cfg.Logger = log
	cfg.Metrics = metrics
	cfg.StageMetrics = metrics
	cfg.MediaStallWindow = voiceMediaStallWindow(os.Getenv) // #633
	// #607: `all` mode drives the voice loop in-process, so it hosts the same
	// realtime hot path a voice pod does and arms the same diagnostic — which is
	// the self-host case that has no separate voice pod to arm instead. A web-only
	// replica records no SLO span and stays unarmed, whatever the env says.
	if withVoice {
		defer armFlightRecorder(log, metrics)()
	}
	// ONE process-wide event bus (issue #73, ADR-0014): set on the base config
	// BEFORE the Manager copies it, so the bus pointer flows through every
	// manager-started session (Manager.base → RunFromDB → connectAndServe) and
	// the SSE relay can subscribe once and observe events across reconnect cycles
	// and sessions. Created here so the same instance feeds both halves.
	eventBus := voiceevent.NewBus()
	cfg.Bus = eventBus

	// Standing Discord presence + slash-command surface (#102, ADR-0010
	// amendment): ONE boot-owned gateway client — shared with the voice Manager,
	// never a second connection per Voice Session — that registers /roll against
	// the configured Guild and answers it directly with the built-in Dice Tool,
	// surviving with no Voice Session active. Built only when this Instance drives
	// voice (`all` mode); a web-only replica runs no Bot. Declared at function
	// scope so the shutdown path below can Close it after the Manager drains.
	// The process-wide session Registry (#487, replacing the #448 View): the
	// process-wide bus consumers (relay, chunker, recall speculation) Resolve a
	// stamped event's session through it, the presence tape-consent buttons route
	// into a live session's bus by Campaign through it, and every Manager registers
	// itself in it (Deps.Registry). Hoisted above the presence block because the
	// ConsentButtons need it as their publisher. Pre-constructible (no Manager yet),
	// which is what lets the Manager's collaborators be built before the Manager.
	sessions := session.NewRegistry()

	var clients *presence.Clients
	var reg *presence.Registry
	if withVoice {
		// Butler GM-only voice-address gate (#280, ADR-0024): the per-session Butler
		// gate is now TENANT-scoped (#490) — the Manager overlays cfg.GMSpeaker per
		// Start from Deps.GMSpeakerForTenant (wired below), so a Tenant A operator is
		// not a GM in a Tenant B session. The base cfg.GMSpeaker stays the
		// deployment-wide label-only gate as a fallback for any non-manager path.
		// Dev mode admits every speaker (mirrors dev auto-auth).
		cfg.GMSpeaker = gmSpeakerGate(dev, gmID.IsGM)
		if !dev && gmID.Empty() {
			log.Warn("butler voice-address gate armed with no GM identity source (no tenant-operator binding, empty allowlist); Butler unaddressable by voice")
		}
		// Server-side interaction Gate (#490, ADR-0010): it resolves each interaction's
		// owning Tenant from its Guild (storage GetTenantIDByGuildID; since #483 a
		// guild_id has a single first-registrar-wins owner, the SAME authority the
		// member picker uses) and then
		// applies the per-Tenant GM rule, replacing #489's interim "any known Guild"
		// seam. A DM or an unknown Guild is cleanly rejected.
		gate := presence.NewGate(gmID, presence.NewStorageTenantResolver(store))
		reg = presence.NewRegistry(gate, log)
		reg.SetAudit(auditRec)
		// Rate Limits (ADR-0069): a per-Discord-user slash command budget.
		slashLimiter, slashLimits := newRateLimiter(ctx, log, metrics)
		reg.SetLimiter(slashLimiter, slashLimits.Slash)
		reg.Register(presence.RollCommand(tool.NewDice()))
		// Rollover-tape consent buttons (#306, ADR-0051): the disclosure message's
		// Consent/Revoke buttons write the presser's consent row and publish
		// TapeConsentChanged on the SAME process-wide bus the session Manager uses, so
		// a live tape arms or clears that Speaker's lane.
		// Rollover-tape consent buttons route into the live session's own bus via the
		// session Registry (#487): NewConsentButtons' publisher is the Registry, so a
		// press reaches the session running the button's Campaign (and, via Forward,
		// the process bus stamped) rather than broadcasting on the process bus.
		reg.RegisterComponentHandler(presence.NewConsentButtons(store, blobStore, sessions, log).HandleComponent)
		clients = presence.NewClients(store, cipher, reg, cfg.Token, log)
		// Instrument EVERY standing client the registry builds — one per distinct Bot
		// token, plus any rebuild — for the IDENTIFY-budget metrics (#486). Set before
		// the first EnsureAll (below) so the initial gateway opens already carry the
		// identify/resume listeners. The voice-cycle clients borrow these same
		// instrumented clients, so they need no per-cycle listeners (cfg.GatewayBudget
		// stays used only on the owned bench path).
		clients.SetGatewayBudget(cfg.GatewayBudget)
		clients.SetVoiceMetrics(cfg.Metrics) // #633: keepalive counters on the standing clients
		// The voice loop borrows the Tenant's standing client from the registry via
		// the session Manager's Deps.Clients (wired below), NOT a single shared
		// ClientProvider on the base config — a per-session start resolves the client
		// keyed by its own Tenant's Bot token. EnsureAll is deferred until after the
		// Manager is built: the GM session commands (#108), /glyphoxa search (#120)
		// and /glyphoxa mute/muteall (#211) all need the Manager, so they register
		// below and the single EnsureAll then registers the FULL command surface.
	}

	runner := func(rctx context.Context, c wirenpc.Config) error {
		return wirenpc.RunFromDB(rctx, c, pool, cipher)
	}
	// The Manager's collaborators below (transcript projectors, highlight saver,
	// recallers, knowledge Tools adapter) are its construction-time deps (#448),
	// built FIRST against the pre-constructed session Registry (declared above): the
	// bus consumers Resolve each event's session through it, and the Manager
	// registers itself in it at construction (Deps.Registry). A Manager cannot exist
	// without its deps already wired.

	// The Manager's construction-time deps (#448) and their shared collaborators
	// (the buildVoiceDeps set, #491) are assembled by the SAME helper the -mode
	// voice worker uses (#483) so the two boot paths cannot drift. Web-only seams
	// land right below: the relay's tenant scope (its SSE mounts are web-only),
	// the boot gauge seed, and the assist engine.
	vd := buildVoiceDeps(store, cipher, metrics, log, keyEnt, admission, eventBus, sessions, blobStore, clients, gmID, dev, cfg.LLMDefault)
	recapEngine, speakerResolver, relay, deps := vd.recapEngine, vd.speakerResolver, vd.relay, vd.deps

	// This process's Idle Close watchdog (ADR-0061), the same one the -mode voice
	// worker starts. In `all` Mode the voice loop runs here, so the watchdog belongs
	// here too; in web-only Mode no session ever starts, so it enrolls nothing.
	go vd.idleGuard.Run(ctx)

	// The on-demand campaign-creation assist Engine (#479) drafts NPC Personas
	// and linked Knowledge Graph entries from a GM prompt — strictly on button
	// press, preview-first. Same posture as the recap engine: BYOK key via
	// cipher, env fallback gated by keyEnt, usage metered but never cap-gated.
	//
	// Every off-session paid call in this process — assist, generated maps and
	// portraits, Highlight image/sound enrichment, voice previews, the planning
	// chat — is gated and ledgered through this ONE seam (#658, ADR-0054
	// amendment 2026-11-20).
	offSession := vd.offSession
	assistEngine := newAssistEngine(store, cipher, offSession, metrics, log, keyEnt, cfg.LLMDefault)

	// #439: the snapshot/SSE mounts are tenant-scoped — a session outside the
	// caller's Tenant is 404 (session → campaign → tenant), enforced before the
	// SSE stream opens. The guarded mount table below declares TenantRequired
	// to inject the tenant this check reads. Web-only: the worker mounts no SSE.
	relay.SetTenantScope(store.VoiceSessionInTenant)
	// A Campaign Guest is checked against their one Campaign instead
	// (ADR-0065): their request carries the host Tenant.
	relay.SetCampaignScope(store.VoiceSessionInCampaign)

	// Seed the backlog gauge from the DB at boot so it reads the true count before
	// the first chunk is written (idempotent Set-from-COUNT, ADR-0032). A read
	// failure logs and leaves the gauge at 0 rather than failing the boot.
	if n, err := store.CountUnembeddedChunks(ctx); err != nil {
		log.Warn("seed embedding-backlog gauge", "err", err)
	} else {
		metrics.SetEmbeddingBacklog(n)
	}

	// Resolve the process embeddings provider ONCE and share it across the two
	// consumers (#122): the async backfill worker (#116) drains the NULL-embedding
	// backlog, and the NPC memory recaller (#122) embeds utterances for Hot Context
	// retrieval. Resolving it twice would open two independent clients. A resolve
	// failure (an unsupported provider OR a config-read error) is loud-but-non-fatal
	// for BOTH: the backlog gauge exposes the permanent stall and NPC memory recall
	// stays disabled (AC6 — Agent turns behave exactly as before), rather than
	// crashing the process.
	// embedProvider is hoisted out of the resolve branch so the Knowledge Proposal
	// review surface's similarity hint (#300) can share the SAME resolved provider:
	// nil (an unsupported provider or a config-read error) leaves the hint on its
	// fulltext fallback, exactly as the backfill worker stalls loudly.
	// embedModel travels with it: the campaign search engine (#591) attributes
	// its query-embed spend estimate to the resolved (provider, model) pair.
	var embedProvider embeddings.Provider
	var embedModel string
	if provider, model, err := embedworker.ResolveProvider(ctx, store); err != nil {
		log.Error("embeddings provider unavailable; embedding backfill and NPC memory recall disabled", "err", err)
	} else {
		embedProvider = provider
		embedModel = model
		// Backfill worker (#116, ADR-0011): claims chunks written with embedding NULL,
		// embeds their text, and UPDATEs each row — draining the gauge toward zero and
		// making the chunks returnable by embedding-filtered retrieval. It needs only
		// the DB + provider (not the voice loop), so it runs in web AND all mode. It
		// rides the process signal ctx, so SIGTERM stops it and any in-flight provider
		// call aborts with the same context.
		go embedworker.New(store, provider, model, metrics, log, embedworker.Config{}).Run(ctx)

		// NPC memory recall (#122, ADR-0011/0042): one recaller over the shared
		// provider + the process store (ANN retriever, #119) + the session Registry
		// (the active Campaign) + the process bus (STTPartial speculation). Wired as
		// Deps.Memory so every manager-started session's Agent loops fill the
		// reserved Hot Context memory slot; a slow/unavailable path degrades
		// to no-memory within the turn budget. Bound to the run ctx — AfterFunc drops
		// the bus subscription and stops the speculator on shutdown. In web-only mode
		// the Manager starts no sessions, so the recaller stays dormant (bus idle)
		// apart from the one warm-up embed.
		// Set only in this branch so a keyless deployment leaves Memory a true nil
		// (recall off), never a typed-nil interface.
		recaller := recall.New(provider, store, sessions, eventBus, metrics, log, recall.Config{
			Budget: envDuration(os.Getenv, "GLYPHOXA_RECALL_BUDGET", 0),
		})
		go recaller.Warm(ctx)
		context.AfterFunc(ctx, recaller.Close)
		// The Agents' recall and the Stand-ins' (ADR-0066), from the one recaller.
		withMemoryRecall(&deps, recaller)
	}

	// Planning Call (ADR-0074): the Manager starts this runner for a call, in
	// `all` Mode only: a web-only replica drives no voice loop, so its own
	// Manager is given no runner and runs no call. (In a split deployment the
	// call is hosted by a Voice Instance, which builds the same runner in
	// runVoiceWorker; the web tier drives it through webSessionControl below.)
	// Its engine is built by the function the ChatService's is, over the same
	// collaborators, so a spoken exchange cannot drift from a typed one.
	voiceSessionHolder := &sessionControlHolder{}
	voiceGxt := newGlyphoxaToolsService(store, newHeldSessionControlAdapter(store, voiceSessionHolder), cipher, keyEnt, vd.speakerResolver, blobStore)
	deps.Tools.GlyphoxaTools = voiceGxt.ToolRunner()
	if withVoice {
		planEngine := newPlanningChatEngine(store, cipher, newCampaignSearch(store, log, embedProvider, embedModel),
			recapEngine, offSession, metrics, log, keyEnt, cfg.LLMDefault,
			planchat.WithGlyphoxaTools(voiceGxt, true))
		deps.PlanningRun = newPlanningRunner(store, pool, cipher, planEngine, log)
	}

	mgr := vd.newManager(store, runner, cfg, cipher, log, withVoice, deps)
	voiceSessionHolder.Set(mgr)
	// Mixed-deployment guard (#483 M3): -mode all must never share a database a
	// split (-mode web + -mode voice) deployment is driving — the broad reconcile
	// below would close live workers' rows and intent-less sessions would break
	// the one-live-per-tenant claim invariant. Read-only check, fatal on a hit;
	// BEFORE ReconcileOrphans so no live worker's row is ever touched.
	if withVoice {
		if err := guardAllModeMixedDeployment(ctx, store); err != nil {
			return err
		}
	}
	// Boot-time reconciliation (#143): close voice_sessions rows a previous run
	// left 'running' (crash / failed end-write). No loop is live yet, so every
	// such row is an orphan; done before the web tier serves so GetSession never
	// reports a dead session as live. Web-only mode skips inside (it owns no
	// rows). A failure here is a broken DB — fail the boot loudly.
	if err := mgr.ReconcileOrphans(ctx); err != nil {
		return fmt.Errorf("web: %w", err)
	}

	// Web-tier Voice-Session control (#491, ADR-0057): -mode all drives the
	// in-process Manager directly (byte-identical to today — NO intent rows). A
	// split -mode web tier instead drives the Postgres claim plane through
	// IntentControl: its StartSession writes a voice_session_intents row a -mode
	// voice worker claims and runs, and the live controls (mute, Stand-in, and the
	// Say, Direct and SpeakRecap Table Actions, ADR-0070) relay to that worker
	// through voice_session_controls (#503). A control the worker does not confirm
	// in time answers CodeUnavailable: Say, Direct and SpeakRecap with the reason
	// control_pending, mute and Stand-in without a reason. What has no relay
	// degrades, because that state lives in the worker, not here (the ADR-0057
	// consequence): the Highlight replay is refused with CodeFailedPrecondition,
	// and the muted-set and spend-meter reads answer empty (GetSession shows no
	// muted Agent and a zero spend). The choice pivots on withVoice: an all-mode
	// process owns the loop; a web-only one delegates to the plane.
	//
	// A Planning Call (ADR-0074) goes the same two ways: the Manager runs it in
	// all Mode, and a split web tier offers it on the claim plane for a Voice
	// Instance to host, reads its status from the row that instance beats, and
	// stops it through that row. GLYPHOXA_PLANNING_CALL_PLANE=off on the web tier
	// refuses new calls only.
	sessionCtl := webSessionControl(mgr, withVoice, store, log, os.Getenv, metrics)

	// Background job runner (#286, ADR-0049): one DB-backed generic runner over the
	// `job` table, safe across web/all replicas by construction (the claim is a
	// FOR UPDATE SKIP LOCKED, ADR-0039). It runs in web AND all mode (the
	// embedworker precedent), not standalone voice, and rides the process signal
	// ctx so SIGTERM stops it. No production kind is registered yet — Epic 8
	// Highlight enrichment is the first consumer (ADR-0049); embedworker stays
	// bespoke and recap/import stay synchronous RPCs. With an empty registry the
	// runner idles without touching the DB.
	jobRunner := jobs.New(store, metrics, log, jobs.Config{})
	registerWebJobHandlers(jobRunner, store, blobStore, cipher, keyEnt, offSession, metrics, assistEngine, log)
	go jobRunner.Run(ctx)

	// Boot-time retention backstop (#308, ADR-0051, the ReconcileOrphans/#184 spirit):
	// a crash between a session ending and the Saver scheduling its 7-day candidate
	// purge would strand those candidates. At boot — AFTER ReconcileOrphans above, so
	// crash-orphaned sessions count as ended and their candidates are swept THIS
	// boot, not the next — enqueue a purge for every ended session that has
	// candidates but no live purge job. Loud-but-non-fatal: a failure logs and boot
	// continues (the next boot retries).
	if err := highlight.SweepMissingCandidatePurges(ctx, store, jobEnqueuer{store}, log); err != nil {
		log.Warn("highlight purge backstop sweep failed at boot", "err", err)
	}

	// Boot-time enrichment reconciliation (#406, ADR-0043/0048/0049): the same
	// rows-are-the-source-of-truth backstop for image enrichment. It re-enqueues
	// enrichment for every promoted Highlight left imageless with no live enrich job
	// (recovering a crash between promote-commit and the enqueue), and drops image
	// blobs whose Highlight row is gone (the delete-vs-enrich orphan the RPC's
	// re-read window only shrinks). Loud-but-non-fatal: a failure logs and boot
	// continues, exactly like the purge backstop above.
	if err := highlight.SweepEnrichmentReconciliation(ctx, store, blobStore, jobEnqueuer{store}, log); err != nil {
		log.Warn("highlight enrichment reconciliation sweep failed at boot", "err", err)
	}

	// Boot-time Session Recording orphan blob sweep + hourly reconciliation/TTL
	// purge loop (ADR-0081): runs in web and all modes (never standalone voice).
	// RunPurgeLoop immediately reconciles crash-orphaned active recordings and
	// purges expired rows on boot, then repeats hourly (and sweeps orphan blobs
	// every 6h).
	recTTL := recordingTTLFromEnv(os.Getenv)
	if err := recording.SweepOrphanedBlobs(ctx, store, blobStore, log); err != nil {
		log.Warn("recording orphan blob sweep failed at boot", "err", err)
	}
	go recording.RunPurgeLoop(ctx, store, blobStore, recTTL, log)

	// Terminal job housekeeping (#827): prune done and dead job rows older than
	// retention (default 30d, overridable via GLYPHOXA_JOB_RETENTION) now and
	// then daily. Started after the boot reconciliation sweeps; safe across
	// replicas (the DELETE is idempotent) and rides the process signal ctx.
	jobRetention := envDuration(os.Getenv, "GLYPHOXA_JOB_RETENTION", defaultJobRetention)
	go pruneTerminalJobs(ctx, store, jobRetention, sessionPurgeInterval, log)

	if withVoice {
		// The GM admin/session commands (#108, ADR-0010): /glyphoxa use sets the
		// durable Active Campaign; start/end drive the SAME in-process Manager the
		// web Session screen uses, so the two surfaces share one session record and
		// never diverge (AC4). Registered here (not in the presence block above)
		// because they need the Manager, and BEFORE Ensure so they land in the one
		// per-Guild registration alongside /roll. /glyphoxa search (#120) joins them:
		// it resolves the Active Campaign through the SAME shared slash resolver
		// (resolveActiveCampaign over the store + Manager), so it can never diverge
		// from /glyphoxa start.
		reg.Register(allModeCommands(mgr, store, recapEngine, publicBaseURL(os.Getenv), recTTL)...)
		// Seed the per-tenant registry at boot (AC: the commands appear with no Voice
		// Session), one standing client per distinct Bot token (#489, ADR-0039
		// presence-before-request), then reconcile out-of-band changes (a raw DB
		// write / a missed refresher) on the interval. Non-fatal per Tenant: a bad
		// or absent token leaves that Tenant in the wait-state without blocking the
		// others. On its own goroutine (#642): the seed opens Discord gateways, and
		// an unreachable Discord must not keep the web listener below from binding.
		startPresence(ctx, clients)
	}

	// The web tier serves the auth-guarded Connect API under /api, the Discord
	// OAuth carve-out under /auth (ADR-0015/0016), and the embedded SPA at /
	// (ADR-0013/0039). The SPA handler is the "/" catch-all; ServeMux's
	// longest-prefix match keeps /api/ and /auth/ ahead of it, so only non-API
	// paths (and client-side deep links) reach the SPA fallback.
	// The presence refresher reconciles the standing gateway after a Discord
	// settings save (#102), so a newly-saved Bot token / Guild registers the
	// slash-command surface without a restart. bg-context so it outlives the RPC
	// request; nil in web-only mode (no presence).
	var presenceRefresh func(tenantID uuid.UUID)
	if clients != nil {
		presenceRefresh = func(tenantID uuid.UUID) {
			// Bound the ensure: EnsureTenant holds the registry's ensure gate across
			// gateway + REST I/O, and this save's ensure waits behind any other one
			// in flight. 60s is well past a healthy open.
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			if err := clients.EnsureTenant(ctx, tenantID); err != nil {
				log.Warn("presence: refresh after Discord settings save failed; "+
					"will retry on the next save or Voice Session cycle", "tenant", tenantID, "err", err)
			}
		}
	}
	// Per-tenant Discord integration health for the Configuration read (#489):
	// "ok"/"waiting"/"reconnecting"/"failed" + detail for the request Tenant's standing client.
	// nil in web-only mode (no presence).
	var integrationStatus func(tenantID uuid.UUID) (string, string)
	if clients != nil {
		integrationStatus = func(tenantID uuid.UUID) (string, string) {
			st := clients.IntegrationStatus(tenantID)
			return st.State, st.Detail
		}
	}
	// The Players panel member picker (#279) resolves the REQUEST Tenant's voice
	// channel from its deployment config (#489 — tenant-scoped) and reads its
	// occupants off that Tenant's standing client's voice-state cache. nil in
	// web-only mode (no presence) so the RPC serves empty.
	var memberLister func(context.Context) ([]presence.Member, error)
	if clients != nil {
		clients := clients
		memberLister = newVoiceMemberLister(
			sessionCtl.ActiveVoiceChannelID,
			func(ctx context.Context, tenantID uuid.UUID) (string, error) {
				dep, err := store.GetDeploymentConfig(ctx, tenantID)
				if err != nil {
					if errors.Is(err, storage.ErrNotFound) {
						return "", nil
					}
					return "", err
				}
				return dep.VoiceChannelID, nil
			},
			clients.VoiceChannelMembers,
		)
	}
	mounts := managementMounts(ctx, store, blobStore, cipher, metrics, log, sessionCtl, relay, speakerResolver, recapEngine, assistEngine, presenceRefresh, integrationStatus, memberLister, embedProvider, embedModel, admission, admins, signupPlanSlug, signups, keyEnt, offSession, cfg.LLMDefault, auditRec)
	root := spa.Handler()
	// GLYPHOXA_DEV_MODE opt-out (ADR-0041): seed + auto-authenticate the synthetic
	// operator on every request and pin the bind to loopback, so a dev instance
	// needs no OAuth and a mis-set flag in production is structurally unreachable.
	// Wrapping the mounts + SPA root routes every request through the existing
	// policy gate (the Connect interceptor stack and the guarded mount table,
	// #446) already authenticated. This
	// replaces the manual DB-session-insert dev flow.
	if dev {
		forced, wrap, err := enableDevMode(ctx, store, store, webAddr, log, time.Now)
		if err != nil {
			return fmt.Errorf("web: %w", err)
		}
		webAddr = forced
		for i := range mounts {
			mounts[i].Handler = wrap(mounts[i].Handler)
		}
		root = wrap(root)
	}
	srv := web.NewServer(web.Config{
		Addr:   webAddr,
		Mounts: mounts,
		Root:   root,
		Logger: log,
	})
	// An open SSE tail never goes idle on its own, so it would stall every
	// graceful shutdown for the full 5s grace period (issue #138). Registering
	// CloseStreams releases the relay's streams the moment Shutdown begins; the
	// browser's EventSource reconnects into the restarted process.
	srv.RegisterOnShutdown(relay.CloseStreams)

	// Sessions are manager-driven (ADR-0039): the loop starts when the Session
	// screen asks, not at boot. Run the web tier until SIGTERM, then stop any
	// active session BEFORE the deferred pool.Close, so a row never stays stuck
	// 'running' and the loop's ended_at write never races a closing pool.
	err = runWebTier(ctx, srv)
	mgr.Shutdown()
	// Close every standing client AFTER the Manager drains, so a live session
	// releases its borrowed client before it is torn down (#489).
	if clients != nil {
		clients.Close()
	}
	// Drain queued audit rows after the HTTP server, Manager, and standing
	// clients stop accepting work, before the deferred pool.Close (#749).
	auditRec.Shutdown()
	return err
}

// voiceWorkerCommands is the tenant command surface of a -mode voice worker.
// start/end/search/recap go through intentControl (the claim plane); the live
// controls drive the local Manager when this worker hosts the session and relay
// through intentControl otherwise. It mirrors [allModeCommands] command for
// command — a function of its own so a test can hold the two side by side.
func voiceWorkerCommands(mgr *session.Manager, store *storage.Store, intentControl *session.IntentControl, recapEngine *recap.Engine, publicURL string, recTTL time.Duration) []presence.Command {
	cmds := []presence.Command{
		presence.UseCommand(store),
		presence.StartCommand(store, intentControl),
		presence.EndCommand(intentControl),
		presence.SearchCommand(store, intentControl),
		presence.RecapCommand(store, intentControl, recapEngine, session.NewButlerControl(mgr, intentControl)),
		presence.MuteCommand(mgr, store, intentControl),
		presence.MuteAllCommand(mgr, store, intentControl),
		// An active Stand-in (ADR-0066) is a /say and /direct target; see
		// allModeCommands.
		presence.SayCommand(mgr, puppetTargets(store), intentControl),
		presence.DirectCommand(mgr, puppetTargets(store), intentControl),
		presence.WhereCommand(mgr, store),
		presence.StandInCommand(mgr, store, intentControl),
		presence.SceneCommand(mgr, store, intentControl),
		presence.ClipCommand(mgr, intentControl),
	}
	cmds = append(cmds, presence.RecordCommand(mgr, intentControl, publicURL, recTTL)...)
	return cmds
}

// allModeCommands is the tenant command surface of the `all` Mode process, which
// hosts every Voice Session itself: each command drives the in-process Manager
// directly.
func allModeCommands(mgr *session.Manager, store *storage.Store, recapEngine *recap.Engine, publicURL string, recTTL time.Duration) []presence.Command {
	cmds := []presence.Command{
		presence.UseCommand(store),
		presence.StartCommand(store, mgr),
		presence.EndCommand(mgr),
		presence.SearchCommand(store, mgr),
		// /glyphoxa recap (#273): recaps the Active Campaign's latest ended Voice
		// Session via the SAME shared slash resolver, delivered per the invoker's
		// choice (voiced/public/ephemeral, #271). The Manager is the ButlerVoicer
		// (#365): the now-voiced Butler (ADR-0009 #299) speaks a `voiced` recap via
		// SpeakAsButler → SayAs, so it lands as a KindButler transcript line; with no
		// live session OR a voiceless Butler a voiced request degrades to public text.
		presence.RecapCommand(store, mgr, recapEngine, mgr),
		// /glyphoxa mute <npc> + muteall (#211): the Manager is their SessionMuter
		// and the mute view the live loop reads (NewManager wired cfg.Mutes = mgr).
		// The nil PoolSession is deliberate: -mode all hosts every session in this
		// one process, so the local Manager read is already the whole truth (#483).
		presence.MuteCommand(mgr, store, nil),
		presence.MuteAllCommand(mgr, store, nil),
		// /say <text> as:<agent> (#295, ADR-0010): GM puppeteering. The Manager is the
		// SayControl (its SayAs publishes SpeakRequested on the shared bus, which the
		// live loop's DirectSpeech reactor renders in the NPC's Voice); store lists the
		// voiced roster for the resolver + autocomplete.
		// An active Stand-in (ADR-0066) is a /say and /direct target for as long as it
		// is live, so those two listers also read the session's Stand-ins. Mute stays
		// on the plain roster: a Stand-in is switched off, not muted.
		presence.SayCommand(mgr, puppetTargets(store), nil),
		// /direct as:<agent> [note] [turns] (ADR-0059): the Regie track. The Manager
		// is the DirectControl AND the directive recaller the Repliers pull from
		// (NewManager wired cfg.Directives = mgr), so the note reaches exactly one
		// Agent's Hot Context tail — steering, not the /say puppet takeover.
		presence.DirectCommand(mgr, puppetTargets(store), nil),
		// /where map:<map> [at:<pin>] (#540, ADR-0060): the Party Marker's Discord
		// half. The web sets the same state with the Where Table Action
		// (SessionService.SetPartyMarker), but a GM mid-scene is often in Discord,
		// not in a browser tab. GM-only and ephemeral — where the party is going
		// next is the GM's information until they say it out loud.
		presence.WhereCommand(mgr, store),
		// /standin character:<name> [off] (ADR-0066): the GM lets an AI Stand-in speak
		// for an absent player's Character, or switches it off. The nil pool is the
		// same statement as on mute: this process hosts every session.
		presence.StandInCommand(mgr, store, nil),
		// /scene scene:<name> (ADR-0072): the GM switches the live session to a
		// prepared Scene, so only its Character NPCs answer, or ends it with
		// "none". GM-only and ephemeral, like /where. The nil pool: this process
		// hosts every session.
		presence.SceneCommand(mgr, store, nil),
		presence.ClipCommand(mgr, nil),
	}
	cmds = append(cmds, presence.RecordCommand(mgr, nil, publicURL, recTTL)...)
	return cmds
}

// jobRegistrar is the registration half of the job runner, so a test can read
// back which kinds the web tier handles.
type jobRegistrar interface {
	Register(kind string, h jobs.HandlerFunc)
}

// backgroundJobs registers every handler with a [billing.Background] ctx
// (#685): the job runner bounds its own concurrency, so its paid calls are
// exempt from the per-Tenant in-flight cap interactive requests share, and a
// job never burns an attempt on a busy Tenant. This is the ONE place that
// marks them; this process registers no job handlers anywhere else.
type backgroundJobs struct{ jobRegistrar }

func (b backgroundJobs) Register(kind string, h jobs.HandlerFunc) {
	b.jobRegistrar.Register(kind, func(ctx context.Context, payload json.RawMessage) error {
		return h(billing.Background(ctx), payload)
	})
}

// registerWebJobHandlers binds every production job kind to its handler. It
// runs in web AND all Mode, never on a standalone voice worker: a worker only
// enqueues.
func registerWebJobHandlers(r jobRegistrar, store *storage.Store, blobStore blob.Store, cipher *crypto.Cipher, keyEnt llmbuild.PlatformKeyEntitlement, offSession *billing.OffSession, metrics *observe.PrometheusRecorder, assistEngine *assist.Engine, log *slog.Logger) {
	// Every job's paid calls are background ones (#685): exempt from the
	// per-Tenant in-flight cap, still reserving against the allowance.
	r = backgroundJobs{r}
	// Session Highlights candidate purge (#308, ADR-0051/0049): the 7-day sweep of a
	// session's still-candidate highlights. Idempotent + at-least-once — it drops
	// each clip through the blob seam FIRST, then the rows. Registered in web AND all
	// mode (the sweep needs only the DB + blob backend, not the voice loop).
	r.Register(highlight.JobKindPurgeCandidates, highlight.PurgeHandler(store, blobStore, log))
	// Session Highlight campaign-clip sweep (#308, ADR-0048/0049): drops a hard-deleted
	// Campaign's clip blobs, enqueued in the delete's own transaction (idempotent).
	r.Register(highlight.JobKindSweepCampaignClips, highlight.CampaignSweepHandler(blobStore, log))
	// Session Highlight AI image enrichment (#311, ADR-0004 amendment/0049): a
	// promoted Highlight gets a Gemini-generated scene that lands through the blob
	// seam. The factory resolves the tenant's image BYOK key under the hybrid policy
	// (ADR-0039): a saved key needs the cipher (else a loud error, never a silent
	// env fallback), no row falls back to GEMINI_API_KEY, and neither present is
	// ErrImageNotConfigured (the handler leaves the Highlight intact without media).
	imageFactory := newImageFactory(store, cipher, keyEnt)
	r.Register(highlight.JobKindEnrichImage, highlight.EnrichImageHandler(store, blobStore, imageFactory, offSession, metrics, log))
	// Session Highlight sound enrichment (#312, ADR-0004 amendment/0049): the
	// GM's opt-in "Add sound" action generates an ElevenLabs sting or Music
	// track that attaches as a separate blob. The factory rides the tenant's
	// tts Provider Config iff its provider is ElevenLabs — deliberately no new
	// Component; anything else is highlight.ErrSoundNotConfigured (the handler
	// leaves the Highlight intact without media).
	soundFactory := newSoundFactory(store, cipher, keyEnt)
	r.Register(highlight.JobKindEnrichSound, highlight.EnrichSoundHandler(store, blobStore, soundFactory, offSession, log))
	// The Knowledge Graph appearance index (#545, ADR-0008 amendment): one pass per
	// ended session, matching its committed Transcript Lines against the campaign's
	// entry names. A job because the work is per-session and must never touch a
	// voice turn; idempotent, so a retry writes nothing new.
	r.Register(appearance.JobKindIndexSession,
		appearance.IndexHandler(store, address.DefaultEncoders(), log))
	// The Session Journal (ADR-0066): one pass per ended session, writing each
	// present player's Journal Entry from their own speech and filing what it
	// learned as pending proposals. It makes a model call, so it borrows the assist
	// Engine's key resolution and off-session metering.
	r.Register(journal.JobKind, journal.Handler(journal.FromStorage(store), assistEngine, log))
}

// managementMounts wires the auth tier and the management Connect services into
// the web mux (ADR-0015/0016/0039): the interceptor-guarded Connect handlers
// (CampaignService, AuthService, ProviderService) under /api, and the net/http
// Discord OAuth redirect + callback under /auth. The single [auth.Stack] gates
// every Connect service identically — auth (session cookie) → CSRF double-submit
// → tenant pass-through — with AuthService.GetCurrentUser left reachable
// unauthenticated so the SPA can probe the session at boot. Live Discord login
// requires the operator's OAuth app credentials (DISCORD_OAUTH_CLIENT_ID /
// _SECRET / _REDIRECT_URL) — a one-time setup, not code; absent them the gate
// still stands and the API simply has no way in. cipher seals BYOK provider
// keys (ADR-0004); it may be nil (saving keys then fails CodeFailedPrecondition).
// mgr drives the in-process voice loop for SessionService (#72, ADR-0039).
// jobEnqueuer adapts *storage.Store to the highlight.JobEnqueuer seam (#308): it
// JSON-marshals the payload and enqueues a job with an explicit future run_after
// (the 7-day candidate purge horizon), which plain EnqueueJob cannot express.
type jobEnqueuer struct{ store *storage.Store }

func (e jobEnqueuer) Enqueue(ctx context.Context, kind string, payload any, runAfter time.Time) error {
	b, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal %s payload: %w", kind, err)
	}
	_, err = e.store.EnqueueJobAt(ctx, kind, b, 0, runAfter)
	return err
}

// appearanceIndexer adapts the durable job enqueuer to the Manager's end-of-
// session hook (#545). The Manager only ENQUEUES: the name matching runs on the
// job runner, so a long transcript cannot slow a session down as it ends.
type appearanceIndexer struct{ enqueue jobEnqueuer }

func (a appearanceIndexer) IndexSession(ctx context.Context, sessionID uuid.UUID) error {
	payload, err := appearance.Marshal(sessionID)
	if err != nil {
		return err
	}
	_, err = a.enqueue.store.EnqueueJobAt(ctx, appearance.JobKindIndexSession, payload, 0, time.Now())
	return err
}

// campaignBlobSweeper adapts *storage.Store + blob.Store to the RPC campaign
// hard-delete's blob sweep (#308/#538, ADR-0048): list every key the campaign
// owns, then drop each blob through the seam.
type campaignBlobSweeper struct {
	store *storage.Store
	blobs blob.Store
}

func (s campaignBlobSweeper) CampaignClipKeys(ctx context.Context, campaignID uuid.UUID) ([]string, error) {
	return s.store.ListCampaignHighlightClipKeys(ctx, campaignID)
}

func (s campaignBlobSweeper) CampaignMapImageKeys(ctx context.Context, campaignID uuid.UUID) ([]string, error) {
	return s.store.ListCampaignMapBlobKeys(ctx, campaignID)
}

func (s campaignBlobSweeper) CampaignPortraitKeys(ctx context.Context, campaignID uuid.UUID) ([]string, error) {
	return s.store.ListCampaignPortraitKeys(ctx, campaignID)
}

func (s campaignBlobSweeper) CampaignRecordingChunkKeys(ctx context.Context, campaignID uuid.UUID) ([]string, error) {
	return s.store.ListCampaignRecordingChunkKeys(ctx, campaignID)
}

func (s campaignBlobSweeper) DeleteBlob(ctx context.Context, key string) error {
	return s.blobs.Delete(ctx, key)
}

// plainMountPolicy is the declarative auth table for every plain (non-Connect)
// mount (#446): each pattern's tenant posture, enforced by auth.MustGuardMounts
// with the same auth.Policy the Connect stack runs. Every row is operator-gated
// (session, ADR-0041) and CSRF derives from the method (POST ⇒ double-submit,
// ADR-0016), so the tenant mode is the one explicit per-mount decision.
//
// TestPlainMountPolicy pins these declarations: downgrading a byte mount's
// posture (the #408 regression shape — e.g. clip losing TenantRequired) fails
// the suite, so a change here must be made deliberately, in both places.
var plainMountPolicy = map[string]auth.TenantMode{
	// The SSE relay + snapshot and the byte streams (clip/image/export) all
	// need the caller's Tenant to scope their reads (#439): session AND tenant.
	"GET /api/v1/sessions/{id}/events":  auth.TenantRequired,
	"GET /api/v1/sessions/{id}":         auth.TenantRequired,
	"GET /api/v1/highlights/{id}/clip":  auth.TenantRequired,
	"GET /api/v1/highlights/{id}/image": auth.TenantRequired,
	"GET /api/v1/highlights/{id}/sound": auth.TenantRequired,
	// Voice Session audio recordings (ADR-0081): strictly GM-only byte stream
	// (omitted from plainMountGuestPolicy).
	"GET /api/v1/recordings/{id}/audio":             auth.TenantRequired,
	"GET /api/v1/maps/{id}/image":                   auth.TenantRequired,
	"GET /api/v1/knowledge/nodes/{id}/portrait":     auth.TenantRequired,
	"GET /api/v1/scenes/{id}/backdrop":              auth.TenantRequired,
	"GET /api/v1/themes/{themeId}/assets/{surface}": auth.TenantRequired,
	// Browser Planning Call WebSocket (ADR-0079): GM-only, session + tenant.
	browserPlanningCallWSPattern: auth.TenantRequired,
	exportMountPattern:           auth.TenantRequired,
	// TenantRequired since ADR-0065 (it was TenantNone: ServeImport resolved
	// the tenant off the session itself, #291). "The Tenant this user operates"
	// is no longer the same as "the Tenant this session may act in" — on an
	// allowlist deployment the latter needs a live Access Grant — so the
	// import takes the Tenant the policy authorized for THIS request, and a
	// session with no workspace is refused before a byte of the upload is
	// read. The POST method already makes the guard demand the CSRF pair.
	importMountPattern: auth.TenantRequired,
	// The Foundry VTT import (#289) converts its upload to a bundle and then
	// IS a bundle import: it creates a Campaign in the Tenant the policy
	// authorized, so it takes the same posture.
	foundryImportMountPattern: auth.TenantRequired,
}

// plainMountGuestPolicy is the guest half of the plain-mount table (ADR-0065):
// what each mount requires of a Campaign Guest. A pattern ABSENT from it is
// GM-only — the zero auth.GuestPosture denies — so a new mount is closed to
// guests until someone adds a row here, and the two that are deliberately
// closed need no entry:
//
//   - the live SSE relay (GET /api/v1/sessions/{id}/events) is the GM console's
//     live view; a guest reads a session through the snapshot;
//   - the bundle export and import carry or replace a whole Campaign, and
//     the Foundry VTT import creates one.
//
// Every handler listed scopes to the guest Campaign itself and withholds what
// the guest's rights do not cover; the posture only decides who may knock.
// TestPlainMountGuestPolicy pins the table.
var plainMountGuestPolicy = map[string]auth.GuestPosture{
	// Live SSE transcript tail + active Scene updates for guests with
	// transcripts.read; ServeEvents filters frames to status/line/scene and
	// strips speaker snowflakes and NPC line-ups.
	"GET /api/v1/sessions/{id}/events": auth.GuestWith(auth.RightTranscriptsRead),
	// The transcript of one session of the guest Campaign, finished or live.
	"GET /api/v1/sessions/{id}": auth.GuestWith(auth.RightTranscriptsRead),
	// Promoted Highlights' assets; the handler 404s a candidate.
	"GET /api/v1/highlights/{id}/clip":  auth.GuestWith(auth.RightHighlightsRead),
	"GET /api/v1/highlights/{id}/image": auth.GuestWith(auth.RightHighlightsRead),
	"GET /api/v1/highlights/{id}/sound": auth.GuestWith(auth.RightHighlightsRead),
	"GET /api/v1/maps/{id}/image":       auth.GuestWith(auth.RightMapsRead),
	// A wiki entry's portrait; the handler 404s a gm_private entry's.
	"GET /api/v1/knowledge/nodes/{id}/portrait": auth.GuestWith(auth.RightWikiRead),
	// Active Scene backdrop image (ADR-0072 amendment): GMs can fetch any Scene
	// in their scoped Campaign; Guests with transcripts.read can ONLY fetch the
	// backdrop of the Scene currently active on their Campaign's live session.
	"GET /api/v1/scenes/{id}/backdrop": auth.GuestWith(auth.RightTranscriptsRead),
	// Theme wallpaper assets (ADR-0076 §6): any Campaign Guest may load assets
	// of their active Campaign's bound Theme (handler enforces ?campaign= and
	// campaign.theme_id == {themeId}, answering 404 otherwise).
	"GET /api/v1/themes/{themeId}/assets/{surface}": auth.GuestAny(),
}

// plainMountCampaignScoped are the plain mounts whose handler resolves a
// Campaign (#692): their guard reads ?campaign= into the request's Campaign
// Scope, so a byte stream serves the Campaign the SPA names. Opt-in: the
// imports and the SSE relay never read a Campaign and must not fail on a
// stray parameter. TestPlainMountCampaignScoped pins the set.
var plainMountCampaignScoped = map[string]bool{
	"GET /api/v1/maps/{id}/image":                   true,
	"GET /api/v1/knowledge/nodes/{id}/portrait":     true,
	"GET /api/v1/scenes/{id}/backdrop":              true,
	"GET /api/v1/highlights/{id}/clip":              true,
	"GET /api/v1/highlights/{id}/image":             true,
	"GET /api/v1/highlights/{id}/sound":             true,
	"GET /api/v1/recordings/{id}/audio":             true,
	"GET /api/v1/themes/{themeId}/assets/{surface}": true,
}

// importMountPattern is the campaign bundle import route — named because two
// tables key on it: its auth posture above and its post-auth upload body
// deadline in managementMounts.
const importMountPattern = "POST /api/v1/campaigns/import"

// exportMountPattern is the campaign bundle export route — named because its
// auth posture and its Rate Limit Class (plainMountClass) key on it.
const exportMountPattern = "GET /api/v1/campaigns/{id}/export"

// foundryImportMountPattern is the Foundry VTT import route (#289): a
// converting sibling of the bundle import, keyed by the same two tables.
const foundryImportMountPattern = "POST /api/v1/campaigns/import/foundry"

// plainMountRows builds the guarded plain-mount rows from the handlers, the
// policy tables, the upload deadlines and the Rate Limit Classes.
func plainMountRows(plainHandlers map[string]http.Handler) []auth.GuardedMount {
	rows := make([]auth.GuardedMount, 0, len(plainHandlers))
	for _, pattern := range slices.Sorted(maps.Keys(plainHandlers)) {
		// A handler missing from plainMountPolicy yields the zero TenantMode,
		// which MustGuardMounts rejects loudly.
		rows = append(rows, auth.GuardedMount{
			Pattern: pattern,
			Tenant:  plainMountPolicy[pattern],
			// A pattern missing from plainMountGuestPolicy yields the zero
			// posture: GM-only.
			Guest:   plainMountGuestPolicy[pattern],
			Handler: plainHandlers[pattern],
			// Zero (the listener default) for all but the upload mounts.
			BodyReadTimeout: plainMountBodyReadTimeout(pattern),
			// The Rate Limit Class (ADR-0069); zero derives it from the method.
			Class: plainMountClass(pattern),
			// The open-stream bound (ADR-0069 S2b); zero for all but the relay.
			MaxStreamsPerActor: plainMountMaxStreams(pattern),
			// The Campaign Scope query parameter (#692), opt-in per mount.
			CampaignScope: plainMountCampaignScoped[pattern],
		})
	}
	return rows
}

// plainMountBodyReadTimeout is the post-auth body read deadline a plain mount
// gets, zero meaning the listener default. Only the two mounts that receive a
// large upload (a bundle up to 192 MiB, a Foundry export up to 96 MiB) are
// extended, and the guard arms it only once the session + CSRF gate has
// passed — every other mount, and every unauthenticated caller of these two,
// keeps the default. TestPlainMountUploadDeadline pins the set.
func plainMountBodyReadTimeout(pattern string) time.Duration {
	switch pattern {
	case importMountPattern, foundryImportMountPattern:
		return auth.UploadBodyReadTimeout
	default:
		return 0
	}
}

// relay serves the live transcript over SSE + a JSON snapshot (#73, ADR-0014):
// its two plain net/http reads mount OUTSIDE the Connect /api prefix at
// /api/v1/sessions/{id}[/events], each a row in the guarded mount table
// (#446 — the Connect interceptor chain does not cover them).
// sessionControl is the web tier's Voice-Session control surface (#491): the RPC
// SessionManager plus the campaign/health/replay seams the mounts wire. BOTH
// *session.Manager (in-process, -mode all) and *session.IntentControl (claim-plane
// driven, -mode web of a split deployment) satisfy it, so managementMounts is
// mode-agnostic — runWeb picks which one to pass.
type sessionControl interface {
	Start(ctx context.Context, tenantID, campaignID uuid.UUID, voiceChannelID string) (storage.VoiceSession, error)
	Stop(ctx context.Context, tenantID uuid.UUID) (storage.VoiceSession, error)
	Active(ctx context.Context, tenantID uuid.UUID) (storage.VoiceSession, bool, error)
	SetAgentMute(ctx context.Context, tenantID uuid.UUID, agentID string, muted bool) ([]string, error)
	SetAllMute(ctx context.Context, tenantID uuid.UUID, muted bool) ([]string, error)
	MutedAgentIDs(tenantID uuid.UUID) []string
	Spend(tenantID uuid.UUID) spend.Status
	IsCampaignLive(campaignID uuid.UUID) bool
	ReplayHighlight(ctx context.Context, tenantID uuid.UUID, clipKey string) error
	// SetStandIn switches a Character's Stand-in on or off in the Tenant's live
	// session (ADR-0066) and returns the resulting active set.
	SetStandIn(ctx context.Context, tenantID uuid.UUID, characterID string, active bool) ([]string, error)
	// SayAs, DirectAs and SpeakAsButler are rpc.PuppetControl: the live-session
	// half of the Say, Direct and SpeakRecap Table Actions (ADR-0070). The
	// Manager acts on its own session; IntentControl relays to the hosting worker.
	SayAs(ctx context.Context, tenantID uuid.UUID, agentID, text string) error
	DirectAs(ctx context.Context, tenantID uuid.UUID, agentID, text string, turns int) error
	SpeakAsButler(ctx context.Context, tenantID uuid.UUID, text string) error
	// SetScene and Scene are rpc.SceneControl (ADR-0072): the live Scene
	// switch and the scene layer GetSession reports.
	SetScene(ctx context.Context, tenantID uuid.UUID, sceneID string) (session.SceneState, error)
	Scene(tenantID uuid.UUID) (session.SceneState, bool)
	// ClipHighlight is rpc.ClipControl (#694): manual GM `/clip [seconds]`.
	ClipHighlight(ctx context.Context, tenantID uuid.UUID, seconds int) (session.ClipResult, error)
	// StartRecording and StopRecording are rpc.RecordingControl (ADR-0081):
	// GM-controlled live Voice Session audio recording.
	rpc.RecordingControl
	// ActiveVoiceChannelID reports the channel the Tenant's LIVE session joined
	// (per-start selection may differ from the stored Default Voice Channel);
	// ok=false falls back to the deployment config's stored default.
	ActiveVoiceChannelID(tenantID uuid.UUID) (string, bool)
	// BoundCampaign reports the Campaign of the Tenant's non-terminal session,
	// the one Stop acts on: the Campaign Scope guard's read (#692).
	BoundCampaign(ctx context.Context, tenantID uuid.UUID) (campaignID uuid.UUID, ok bool, err error)
}

// newAssistEngine builds the campaign-creation assist Engine runWeb serves. It
// is its own function so the composition-root test can hold the engine and pin
// that it resolves a row-less Tenant to the deployment default: dropping
// assist.WithLLMDefault here leaves every package test green while the
// Configuration screen names Anthropic and the drafts are written by Groq. The
// store is the engine's own read surface, so that test needs no database.
func newAssistEngine(store assist.Store, cipher *crypto.Cipher, offSession *billing.OffSession, metrics observe.StageRecorder, log *slog.Logger, keyEnt llmbuild.PlatformKeyEntitlement, llmDefault llmbuild.DeploymentDefault) *assist.Engine {
	return assist.NewEngine(store, cipher, offSession, metrics, log,
		assist.WithKeyEntitlement(keyEnt), assist.WithLLMDefault(llmDefault))
}

// newPlanningVoiceLister builds a Tenant-scoped TTS voice lister for the
// Butler planning chat's list_voices tool, resolving the Tenant's TTS key
// through the same entitlement-gated path as VoiceServer.ListVoices.
func newPlanningVoiceLister(store *storage.Store, cipher *crypto.Cipher, keyEnt llmbuild.PlatformKeyEntitlement) planchat.VoiceLister {
	if store == nil {
		return nil
	}
	return func(ctx context.Context, tenantID uuid.UUID) ([]tts.Voice, error) {
		var cfgPtr *storage.ProviderConfig
		cfg, err := store.GetProviderConfigByComponent(ctx, tenantID, storage.ComponentTTS)
		switch {
		case err == nil:
			cfgPtr = &cfg
		case errors.Is(err, storage.ErrNotFound):
		default:
			return nil, err
		}
		key, err := llmbuild.ResolveKeyGated(ctx, keyEnt, tenantID, cipher, cfgPtr, storage.ComponentTTS)
		if err != nil {
			return nil, err
		}
		return ttselevenlabs.New(key).ListVoices(ctx)
	}
}

// newPlanningChatEngine builds the Planning chat engine the ChatService
// serves. It is its own function so the composition-root test can hold the
// engine and pin that it resolves a row-less Tenant to the SAME deployment
// default the Configuration read reports (effective_chat_llm): dropping
// planchat.WithLLMDefault here leaves every package test green while the
// screen names Anthropic and the chat answers with Groq.
func newPlanningChatEngine(store *storage.Store, cipher *crypto.Cipher, searchEngine *search.Engine, recapEngine *recap.Engine, offSession *billing.OffSession, metrics observe.StageRecorder, log *slog.Logger, keyEnt llmbuild.PlatformKeyEntitlement, llmDefault llmbuild.DeploymentDefault, extraOpts ...planchat.Option) *planchat.Engine {
	chatKnowledge := knowledge.New(store, store.PromptKG())
	chatRecap := knowledge.NewRecap(recapEngine, store)
	opts := []planchat.Option{
		planchat.WithKeyEntitlement(keyEnt),
		planchat.WithLLMDefault(llmDefault),
	}
	if store != nil {
		opts = append(opts, planchat.WithVoiceLister(newPlanningVoiceLister(store, cipher, keyEnt)))
		if searchBackend, err := webSearchBackend(os.Getenv); err == nil {
			if ws := newWebSearch(searchBackend, store, cipher, keyEnt, log); ws != nil {
				opts = append(opts, planchat.WithWebSearch(ws))
			}
		}
	}
	opts = append(opts, extraOpts...)
	return planchat.NewEngine(store, cipher, searchEngine, chatKnowledge, chatRecap, offSession, metrics, log, opts...)
}

func managementMounts(ctx context.Context, store *storage.Store, blobStore blob.Store, cipher *crypto.Cipher, metrics observe.StageRecorder, log *slog.Logger, mgr sessionControl, relay *transcript.Relay, speakerResolver *speaker.Resolver, recapEngine *recap.Engine, assistEngine *assist.Engine, presenceRefresh func(tenantID uuid.UUID), integrationStatus func(tenantID uuid.UUID) (string, string), memberLister func(context.Context) ([]presence.Member, error), embedProvider embeddings.Provider, embedModel string, admission auth.AdmissionMode, admins auth.PlatformAdmins, signupPlanSlug string, signups auth.SignupPolicy, keyEnt llmbuild.PlatformKeyEntitlement, offSession *billing.OffSession, llmDefault llmbuild.DeploymentDefault, auditRec *audit.Recorder) []web.Mount {
	// OAuth credentials are enforced at boot by requireWebEnv (ADR-0041, issue
	// #112): a non-dev web/all Instance never reaches here without all three set,
	// and GLYPHOXA_DEV_MODE serves an auto-authenticated session that never uses
	// these routes — so the old silent warn-and-continue is gone, replaced by the
	// fatal preflight in runWeb.
	clientID := os.Getenv("DISCORD_OAUTH_CLIENT_ID")
	oauthRedirectURL := os.Getenv("DISCORD_OAUTH_REDIRECT_URL")
	discord := auth.NewDiscordClient(auth.DiscordConfig{
		ClientID:     clientID,
		ClientSecret: os.Getenv("DISCORD_OAUTH_CLIENT_SECRET"),
		RedirectURL:  oauthRedirectURL,
	})
	// What the auth tier is TOLD about the proxy in front of it (#662), instead
	// of believing forgeable request headers. Cookie Secure is decided once,
	// from the scheme of the public URL the operator configured, not per
	// request from X-Forwarded-Proto. The client-IP header the session audit
	// row trusts is likewise configuration: unset trusts none (last
	// X-Forwarded-For hop, then the socket peer); a Cloudflare-only deployment
	// sets GLYPHOXA_TRUSTED_CLIENT_IP_HEADER=CF-Connecting-IP.
	edge := auth.EdgeConfig{
		SecureCookies:  auth.SecureCookies(oauthRedirectURL),
		ClientIPHeader: strings.TrimSpace(os.Getenv("GLYPHOXA_TRUSTED_CLIENT_IP_HEADER")),
	}
	// The OAuth callback's admission policy (ADR-0041 / ADR-0055 / ADR-0065).
	// A Platform Admin (GLYPHOXA_OPERATOR_IDS) keeps claim-or-create in both
	// modes. In allowlist mode everyone else needs an Access Grant, or a live
	// access invitation that creates one — read through Access — and is
	// otherwise denied a session before any Tenant write. In `open` mode a
	// stranger is instead admitted through the create-only signup transaction
	// (the boot preflighted the plan slug). Both of those run through Signup.
	// The Plan Limits (ADR-0069 S3): one Quota, so the Connect edge and the
	// imports share the per-Tenant lock.
	quota := newPlanQuota(store, admission)
	if m, ok := metrics.(limits.QuotaMetrics); ok {
		quota = quota.WithMetrics(m)
	}
	oauth := auth.NewOAuth(store, discord, "/", auth.Admission{
		Mode:           admission,
		Allowlist:      admins.Allowlist,
		SignupPlanSlug: signupPlanSlug,
		Signups:        signups,
		Signup:         store,
		Access:         store,
		// Campaign Guests are admitted in both modes (ADR-0065 lane 2).
		Guests: store,
		// max_guests at redemption (ADR-0069 S3).
		GuestLimit: guestLimitFor(store, quota),
	}, edge, log)
	// Audit Trail (ADR-0068): sign-ins here, Connect mutations and plain
	// mounts through the policy below, sharing the caller's bounded recorder
	// so shutdown drains every entry point together (#749).
	if auditRec != nil {
		oauth.SetAudit(auditRec)
	}
	if m, ok := metrics.(auth.SignupMetrics); ok {
		oauth.SetSignupMetrics(m)
	}
	if m, ok := metrics.(limits.QuotaMetrics); ok {
		oauth.SetQuotaMetrics(m)
	}
	// What a session acts as — its own Tenant or a guest Campaign — is
	// resolved per request by ONE value, shared by the policy below and the
	// AuthServer, so "has a workspace of their own" cannot mean two things.
	var innerPlanningCalls rpc.PlanningCallControl
	if calls, ok := mgr.(rpc.PlanningCallControl); ok {
		innerPlanningCalls = calls
	}
	// Shared Planning Call control unifying Discord Planning Calls (inner, when
	// wired) and Browser Planning Calls (browser, populated right after
	// chatEngine is built below) so TenantEraser, SessionServer, and ChatServer
	// enforce the one-voice-presence invariant across both transports (ADR-0079).
	planningCalls := &combinedPlanningControl{inner: innerPlanningCalls}
	awareSessions := &browserAwareSessionControl{sessionControl: mgr}
	tenantEraser := rpc.NewTenantEraser(store, blobStore, awareSessions, planningCalls, presenceRefresh, log)

	workspaces := auth.Workspaces{Store: store, Admins: admins, Mode: admission}
	authServer := auth.NewAuthServer(store, store, store, admission, edge, log)
	authServer.SetPlatformAdmins(admins)
	authServer.SetOwnTenants(store)
	authServer.SetInvitations(store)
	authServer.SetWorkspaces(workspaces, store)
	authServer.SetTenantEraser(tenantEraser)
	authServer.SetThemeReader(store)

	// The store satisfies both Authenticator (AuthenticateSession) and
	// TenantResolver (TenantForUser). ONE policy gates both transports (#446):
	// the Connect interceptor stack and the plain-mount table below are thin
	// adapters over the same auth.Policy, so the session/CSRF/tenant gate
	// cannot drift between them again (#408). The public procedures are listed
	// in [publicProcedures].
	//
	// WithWorkspaces is what makes Campaign Guests exist (ADR-0065): the
	// policy resolves a workspace per request and, for a guest, runs the guest
	// gate — default-deny on both transports. The Connect half of the gate is
	// auth's procedure table; the plain-mount half is plainMountGuestPolicy.
	//
	// WithLimits adds the Rate Limits (ADR-0069): the actor and guest bucket
	// sets inside the same evaluation, the per-actor audited-denial budget,
	// and the per-address guard put in front of every mount below.
	limitMetrics := limitMetricsOf(metrics, log)
	limiter, limitCfg := newRateLimiter(ctx, log, limitMetrics)
	if limiter != nil && admission == auth.AdmissionOpen && edge.ClientIPHeader == "" {
		log.Warn("rate limits: GLYPHOXA_TRUSTED_CLIENT_IP_HEADER is empty in open Admission Mode: behind a proxy that passes a client's X-Forwarded-For through without appending, the per-address limit keys on an address the client chose")
	}
	policyBase := auth.NewPolicy(store, store).WithWorkspaces(workspaces)
	if auditRec != nil {
		policyBase = policyBase.WithAudit(auditRec, edge)
	}
	policy := limitedPolicy(policyBase,
		limiter, limitCfg, edge, limitMetrics).WithQuota(quota)
	stack := policy.Stack(publicProcedures...)

	// The Platform Admin console (ADR-0065). Behind the same interceptor stack
	// as every other service — session, CSRF, tenant — and every one of its
	// handlers additionally requires a Platform Admin.
	adminSrv := rpc.NewAdminServer(store, admins, admission, log)
	adminSrv.SetTenantEraser(tenantEraser)
	adminPath, adminHandler := stack.Handler(adminSrv.Handler)

	campaignSrv := rpc.NewCampaignServer(store)
	campaignSrv.SetLogger(log)
	// Map images ride the blob seam (#538, ADR-0048): wired post-construction, like
	// the other composition-root seams.
	campaignSrv.SetBlobs(blobStore)
	campaignSrv.SetOwnTenantResolver(workspaces.OwnTenant)
	// A Knowledge Proposal approval counts what its kind writes against the
	// same Plan Limits and Tenant lock as the Connect edge (ADR-0069 S3).
	campaignSrv.SetQuota(quota)
	// While a session is live, the roster/mute panel scopes to that session's
	// campaign so the GM mutes the NPCs actually in the channel, not a durable
	// selection changed mid-session (#222).
	campaignSrv.SetSessions(mgr)
	// The Knowledge Proposal review surface's similarity hint (#300, ADR-0052) shares
	// the resolved embeddings provider: nil (keyless / unsupported) leaves the hint on
	// its fulltext fallback rather than disabling review.
	if embedProvider != nil {
		campaignSrv.SetEmbedder(embedProvider)
	}
	// The Players panel's member picker (#279) lists the Discord Users currently in
	// the operator's configured voice channel, resolved from the deployment config
	// and read off the standing presence's voice-state cache (no privileged intent).
	// Wired only when a standing presence exists (memberLister non-nil); without it
	// the RPC serves an empty list and the picker falls back to free-text entry.
	if memberLister != nil {
		campaignSrv.SetMemberLister(memberLister)
	}
	// A Character mutation invalidates the campaign's cached speaker resolutions so
	// the live relay re-resolves future lines with the new mapping (#281, ADR-0039
	// in-proc direct-method invalidation).
	campaignSrv.SetSpeakerInvalidator(speakerResolver)
	// A campaign hard delete sweeps every blob it owns — Highlight clips and Map
	// images — out of blob storage (#308/#538, ADR-0048): the rows cascade with the
	// campaign, but their blobs have no FK and must be dropped through the seam.
	campaignSrv.SetCampaignBlobSweeper(campaignBlobSweeper{store: store, blobs: blobStore})
	// The on-demand campaign-creation assist engine (#479): persona drafting and
	// knowledge-draft generation, strictly on GM button press.
	campaignSrv.SetAssist(assistEngine)
	// Generated maps (#541, ADR-0060). The engine shares the image factory with
	// Highlight enrichment, and borrows the assist engine's metered text call for
	// pin suggestions rather than resolving a second LLM provider of its own.
	mapEngine := mapgen.New(newImageFactory(store, cipher, keyEnt), store, offSession, metrics, log).
		WithTextCaller(assistEngine)
	campaignSrv.SetMapGenerator(mapEngine)
	campaignSrv.SetMapPinSuggester(mapEngine)
	// Generated Node portraits (#590): the third image-seam consumer, sharing the
	// SAME factory closure as Highlight enrichment and mapgen (ADR-0039 — one
	// place for the hybrid key policy).
	campaignSrv.SetPortraitGenerator(portraitgen.New(newImageFactory(store, cipher, keyEnt), store, offSession, metrics, log))
	// Shared AI Theme generator (#876, ADR-0076 §8): backs both Theme Studio
	// (GenerateTheme) and the Butler Planning Chat's GM-only propose_theme tool.
	themeEngine := themegen.New(store, cipher, newImageFactory(store, cipher, keyEnt), offSession, metrics, log,
		themegen.WithKeyEntitlement(keyEnt), themegen.WithLLMDefault(llmDefault))
	campaignSrv.SetThemeGenerator(themeEngine)
	// CampaignService is the ONE Connect service that takes image uploads
	// (CreateMap / ReplaceMapImage / SetNodePortrait), so those three alone
	// carry the 48 MiB read cap; its other procedures read 2 MiB and every
	// other service keeps the 1 MiB default (ADR-0069 S2b). connect-go
	// buffers a request before any interceptor runs, so stack.UploadHandler
	// returns the handler already behind a header-only session check: a caller
	// without a valid session is refused before a body byte is read. The cap
	// cannot be obtained without that check.
	campaignPath, campaignHandler := stack.UploadHandler(campaignSrv.Handler, campaignUploadProcedures...)
	authPath, authHandler := stack.Handler(authServer.Handler)
	// VoiceService (#70) serves the live provider data the Configuration +
	// Campaign screens render — the ElevenLabs voice catalog + preview, the Groq
	// model allowlist, and the async provider-health signal — all via the
	// decrypted tenant key (ADR-0004 credential bridge). Its mount stays
	// appended after provider's so the existing mount order is kept.
	voiceSrv := rpc.NewVoiceServer(store, cipher, log)
	// While a session is live, the Discord health check short-circuits to
	// healthy off the manager's Snapshot instead of touching Discord (#150).
	// A Planning Call counts as live here too (ADR-0074).
	voiceSrv.SetSessions(newVoicePresence(mgr))
	// The same entitlement the voice/recap/image consumers share gates the RPC
	// tier's provider-key resolution (ADR-0054 seam (a) — the closed phase-B
	// gap): health pings, model/voice catalogs, and the TTS preview refuse the
	// env fallback for an unentitled tenant in `open` mode.
	voiceSrv.SetKeyEntitlement(keyEnt)
	// The deployment-default LLM (#702): a Tenant with no LLM row is shown —
	// and health-probed on — the provider its sessions actually run.
	voiceSrv.SetLLMDefault(llmDefault)
	// PreviewVoice is paid TTS: gate it on the plan allowance and ledger it
	// through the shared off-session seam (#658).
	voiceSrv.SetOffSessionMetering(offSession)
	providerSrv := rpc.NewProviderServer(store, cipher, log)
	// Saving a credential busts the tenant's cached health verdict so the next
	// health call probes with the new key instead of serving a stale Degraded
	// badge for up to the cache TTL (#150).
	providerSrv.SetHealthInvalidator(voiceSrv.InvalidateHealth)
	// The same entitlement again: the Configuration read reports an unsaved
	// slot the Platform Keys serve as "Included" (W9), never contradicting what
	// the call-time resolution would do.
	providerSrv.SetKeyEntitlement(keyEnt)
	providerSrv.SetLLMDefault(llmDefault)
	// Setup's plan and usage card (GetUsageSummary): the plan row, and the
	// same monthly allowance the session and off-session gates read. Allowlist
	// mode wires no allowance because none is enforced there, so the card
	// shows none rather than a meter nothing acts on.
	providerSrv.SetUsageSources(store, offSession.Allowance())
	// Saving Discord settings also reconciles the standing presence so the new
	// token / Guild registers the slash-command surface without a restart (#102).
	if presenceRefresh != nil {
		providerSrv.SetPresenceRefresher(presenceRefresh)
	}
	// The Configuration read surfaces THIS Tenant's Discord integration health
	// (#489): ok / waiting / failed (+ detail) for its standing client.
	if integrationStatus != nil {
		providerSrv.SetIntegrationStatusSource(integrationStatus)
	}
	// The OAuth client id is the Discord application id; ListProviderConfigs
	// echoes it so the Configuration screen builds the bot-authorization URL
	// (#110). Empty when DISCORD_OAUTH_CLIENT_ID is unset — the screen's disabled
	// fallback.
	providerSrv.SetDiscordApplicationID(clientID)
	// The central DISCORD_BOT_TOKEN is the last rung of the #504 guild-admin
	// proof's check-token ladder (request plaintext > stored BYOK > this), so
	// central-token tenants without a saved BYOK bot token can still prove they
	// administer a guild before binding it. Empty when unset (BYOK-only web
	// deployments): the proof then requires a saved/request token.
	providerSrv.SetEnvBotToken(os.Getenv("DISCORD_BOT_TOKEN"))
	// The Discord health probe uses the same central token for a Tenant with
	// none saved, so a central-Bot table's badge tests the Bot it actually runs.
	voiceSrv.SetEnvBotToken(os.Getenv("DISCORD_BOT_TOKEN"))
	providerPath, providerHandler := stack.Handler(providerSrv.Handler)
	voicePath, voiceHandler := stack.AudioHandler(voiceSrv.Handler, voiceAudioProcedures...)
	// The recap engine regenerates Butler-flavoured Session recaps on demand
	// (#272/#274, gate #271: never persisted). It spends provider money per call
	// and meters usage, so SessionService.GenerateRecap is CSRF-guarded like a
	// mutation. It is constructed ONCE in runWeb and passed in, so the GenerateRecap
	// RPC (#274) and the /glyphoxa recap slash command (#273) share one instance.
	sessionSrv := rpc.NewSessionServer(awareSessions, store, recapEngine, log)
	// Session Highlights read/mutate (#308): List/Get/Promote/Delete over the same
	// store + blob seam the Voice process writes through. Wired here so the many
	// NewSessionServer call sites keep their signature.
	sessionSrv.SetHighlights(store, blobStore, jobEnqueuer{store})
	// Sound enrichment RPC seam (#312): SetHighlightSound prechecks the factory
	// so an unconfigured tenant gets an actionable error at click time.
	sessionSrv.SetSoundEnrichment(newSoundFactory(store, cipher, keyEnt))
	// Image enrichment retry RPC seam (#694): RetryHighlightImage prechecks the
	// Gemini factory before re-enqueuing image generation.
	sessionSrv.SetImageEnrichment(newImageFactory(store, cipher, keyEnt))
	// SetHighlightSound refuses up front what the sound job would only skip
	// (an exhausted plan allowance, #658).
	sessionSrv.SetOffSessionMetering(offSession)
	// Highlight Discord delivery (#310, Epic 8, ADR-0051): the GM shares a promoted
	// Highlight as a file to a text channel (DeploymentSharer resolves the Bot token +
	// guild from deployment_config via the cipher, then plain net/http Discord REST —
	// ADR-0047) or replays it into the live voice channel (the session Manager). The
	// Campaign's last-chosen channel is remembered through the store.
	deploymentSharer := rpc.NewDeploymentSharer(store, cipher, log)
	// The central Bot token is the sharer's fallback rung (ADR-0057): a
	// central-token Tenant lists channels (the Session picker, the share
	// dialog) with the SAME token its sessions run on — the ProviderServer
	// guild-proof ladder precedent.
	deploymentSharer.SetEnvBotToken(os.Getenv("DISCORD_BOT_TOKEN"))
	campaignSrv.SetTextChannels(deploymentSharer)
	sessionSrv.SetSharing(deploymentSharer, mgr, store)
	// Table Actions (ADR-0070): the web form of /roll, /say, /direct, /where and
	// the voiced and public delivery of /glyphoxa recap. The sharer that posts
	// Highlights also posts the Recap text; PostRecap remembers its channel
	// through the share store SetSharing wired just above.
	wireTableActions(sessionSrv, mgr, store, blobStore, deploymentSharer)
	// The Session screen's voice-channel picker (ListSessionVoiceChannels): the
	// SAME sharer instance lists the linked guild's voice channels, and the store
	// carries the linked guild + Default Voice Channel it pre-selects.
	sessionSrv.SetVoiceChannels(deploymentSharer, store)
	// Campaign search (#591): the Ctrl+K palette's SearchTranscripts /
	// SearchHighlights engine — one engine, shaped for its second consumer, the
	// Butler planning chat's tool belt (#592). The semantic transcript tier
	// shares the SAME resolved embeddings provider as the backfill worker and
	// recall; without one (or on any embed failure) the engine degrades to the
	// keyword Line search and says so on the wire. v1.0's only embeddings
	// provider is local Ollama (ADR-0011), hence the fixed spend label.
	searchEngine := newCampaignSearch(store, log, embedProvider, embedModel)
	sessionSrv.SetSearch(searchEngine)
	sessionPath, sessionHandler := stack.Handler(sessionSrv.Handler)

	// Butler planning chat (#592, ADR-0062): the ChatService — thread CRUD plus
	// the streaming exchange, the first server-streaming RPC on the stack (whose
	// policy interceptor gates streams since this slice). The engine reuses the
	// #591 search engine as its tool belt, the knowledge adapters for
	// proposal-mediated writes and recap (campaign-stamped per exchange — no
	// Voice Session involved), and the ADR-0055 posture wiring: the platform-key
	// entitlement plus the shared off-session metering seam, which — in open
	// admission mode — checks the monthly allowance before each exchange.
	gxtSessionCtl := newSessionControlAdapter(store, mgr)
	gxtSvc := newGlyphoxaToolsService(store, gxtSessionCtl, cipher, keyEnt, speakerResolver, blobStore)
	chatEngine := newPlanningChatEngine(store, cipher, searchEngine, recapEngine, offSession, metrics, log, keyEnt, llmDefault,
		planchat.WithThemeGenerator(themeEngine),
		planchat.WithSpeakerInvalidator(speakerResolver),
		planchat.WithBlobDeleter(blobStore),
		planchat.WithGlyphoxaTools(gxtSvc, gxtSessionCtl != nil))
	chatSrv := rpc.NewChatServer(store, log)
	chatSrv.SetEngine(chatEngine)
	// Global Web App Assistant & Interactive Guide (ADR-0080): stateless
	// assistant across all authenticated screens for GMs (with or without an
	// active campaign) and Campaign Guests (strictly scoped to Guest Rights).
	appAssistantEngine := appassist.NewEngine(store, cipher, offSession, metrics, log,
		appassist.WithKeyEntitlement(keyEnt),
		appassist.WithLLMDefault(llmDefault),
		appassist.WithSearcher(searchEngine),
		appassist.WithGlyphoxaTools(gxtSvc, gxtSessionCtl != nil),
		appassist.WithVoiceChannels(deploymentSharer),
		appassist.WithLiveSessions(awareSessions),
		appassist.WithEnvBotToken(os.Getenv("DISCORD_BOT_TOKEN")),
	)
	chatSrv.SetAppAssistant(appAssistantEngine)
	chatSrv.SetPlatformAdmins(admins)
	// Planning Call (ADR-0074, ADR-0079): Browser Planning Calls run directly on
	// the web tier over WebSocket with zero Discord setup, sharing the Tenant's
	// one voice presence with Discord Voice Sessions and Discord Planning Calls.
	browserHub := newBrowserCallHub(ctx, store, cipher, chatEngine, mgr, innerPlanningCalls, keyEnt, offSession, oauthRedirectURL, log)
	planningCalls.browser = browserHub
	awareSessions.browser = browserHub
	chatSrv.SetVoiceChannels(deploymentSharer)
	chatSrv.SetPlanningCalls(planningCalls)
	chatPath, chatHandler := stack.Handler(chatSrv.Handler)

	// Session Highlight clip serve (#308/#309): GET /api/v1/highlights/{id}/clip, a
	// plain net/http byte stream (ADR-0015) beside the SSE relay, operator-gated
	// via the guarded mount table. Tenant-scoped row load + blob.Get +
	// http.ServeContent (Range → scrub).
	// The clip route scopes to the Active Campaign server-side (#308), sharing the
	// SessionServer's read-side resolution so a foreign-campaign clip id is 404 just
	// like the Highlight RPCs.
	clipServer := highlight.NewClipServer(store, blobStore, sessionSrv.ResolveActiveCampaign, log)
	// Voice Session audio recordings (ADR-0081): GET /api/v1/recordings/{id}/audio,
	// strictly GM-only chunked Ogg/Opus streaming with Range and ?download=1.
	recordingAudio := recording.NewAudioServer(store, blobStore, sessionSrv.ResolveActiveCampaign, log)
	// Campaign Map images (#538, ADR-0060): the second blob owner after Highlights,
	// serving bytes over the same guarded plain-mount posture.
	mapImages := worldmap.NewImageServer(store, blobStore, sessionSrv.ResolveActiveCampaign, log)
	// Node portraits (#590): the third blob owner's byte route, same guarded
	// plain-mount posture as the Highlight clip/image and Map image serves.
	portraits := nodeportrait.NewServer(store, blobStore, sessionSrv.ResolveActiveCampaign, log)
	// Scene backdrops (ADR-0072 amendment): serves the linked Map or Node
	// portrait for any Scene to the GM, and ONLY the active live Scene's
	// backdrop to a Campaign Guest with transcripts.read (supporting both
	// in-process Manager and split-mode voice_sessions.active_scene_id).
	sceneBackdrops := scenebackdrop.NewServer(store, blobStore, sessionSrv.ResolveActiveCampaign,
		func(rctx context.Context, tenantID, campaignID uuid.UUID) (uuid.UUID, bool, error) {
			vs, active, err := mgr.Active(rctx, tenantID)
			if err != nil || !active || vs.CampaignID != campaignID {
				return uuid.Nil, false, err
			}
			if st, known := mgr.Scene(tenantID); known {
				if st.Active == nil {
					return uuid.Nil, false, nil
				}
				id, perr := uuid.Parse(st.Active.ID)
				return id, perr == nil, nil
			}
			sid, err := store.GetVoiceSessionActiveScene(rctx, vs.ID)
			if err != nil || !sid.Valid {
				return uuid.Nil, false, err
			}
			return sid.UUID, true, nil
		}, log)
	// Tenant Theme wallpaper assets (ADR-0076, #874): guarded byte mount with
	// sandboxed CSP and strict GM vs Campaign Guest ?campaign= isolation.
	themeAssets := theme.NewAssetServer(store, blobStore, log)

	// The campaign-bundle transport (#290, ADR-0053) is a PLAIN net/http mount
	// beside the SSE relay, not a Connect service (ADR-0015): a streamed gzip
	// download does not fit Connect's message model. Operator-only via the
	// guarded mount table, the same gate the relay reads (ADR-0041). The GET
	// export (#290) and the POST import (#291) share this handler.
	bundleHandler := &bundle.Handler{Store: store, Blobs: blobStore, Log: log, Quota: quota}

	// The plain (non-Connect) mounts bind their handlers here; their auth
	// posture is declared separately in [plainMountPolicy] (#446), and the two
	// maps are zipped below. MustGuardMounts enforces the result with the SAME
	// policy the Connect stack runs and panics the boot on an under-declared
	// row — a mount can no longer silently compose the wrapper subset that
	// shipped #408.
	plainHandlers := map[string]http.Handler{
		// The SSE relay + snapshot are PLAIN mounts (not web.APIMount): they want
		// the full /api/v1/... path, not the /api-stripped Connect method path.
		// Go 1.22 method+wildcard patterns keep them off the Connect mounts
		// (/api/glyphoxa.management.v1.*) and the SPA root. Session AND tenant
		// (#439, the post-#408 discipline) — the relay's TenantScope (wired
		// above) 404s a session outside the caller's Tenant before the SSE
		// stream opens.
		"GET /api/v1/sessions/{id}/events": http.HandlerFunc(relay.ServeEvents),
		"GET /api/v1/sessions/{id}":        http.HandlerFunc(relay.ServeSnapshot),
		// Session Highlight clip (#308): operator-gated audio byte stream with
		// Range. ServeClip/ServeImage require the tenant (#408), resolved
		// server-side off the operator; without it TenantID always missed and
		// every request 401'd.
		"GET /api/v1/highlights/{id}/clip": http.HandlerFunc(clipServer.ServeClip),
		// Session Highlight AI image (#311): operator-gated image byte stream, same
		// tenant + Active-Campaign 404 posture as the clip; no image yet → 404.
		"GET /api/v1/highlights/{id}/image": http.HandlerFunc(clipServer.ServeImage),
		// Session Highlight generated sound (#312): operator-gated audio byte
		// stream, same posture; no sound landed yet → 404.
		"GET /api/v1/highlights/{id}/sound": http.HandlerFunc(clipServer.ServeSound),
		// Voice Session audio recordings (ADR-0081): strictly GM-only chunked
		// Ogg/Opus streaming with Range and ?download=1 support.
		"GET /api/v1/recordings/{id}/audio": http.HandlerFunc(recordingAudio.ServeAudio),
		// Campaign Map images (#538, ADR-0060) — the second blob owner's byte route,
		// same posture as the Highlight clip/image mounts.
		"GET /api/v1/maps/{id}/image": http.HandlerFunc(mapImages.ServeImage),
		// Node portraits (#590) — the third blob owner's byte route, same posture.
		"GET /api/v1/knowledge/nodes/{id}/portrait": http.HandlerFunc(portraits.ServePortrait),
		// Scene backdrops (ADR-0072 amendment) — guarded byte mount.
		"GET /api/v1/scenes/{id}/backdrop": http.HandlerFunc(sceneBackdrops.ServeBackdrop),
		// Tenant Theme wallpaper assets (ADR-0076, #874) — guarded byte mount.
		"GET /api/v1/themes/{themeId}/assets/{surface}": http.HandlerFunc(themeAssets.ServeAsset),
		// Browser Planning Call WebSocket (ADR-0079) — GM-only full-duplex voice.
		browserPlanningCallWSPattern: http.HandlerFunc(browserHub.ServeWS),
		// Campaign bundle export (#290): streamed gzip download, operator-gated,
		// session AND tenant (#439) — a foreign-tenant campaign id is 404.
		exportMountPattern: http.HandlerFunc(bundleHandler.ServeExport),
		// Campaign bundle import (#291): multipart upload, operator-gated; the
		// POST method makes the guard demand the CSRF double-submit (ADR-0016)
		// the SPA satisfies with the script-readable glyphoxa_csrf cookie.
		importMountPattern: http.HandlerFunc(bundleHandler.ServeImport),
		// Foundry VTT import (#289): the same handler type converts the upload
		// to a bundle first (the converter never touches the database), then
		// imports it through the bundle path — one slot, one tenant rule, one
		// transaction. Same gate as the bundle import.
		foundryImportMountPattern: bundleHandler.ServeConvertedImport(
			foundry.UploadField, foundry.MaxUploadBytes, foundry.ConvertUpload),
	}
	if len(plainHandlers) != len(plainMountPolicy) {
		panic(fmt.Sprintf("plain mounts and plainMountPolicy disagree: %d handlers, %d policy rows — every plain mount must declare its posture (#446)",
			len(plainHandlers), len(plainMountPolicy)))
	}
	rows := plainMountRows(plainHandlers)
	guarded := auth.MustGuardMounts(policy, rows)

	mounts := []web.Mount{
		web.APIMount(campaignPath, campaignHandler),
		web.APIMount(authPath, authHandler),
		web.APIMount(providerPath, providerHandler),
		web.APIMount(voicePath, voiceHandler),
		web.APIMount(sessionPath, sessionHandler),
		web.APIMount(chatPath, chatHandler),
		web.APIMount(adminPath, adminHandler),
	}
	for _, g := range guarded {
		mounts = append(mounts, web.Mount{Path: g.Pattern, Handler: g.Handler})
	}
	mounts = append(mounts,
		// The OAuth redirects are the login carve-out (ADR-0015): public by
		// design, no session to require yet.
		web.Mount{Path: oauthLoginPath, Handler: http.HandlerFunc(oauth.Login)},
		web.Mount{Path: oauthCallbackPath, Handler: http.HandlerFunc(oauth.Callback)},
	)
	// Every non-bridge mount, before its body is read: the per-address Rate Limit.
	guardedMounts := guardMountsByAddress(policy, limitCfg, mounts)

	// VTT live bridge REST endpoints (/api/bridge/v1/..., ADR-0016 amendment,
	// #729): strict bearer-token auth (never cookies) with permissive
	// non-credentialed CORS, mounted outside MustGuardMounts so cookie routes
	// never gain Access-Control-Allow-Origin. WithCORS sits OUTSIDE GuardIP so
	// even outer per-IP 429 responses remain readable by browser VTT origins.
	bridgeHandler := &bridge.Handler{
		Store:           store,
		Limiter:         limiter,
		LimitCfg:        limitCfg,
		Quota:           quota,
		Audit:           auditRec,
		TrustedIPHeader: edge.ClientIPHeader,
		Log:             log,
	}
	bridgeMounts := bridgeHandler.Mounts()
	bridgePatterns := make([]string, 0, len(bridgeMounts))
	for p := range bridgeMounts {
		bridgePatterns = append(bridgePatterns, p)
	}
	slices.Sort(bridgePatterns)
	for _, p := range bridgePatterns {
		h := policy.GuardIP(bridgeMounts[p], limitCfg.IP, nil)
		guardedMounts = append(guardedMounts, web.Mount{Path: p, Handler: bridge.WithCORS(h)})
	}

	// Glyphoxa MCP Server (/mcp, ADR-0028 amendment, #731): Streamable HTTP
	// reusing #729 campaign-scoped machine tokens (never cookies) with
	// non-credentialed CORS outside GuardIP.
	var mcpRecap mcp.RecapEngine
	if recapEngine != nil {
		mcpRecap = recapEngine
	}
	mcpHandler := &mcp.Handler{
		Store:           store,
		Recap:           mcpRecap,
		Tools:           gxtSvc,
		Limiter:         limiter,
		LimitCfg:        limitCfg,
		Audit:           auditRec,
		TrustedIPHeader: edge.ClientIPHeader,
		Log:             log,
	}
	mcpMounts := mcpHandler.Mounts()
	mcpPatterns := make([]string, 0, len(mcpMounts))
	for p := range mcpMounts {
		mcpPatterns = append(mcpPatterns, p)
	}
	slices.Sort(mcpPatterns)
	for _, p := range mcpPatterns {
		h := policy.GuardIP(mcpMounts[p], limitCfg.IP, nil)
		guardedMounts = append(guardedMounts, web.Mount{Path: p, Handler: mcp.WithCORS(h)})
	}
	return guardedMounts
}

// publicProcedures is the interceptor stack's public set: the ONLY Connect
// procedures reachable without a session. Each is sessionless by nature and
// carries nothing a stranger should not see — the SPA's boot probe
// (GetCurrentUser answers CodeUnauthenticated itself), the login screen's
// posture probe (ADR-0055), and the join page's invitation preview (ADR-0065),
// which a visitor reads before they have signed in.
// TestPublicProcedures pins the list: adding to it must be deliberate.
var publicProcedures = []string{
	managementv1connect.AuthServiceGetCurrentUserProcedure,
	managementv1connect.AuthServiceGetAdmissionModeProcedure,
	managementv1connect.AuthServiceGetInvitationProcedure,
}

// runWebTier starts the web API server on ctx and blocks until it has fully shut
// down — Start binds the listener, then Wait returns only after the ctx-triggered
// graceful Shutdown has returned (issue #138 pinned this: Serve returning is NOT
// the end of the drain), so the caller's mgr.Shutdown and deferred pool.Close
// run after the drain for every handler that finishes within the grace period.
// The guarantee is bounded, not absolute: at the ShutdownGrace deadline the
// drain is abandoned — net/http does not close active connections — so a
// handler slower than the grace can still be running during teardown. Factored
// out so the keyless default-gate test can boot a fake-handler server and assert
// clean boot+shutdown without Postgres or Discord credentials.
func runWebTier(ctx context.Context, srv *web.Server) error {
	if err := srv.Start(ctx); err != nil {
		return fmt.Errorf("web: start server: %w", err)
	}
	srv.Wait()
	return nil
}
