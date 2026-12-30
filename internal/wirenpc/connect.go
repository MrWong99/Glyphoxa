package wirenpc

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/disgoorg/disgo"
	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/cache"
	"github.com/disgoorg/disgo/gateway"
	"github.com/disgoorg/snowflake/v2"

	"github.com/MrWong99/Glyphoxa/internal/observe"
	"github.com/MrWong99/Glyphoxa/internal/recording"
	gxvoice "github.com/MrWong99/Glyphoxa/pkg/voice"
	"github.com/MrWong99/Glyphoxa/pkg/voice/orchestrator"
	"github.com/MrWong99/Glyphoxa/pkg/voice/safego"
	"github.com/MrWong99/Glyphoxa/pkg/voice/tts"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
	"github.com/MrWong99/Glyphoxa/pkg/voice/wire"
	"github.com/MrWong99/Glyphoxa/pkg/voice/wire/codec"
)

// publishConnectionState publishes a [voiceevent.ConnectionStateChanged] onto bus,
// unless bus is nil (the env-only/bench paths carry no shared bus). It is the one
// seam the connection-state transitions go through so the nil-guard lives in one
// place (#123).
func publishConnectionState(bus *voiceevent.Bus, state voiceevent.ConnectionState, detail string) {
	if bus == nil {
		return
	}
	bus.Publish(voiceevent.ConnectionStateChanged{At: time.Now(), State: state, Detail: detail})
}

// countBargeCancels drives glyphoxa_voice_barge_cancels_total (A10): every
// confirmed barge the orchestrator announces on bus ([voiceevent.BargeDetected],
// published by BargeIn exactly when its yield cut a speaking turn) counts once.
// It returns the unsubscribe; a nil bus or recorder subscribes nothing.
func countBargeCancels(bus *voiceevent.Bus, m gxvoice.MetricsRecorder, guild string) (unsubscribe func()) {
	if bus == nil || m == nil {
		return func() {}
	}
	return voiceevent.On(bus, func(voiceevent.BargeDetected) { m.BargeCancelled(guild) })
}

// ClientCacheOpt is the cache configuration every Discord client that can carry
// a voice loop is built with: it keeps voice states.
//
// disgo caches NOTHING unless told to — a client's cache flags default to none,
// and a put into a cache whose flag is missing is silently dropped. The
// GuildVoiceStates intent alone therefore delivers who is in which voice
// channel and then forgets it, and every read of the voice-state cache finds it
// empty: a Planning Call's opening would wait forever for somebody who is
// sitting right there ([allowedOccupant]), and the web app's member picker
// would list nobody. Voice states are the only cache switched on; they are one
// small entry per connected member, kept current by the gateway.
//
// It is exported because the standing shared client is built in
// internal/presence, and the two builders must not drift apart: a session that
// borrows the standing client reads that client's cache.
func ClientCacheOpt() bot.ConfigOpt {
	return bot.WithCacheConfigOpts(cache.WithCaches(cache.FlagVoiceStates))
}

// connectAndServe runs ONE connect-and-serve cycle: build the Discord client,
// open the gateway, join the channel, assemble the pipeline, and pump audio
// until ctx is cancelled or the connection drops. It calls connected() once the
// join succeeds, marking when serving began; the caller resets its backoff only
// if the cycle then survives the healthy threshold (issue #141), so a
// long-lived session that later drops reconnects promptly while a
// join-then-immediate-fail cycle keeps backing off. Any error — or a clean return (a dropped
// gateway often reports none) — flows back to runWithReconnect, which decides
// whether to retry; only a cancelled ctx ends the loop.
//
// disclosed carries the once-per-Voice-Session guard for the session-start
// disclosure (#519) across the cycles of one Run — the message must not repeat
// on every reconnect. A nil pointer posts nothing (the paths that build a cycle
// outside Run).

// newDiscordClient is the disgo constructor seam (mirrors newLLM/newSTT/newTTS):
// a test swaps it to assert the owned path calls it and the shared-client path
// does NOT. Production always uses disgo.New.
var newDiscordClient = disgo.New

// acquireClient yields the Discord client for one connect-and-serve cycle. When
// cfg.Client is set it BORROWS the standing shared client (already gateway-open,
// owned by the presence) and reports owned=false so the caller never closes it;
// a provider error fails the cycle so runWithReconnect retries. Otherwise it
// builds and opens a per-cycle client (today's behavior) and reports owned=true.
func acquireClient(ctx context.Context, cfg Config, bus *voiceevent.Bus, log *slog.Logger) (client *bot.Client, owned bool, err error) {
	c, owned, _, err := acquireClientWithLatch(ctx, cfg, bus, log)
	return c, owned, err
}

func acquireClientWithLatch(ctx context.Context, cfg Config, bus *voiceevent.Bus, log *slog.Logger) (client *bot.Client, owned bool, latch *CloseLatch, err error) {
	if cfg.Client != nil {
		c, err := cfg.Client(ctx)
		if err != nil {
			return nil, false, nil, fmt.Errorf("wirenpc: standing Discord client unavailable: %w", err)
		}
		return c, false, nil, nil
	}

	// Per-cycle client: DAVE/MLS is wired at construction (it cannot be enabled
	// after disgo builds its VoiceManager). DaveOption() is a no-op stub unless the
	// binary was built with -tags dave; NewManager(WithDave(true)) then warns if
	// encryption was expected but unavailable.
	opts := []bot.ConfigOpt{
		// Own disgo's logger explicitly (A1): route it through the same filtered
		// app logger so the benign DAVE-decrypt noise is tamed even if disgo ever
		// stops reading slog.Default().
		bot.WithLogger(log),
		bot.WithDefaultGateway(),
		// disgo's default intents are IntentsNone, so the bot never receives its
		// own VoiceStateUpdate — leaving the voice conn's ChannelID nil and
		// segfaulting disgo's voice gateway on the VoiceServerUpdate join path.
		// GuildVoiceStates (+Guilds) is the minimum to populate that state.
		bot.WithGatewayConfigOpts(gateway.WithIntents(
			gateway.IntentGuilds | gateway.IntentGuildVoiceStates,
		)),
		// Keep the voice states that intent delivers ([ClientCacheOpt]).
		ClientCacheOpt(),
		gxvoice.DaveOption(),
		// Voice UDP transport hardening (#633): keepalive datagrams for the whole
		// connection lifetime (without them Discord silently stops routing inbound
		// RTP to a non-speaking Bot after ~13-15 min) plus the speaking-event
		// observer the media watchdog reads. Unconditional, unlike DaveOption —
		// there is no build in which the stock keepalive-less transport is right.
		// The standing shared client (internal/presence defaultClientBuilder) gets
		// the same option; a client without it runs deaf-after-15-minutes again.
		gxvoice.TransportOption(log, cfg.Metrics),
	}
	// Gateway IDENTIFY-budget observability (#486): count this per-cycle client's
	// IDENTIFYs at send time (via the identify rate-limiter wrapper, so a connect
	// that burns budget without reaching Ready still counts) and its RESUMEs on the
	// Resumed event. Only the OWNED client is instrumented here; the borrowed
	// standing client (handled above) is instrumented by the presence, so no
	// establishment is double-counted. A nil budget still installs the IDENTIFY
	// pacing, which protects the token and is not observability.
	latch = NewCloseLatch()
	opts = append(opts, GatewayBudgetClientOpts(cfg.Token, cfg.GatewayBudget,
		WithIdentifyBudgetStore(cfg.IdentifyBudgetStore),
		WithCloseLatch(latch),
	)...)
	// Standalone voice mode has no boot-owned presence to answer the tape consent
	// disclosure's buttons (#306, finding 5), so THIS per-cycle client must carry
	// the listener itself — otherwise every Consent/Revoke press fails. The all-mode
	// shared client (cfg.Client != nil, handled above) gets it from the presence.
	//
	// It MUST run off the gateway read goroutine: the handler does a DB upsert, a
	// publish, an authoritative reconcile (2nd DB round-trip + tape ctrl) and a
	// Discord REST reply, and stalling the read goroutine on all that misses
	// heartbeats → reconnect churn (the exact ADR-0010 hazard the presence guards
	// with async events — see internal/presence). So enable async event delivery
	// alongside the listener, mirroring defaultClientBuilder. Gated on the listener
	// so a nil-Tape cycle keeps today's synchronous, listener-free client unchanged.
	if l := tapeConsentListener(cfg.TapeConsent, cfg.TapeConsentBlobs, bus, log); l != nil {
		opts = append(opts,
			bot.WithEventListenerFunc(l),
			bot.WithEventManagerConfigOpts(bot.WithAsyncEventsEnabled()),
		)
	}
	c, err := newDiscordClient(cfg.Token, opts...)
	if err != nil {
		latch.Close()
		return nil, false, nil, fmt.Errorf("wirenpc: build Discord client: %w", err)
	}
	if err := c.OpenGateway(ctx); err != nil {
		latch.Close()
		gxvoice.CloseClient(context.Background(), c)
		return nil, false, nil, fmt.Errorf("wirenpc: open gateway: %w", err)
	}
	return c, true, latch, nil
}

func connectAndServe(ctx context.Context, cfg Config, guild, channel snowflake.ID, log *slog.Logger, connected func(), disclosed *sessionOnce) error {
	// Per-cycle context: everything this cycle spawns — the stage subscriber's
	// TTL-sweep goroutine (stageSub.Start), the Discord gateway, and the audio
	// loop — is bound to cycleCtx, so the deferred cancel reaps it at cycle end.
	// Without this a flapping Discord (issue #44) would leak one sweeper goroutine
	// per reconnect: the outer ctx only ends at process shutdown. cycleCtx is a
	// child of ctx, so a cancelled process still unwinds promptly (pipe.Run et al.
	// observe the cancellation), and runWithReconnect checks the OUTER ctx to
	// decide shutdown vs reconnect.
	// WithCancelCause so the media watchdog (#633) can end the cycle with
	// errMediaStall as the recorded cause; the return path below surfaces it to
	// runWithReconnect as a named, transient reason instead of a bare
	// context.Canceled.
	cycleCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	cycleCtx = safego.WithFallbackOnPanic(
		cycleCtx,
		log,
		safego.CounterFrom(cfg.Metrics),
		func(comp safego.Component, val any, _ []byte) {
			cancel(&FatalError{
				Reason: ReasonPanic,
				Err:    fmt.Errorf("panic (%s): %v", comp, val),
			})
		},
		slog.String("guild", guild.String()),
	)

	// The orchestrator bus is created here (not deeper) so the connection-state
	// transitions ride the SAME bus as the pipeline's events (#123). The web tier
	// injects ONE process-wide bus (cfg.Bus, issue #73) so the SSE relay subscribes
	// once and keeps observing events across reconnect cycles and sessions; the
	// env-only voice/bench paths leave it nil and get a fresh per-cycle bus (today's
	// behavior, unchanged). Hoisted above acquireClient so {connecting} is published
	// first thing each cycle, BEFORE the (possibly fatal) Discord client is acquired.
	bus := cfg.Bus
	if bus == nil {
		bus = voiceevent.NewBus()
	}
	publishConnectionState(bus, voiceevent.ConnectionConnecting, "")

	// Discord client: either the standing shared client the presence owns
	// (cfg.Client, #102) or a per-cycle client this loop builds and closes. The
	// shared client is already gateway-open and must NOT be closed here.
	client, owned, latch, err := acquireClientWithLatch(cycleCtx, cfg, bus, log)
	if err != nil {
		return err
	}
	if owned {
		defer func() {
			latch.Close()
			gxvoice.CloseClient(context.Background(), client)
		}()
	}

	mgr := gxvoice.NewManager(client,
		gxvoice.WithLogger(log),
		gxvoice.WithDave(gxvoice.DaveAvailable()),
		gxvoice.WithMetrics(cfg.Metrics),
	)
	defer mgr.Close()

	sess, err := joinVoiceChannel(cycleCtx, func(c context.Context) (*gxvoice.Session, error) {
		return mgr.Open(c, guild, channel)
	}, defaultJoinTimeout)
	if err != nil {
		return fmt.Errorf("wirenpc: join voice channel: %w", err)
	}
	defer sess.Close()
	// The join succeeded: mark when serving began. runWithReconnect resets the
	// backoff only if this cycle survives the healthy threshold (issue #141), so
	// a session that serves for a while and later drops reconnects on the initial
	// delay (issue #44) while a join-then-immediate-fail keeps backing off.
	connected()
	// Announce the Bot is connected and serving so the Session screen flips
	// connecting → connected live (#123). Rides the same bus as {connecting}.
	publishConnectionState(bus, voiceevent.ConnectionConnected, "")
	log.Info("joined voice channel", "guild", guild, "channel", channel, "npcs", npcNames(cfg.npcs))

	// Media-path liveness watchdog (#633): a per-cycle goroutine, bound to
	// cycleCtx like the stage subscriber's sweeper. It reads the transport
	// counters TransportOption installed (inert when the Session reports no
	// transport monitor — the test fakes, or a client built without the option),
	// emits the once-a-minute liveness line, and on a stall verdict cancels this
	// cycle with errMediaStall so runWithReconnect rebuilds the connection.
	// Config.MediaStallWindow: 0 = default, negative = verdict off (log only).
	stallWindow := cfg.MediaStallWindow
	if stallWindow == 0 {
		stallWindow = defaultMediaStallWindow
	}
	safego.Go(cycleCtx, safego.ComponentWireNPC, func() {
		newMediaWatchdog(sess.MediaLiveness, cancel, cfg.MediaSuspect, cfg.Metrics, log, guild.String(), stallWindow).run(cycleCtx)
	})
	defer countBargeCancels(bus, cfg.Metrics, guild.String())()

	// One Codec instance serves both directions: DecodeInbound (called from the
	// single Pipeline.Run goroutine) and PlaybackSource (called from the playback
	// worker) — the codec documents this split as concurrency-safe. codec.New()
	// is the real Opus transcoder under -tags opus and a fail-fast stub
	// (ErrCodecUnavailable) otherwise, so this binary needs no build-tag
	// knowledge: a default build still constructs and runs, just deaf+mute.
	// Living in the shared Run core, this audio path covers BOTH the hardcoded
	// and the RunFromDB paths (RunFromDB resolves the NPC then delegates here).
	//
	// codec_decode / codec_encode (#125): the codec stamps the per-frame Opus<->PCM
	// costs against cfg.StageMetrics. A nil StageMetrics (env-only) keeps the no-op
	// default via WithMetrics; the stub build accepts and ignores the same option.
	cdc := codec.New(codec.WithMetrics(cfg.StageMetrics))

	// Outbound (speak): the PlaybackPump drives the codec's PlaybackSource onto
	// the Session, one sentence at a time (Session.Play auto-interrupts, so
	// overlapping playback would clip sentences). The TeeSynthesizer wraps the
	// real ElevenLabs synthesizer and tees each synthesized chunk to the pump
	// while the orchestrator's TTS stage keeps draining-and-dropping it (ADR-0021
	// intact).
	//
	// pump.Close() blocks until the playback worker has exited; the deferred
	// Close must run BEFORE sess.Close() so a mid-flight Play cannot race the
	// Session teardown. defers run LIFO and this registers after sess.Close()
	// (line above), and pipe.Run's own deferred cancel stops the Conversation
	// first — so teardown order is conv-stop → pump.Close() → sess.Close(), which
	// is the deterministic ordering the pump's Close() contract requires.
	// The orchestrator bus was created at the top of this cycle (so the tee can
	// publish FirstAudio and the pump FirstOpus onto the same bus the conversation's
	// stages publish on and the metrics/SSE subscribers read) and already carries
	// this cycle's connection.state{connecting}/{connected} (#123).
	// audioPumpTapOptions adds the outbound (agent-speech) tap for the rollover
	// tape (when armed) and/or session audio recorder (when wired on a Voice
	// Session); nil tape + nil recorder → no option → unchanged playback.
	// pumpRecorderOptions adds the #606 inter-sentence gap histogram and look-ahead
	// lane counters against cfg.StageMetrics, the same recorder codec.WithMetrics
	// above stamps its per-frame costs on; a no-op recorder adds no option.
	var rec *recording.Recorder
	if cfg.planning == nil {
		rec = cfg.Recorder
	}
	pumpOpts := append(audioPumpTapOptions(cfg.Tape, rec), pumpRecorderOptions(cfg.StageMetrics)...)
	pumpOpts = append(pumpOpts, wire.WithPumpContext(cycleCtx))
	pump := wire.NewPlaybackPump(sess, cdc, log, bus, pumpOpts...)
	defer pump.Close()

	// cfg.keys.tts is the resolved BYOK TTS key (issue #69): the decrypted saved
	// key when one is configured, or "" to fall back to ELEVENLABS_API_KEY. The
	// synthesizer comes with its connection kept warm for the cycle (#702), on
	// the configured transport. releaseSynth closes the client — on the websocket
	// transport, its dialogue sockets — and, deferred here, runs right before
	// pump.Close(): the Conversation is stopped by then, so no sentence is being
	// started, and a sentence still draining ends with its cancelled cycle ctx.
	teeSynth, releaseSynth := newCycleSynth(cycleCtx, bus, cfg, pump, log)
	defer releaseSynth()

	// Attach the orchestrator-sibling latency subscriber (A2/#10): it derives the
	// SLO histograms (response_latency, address_detect, per-sentence tts_ttfb) from
	// the turn-correlated bus events and feeds cfg.StageMetrics. Subscribe wires
	// the handlers (deferred unsubscribe); Start runs the TTL sweep for the run's
	// lifetime so abandoned/barged turns don't leak per-turn state. A nil
	// StageMetrics (keyless) makes the subscriber a no-op via observe.Discard.
	stageSub := observe.NewStageSubscriber(cfg.StageMetrics, observe.WithTurnLog(log))
	defer stageSub.Subscribe(bus)()
	stageSub.Start(cycleCtx)

	// Butler text delivery (#299, #297 decision 2): a poster over the BORROWED
	// Discord client that writes into the voice channel's text chat, so a Butler
	// answering as text posts there. It reuses this cycle's client and channel; the
	// TextSink is set on butler-role specs only inside rosterDepsForLive.
	textPoster := newVoiceChannelPoster(client, channel)

	// Everything above is the Discord side of the cycle; from here on it serves
	// the Conversation [serveJoined] hands it.
	return serveJoined(bus, log, cfg, teeSynth, pump, textPoster, func(conv *orchestrator.Conversation, _ *Roster) error {
		return servePipeline(cycleCtx, cfg, bus, log, client, guild, channel, disclosed, conv, cdc, sess)
	})
}

// serveJoined is the half of a connect cycle that does not care how the cycle
// got its voice connection: it builds the Conversation — with its roster already
// following the session's mutes and Stand-ins ([buildCycle]) — hands it to serve,
// and undoes the wiring when serve returns. It is the ONE place a cycle gets its
// Conversation from: [connectAndServe] calls it once Discord is joined, and the
// Discord-less cycle of the end-to-end tests (TestCycles) calls it too, so what
// those tests prove about a cycle's roster is proven about this call site.
func serveJoined(bus *voiceevent.Bus, log *slog.Logger, cfg Config, synth tts.Synthesizer, pump playbackPump, textPoster func(ctx context.Context, text string) error, serve func(conv *orchestrator.Conversation, roster *Roster) error) error {
	conv, roster, release, err := buildCycle(bus, log, cfg, synth, pump, textPoster)
	if err != nil {
		return err
	}
	defer release()
	return serve(conv, roster)
}

// servePipeline is the Discord side of serving a built Conversation: the tape
// consent wiring, the session-start disclosure, the highlight detector and the
// inbound pipeline, which runs until the cycle ends. For a Planning Call
// ([Config.planning]) it also runs the cycle's opening and makes the inbound
// loop deaf to everyone the call does not hear.
func servePipeline(cycleCtx context.Context, cfg Config, bus *voiceevent.Bus, log *slog.Logger, client *bot.Client, guild, channel snowflake.ID, disclosed *sessionOnce, conv *orchestrator.Conversation, cdc *codec.Codec, sess *gxvoice.Session) error {
	// Rollover-tape & session-recording consent (#306, ADR-0051, ADR-0081):
	// reconcile Tape and/or Recorder against the durable consent rows on every
	// (campaign-filtered) TapeConsentChanged and via the cross-pod poller when
	// capture is active. Planning Calls never carry a Tape or Recorder.
	var rec *recording.Recorder
	if cfg.planning == nil {
		rec = cfg.Recorder
	}
	defer wireTapeConsent(cycleCtx, bus, consentReconcilers(cfg.Tape, rec), cfg.CampaignID, cfg.TapeConsent, cfg.TapeConsentReconcileInterval, log)()

	// Session-start disclosure (#519, and #306's consent flow folded into it): the
	// voice channel is the only surface that reaches the players, and transcription
	// is always on — so the Bot posts the transcription notice (plus the tape's
	// disclosure + Consent/Revoke buttons when the Campaign is armed) to the bound
	// text chat as ONE message. Guarded by disclosed so it lands once per Voice
	// Session, not once per reconnect cycle. Best-effort: a failed post must not
	// tear the session down — capture stays consent-gated (only prior consenters
	// are taped) — so it is logged with the remedy, the loop continues, and the
	// next reconnect cycle tries the post again.
	discloseSession(cycleCtx, client, channel, cfg, disclosed, log)

	// Bind this cycle's recording disclosure poster for mid-session /record start
	// (ADR-0081). Cleared when the cycle exits so a stale Discord client is never
	// used across reconnects.
	if cfg.planning == nil && cfg.OnRecordingDisclosure != nil {
		cfg.OnRecordingDisclosure(bindRecordingDisclosure(client, channel, cfg, disclosed, log))
		defer cfg.OnRecordingDisclosure(nil)
	}

	// Inbound (hear): the pipeline pumps Session.Inbound through the same Codec's
	// DecodeInbound into the orchestrator. It tags its inbound counters (A2) with
	// the guild and shares the run's MetricsRecorder.
	//
	// WithSilenceClock drives VAD endpointing during the inbound packet gap a
	// paused speaker leaves (issue #91): Discord sends a few Opus silence frames
	// then stops sending entirely, so without a steady silence clock the VAD never
	// sees the trailing silence and each line lands one utterance late. The clock
	// runs at the VAD frame geometry (vadSampleRate/vadFrameMs) so silero endpoints
	// ~vadMinSilenceFrames*vadFrameMs (= 384 ms) after the speaker stops — the
	// natural cadence the bargeConfirm/floorCoalesce windows already account for.
	// Session Highlights detector (#307, ADR-0051): built ONLY when the campaign is
	// armed (Tape set) AND a highlight sink is wired. It subscribes to STTFinal off
	// the bus and consumes the decoded-PCM tap; both are non-blocking (ADR-0020). A
	// nil detector (highlights off, or provider build failed) adds no option and no
	// bus subscriber, so the loop is byte-identical. Per-cycle state: Close on exit
	// (a leak is a #44-class bug).
	detector := buildHighlightDetector(cfg, bus, log)
	if detector != nil {
		defer detector.Close()
	}

	// audioInboundTapOptions adds the inbound (consented Speaker) fan-out tap for
	// the rollover tape (when armed) and/or session audio recorder (when wired on
	// a Voice Session); nil tape + nil recorder → no option → byte-identical loop.
	// highlightPCMOptions adds the detector's decoded-PCM tap (#307) when built.
	// activityInboundOptions adds the Idle Close activity mark (ADR-0061) when the
	// Voice Instance armed a watchdog; nil Activity → no option → unchanged loop.
	pipeOpts := append([]wire.Option{wire.WithSilenceClock(vadSampleRate, vadFrameMs)}, audioInboundTapOptions(cfg.Tape, rec)...)
	pipeOpts = append(pipeOpts, highlightPCMOptions(detector)...)
	pipeOpts = append(pipeOpts, activityInboundOptions(cfg.Activity)...)
	// planningInboundOptions adds a Planning Call's speaker filter (ADR-0074); a
	// Voice Session gets no option and hears everyone, as before.
	pipeOpts = append(pipeOpts, planningInboundOptions(cfg.planning)...)
	pipe := wire.NewPipeline(conv, cdc, log, cfg.Guild, cfg.Metrics, pipeOpts...)

	// A Planning Call opens itself (ADR-0074): the Butler greets once somebody it
	// hears is in the channel and audio can go out. The subscriptions are made
	// HERE, before pipe.Run registers the Conversation's reactors — the order
	// [planningRun.wireOpening] depends on — and the loop is bound to the cycle,
	// so a dropped connection ends it and the next cycle resumes the wait.
	if run := cfg.planning; run != nil {
		probe := liveOpeningProbe(client.Caches, client.ApplicationID, guild, channel, sess.MediaLiveness, run)
		defer run.startOpening(cycleCtx, bus, log, cfg.butlerTarget(), probe)()
	}
	return resolveStallCause(cycleCtx, pipe.Run(cycleCtx, sess))
}

// buildCycle builds one live cycle's Conversation TOGETHER WITH the wiring that
// keeps its freshly built roster equal to the session's state. buildConversation
// assembles the roster from the Agents alone, with nobody muted and no Stand-in
// in it; a cycle that served on that roster as-is would be wrong in ways nothing
// else shows — a Stand-in announced in the channel, recorded in the read model,
// shown as live in the web app, and never answering. So the two are one step,
// and [serveJoined] is its only caller outside the tests of this function.
//
// release unsubscribes the wiring and then closes the per-cycle VAD session
// (not the shared Silero engine — see buildConversation; without it each
// reconnect cycle, issue #44, would leak a Silero session nothing ever closed).
func buildCycle(bus *voiceevent.Bus, log *slog.Logger, cfg Config, synth tts.Synthesizer, pump playbackPump, textPoster func(ctx context.Context, text string) error) (conv *orchestrator.Conversation, roster *Roster, release func(), err error) {
	conv, roster, cleanup, err := buildConversation(cycleConversationDeps(bus, log, cfg, synth, pump, textPoster))
	if err != nil {
		return nil, nil, nil, fmt.Errorf("wirenpc: build pipeline: %w", err)
	}

	// Mute control (#211): subscribe roster.SetMuted to MuteChanged so a GM mute
	// (web panel or /glyphoxa mute) de-routes the NPC live, and seed the current
	// mute state so a mid-session Discord RECONNECT re-applies the mutes onto the
	// freshly-rebuilt roster. nil Mutes = feature off, so both are inert (voice
	// standalone / bench unchanged).
	unwireMutes := wireMutes(bus, roster, cfg.Mutes)

	// Stand-ins (ADR-0066): put the session's active Stand-ins back — this is
	// what carries them across a mid-session reconnect — and follow every later
	// change. The notice in the channel is not posted again. nil StandIns =
	// feature off.
	unwireStandIns := wireStandIns(bus, roster, cfg.StandIns, cfg.CampaignID)

	return conv, roster, func() {
		unwireStandIns()
		unwireMutes()
		cleanup()
	}, nil
}

// resolveStallCause surfaces a watchdog verdict as errMediaStall so
// runWithReconnect logs the real reason (classifyFatal does not know it, so it
// stays transient and the backed-off rebuild proceeds). Only a cancellation is
// rewritten: a cycle that died of an independent error in the same watchdog
// tick keeps that error — rewriting it could hide a fatal classification.
func resolveStallCause(cycleCtx context.Context, err error) error {
	if errors.Is(err, context.Canceled) {
		cause := context.Cause(cycleCtx)
		if errors.Is(cause, errMediaStall) {
			return errMediaStall
		}
		var fe *FatalError
		if errors.As(cause, &fe) {
			return fe
		}
	}
	return err
}

// defaultJoinTimeout bounds the voice-channel join. Discord answers a join with
// VOICE_STATE_UPDATE + VOICE_SERVER_UPDATE and disgo's conn.Open waits for them
// with no deadline of its own — a channel the Bot cannot CONNECT to, a non-voice
// channel, or an id outside the guild simply never answers, which used to hang
// the cycle (and the Voice Session) forever.
const defaultJoinTimeout = 30 * time.Second

// errJoinTimeout names the join that Discord never answered, so the reconnect
// loop and the operator see a reason rather than a bare deadline error.
var errJoinTimeout = errors.New("wirenpc: no voice server answer within the join timeout")

// ReasonVoiceJoinTimeout is the [FatalError] reason for a voice join Discord
// never answered [maxJoinTimeouts] cycles in a row before the session ever
// joined. One unanswered join can be a blip; three in a row on a session that
// never got in is a channel the Bot cannot join (no Connect permission, not a
// voice channel, outside the server), and retrying it forever only leaves the
// session idling without a Bot until the idle close. Once a session has joined,
// join timeouts are a Discord outage and stay transient (runWithReconnect).
const ReasonVoiceJoinTimeout = "voice_join_timeout"

// maxJoinTimeouts is how many consecutive join timeouts end the session.
const maxJoinTimeouts = 3

// joinTimeoutFatal wraps the last join timeout as the terminal failure, in words
// the GM reads on the Session screen.
func joinTimeoutFatal(err error) *FatalError {
	return &FatalError{
		Reason: ReasonVoiceJoinTimeout,
		Err: fmt.Errorf("the Bot could not join the voice channel (%d attempts); check that it can see the channel "+
			"and has the Connect and Speak permissions there: %w", maxJoinTimeouts, err),
	}
}

// joinVoiceChannel runs open under a join deadline. A deadline that fires while
// the OUTER ctx is still live is reported as errJoinTimeout; a cancelled outer
// ctx (a GM Stop during the join) keeps surfacing as the plain cancellation the
// reconnect loop already classifies. disgo opens the gateway/UDP on its own
// background ctx, so cancelling the join ctx after a successful Open is safe.
func joinVoiceChannel(ctx context.Context, open func(context.Context) (*gxvoice.Session, error), timeout time.Duration) (*gxvoice.Session, error) {
	joinCtx, cancelJoin := context.WithTimeout(ctx, timeout)
	defer cancelJoin()
	sess, err := open(joinCtx)
	if err != nil && ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
		return nil, fmt.Errorf("%w: %w", errJoinTimeout, err)
	}
	return sess, err
}
