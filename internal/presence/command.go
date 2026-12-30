package presence

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/snowflake/v2"
	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/audit"
	"github.com/MrWong99/Glyphoxa/internal/limits"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/wirenpc"
	"github.com/MrWong99/Glyphoxa/pkg/voice/safego"
)

// interactionTimeout bounds an interaction's work until its first response, well
// under Discord's 3s initial-response deadline: past it Discord drops the
// interaction token and the reply fails. It is ONE budget, started when dispatch
// begins and shared by the Gate's authorization and the handler (S6) — the two
// used to get 2s and 2.5s back to back, 4.5s in the worst case.
const interactionTimeout = 2500 * time.Millisecond

// gateAuthTimeout caps the Gate's Guild→Tenant DB read (#490) inside that budget,
// so a slow DB still leaves the handler time to answer: a timeout fails closed as
// a clean ErrWrongGuild reject.
const gateAuthTimeout = 2 * time.Second

// commandGroup is the primary grouped-command prefix (ADR-0010): admin/session
// commands register as `/glyphoxa <sub>`, merged into one SlashCommandCreate.
// High-frequency commands (e.g. /roll) stay flat.
const commandGroup = "glyphoxa"

// recordCommandGroup is the grouped-command prefix for Session Audio Recording
// commands (`/record start|stop|status`, ADR-0081).
const recordCommandGroup = "record"

// commandGroups maps each allowed top-level grouped slash command prefix to the
// top-level description Discord requires for the merged command (its
// subcommands carry their own descriptions).
var commandGroups = map[string]string{
	commandGroup:       "Glyphoxa game-master commands",
	recordCommandGroup: "Record the live voice session audio.",
}

// Handler runs one slash-command interaction. It owns the user-facing reply:
// domain errors (a malformed argument) are reported with ic.ReplyEphemeral and
// the handler returns nil; a returned error is an UNEXPECTED failure, which the
// Registry logs and answers with a generic ephemeral message. Either way the
// interaction is never left silently un-answered.
type Handler func(ctx context.Context, ic *Interaction) error

// AutocompleteHandler produces choices for an in-progress option value. A nil
// AutocompleteHandler on a Command means the command has no autocomplete.
type AutocompleteHandler func(ctx context.Context, ac *Autocomplete) ([]discord.AutocompleteChoice, error)

// Command is one registered slash command. Path is either a flat name ("roll")
// or a grouped `"<group> <sub>"` (e.g. `"glyphoxa start"` or `"record start"`,
// ADR-0010/ADR-0081) — the Registry merges every `"<group> *"` Path for a known
// group in [commandGroups] into ONE SlashCommandCreate whose subcommands are
// the individual Paths.
type Command struct {
	Path        string
	Description string
	Options     []discord.ApplicationCommandOption
	// GMOnly false = anyone in the configured Guild (Gate.CheckGuild only); true
	// = a GM per the Gate's GMChecker (Gate.CheckGM, ADR-0055).
	GMOnly bool
	Handle Handler
	// Autocomplete is optional. A GM-only command returns empty choices to a
	// non-GM so a command's option names never leak (handled by dispatch).
	Autocomplete AutocompleteHandler
}

// Registry holds the slash-command surface: it produces the per-Guild command
// definitions and dispatches inbound interactions to the registered handler,
// authorizing each server-side via the Gate. It is the shared contract issues
// #108/#120/#211 register additional commands against.
type Registry struct {
	gate *Gate
	log  *slog.Logger

	// responseTimeout bounds a handler until it first responds (Discord's 3s
	// deadline); a Defer stops it so a slow deferred handler's own work is not
	// killed. Field (not the const) so tests drive it with a short deadline.
	responseTimeout time.Duration

	// active gates every inbound-interaction path (#492, ADR-0057 (c)). Discord
	// delivers every INTERACTION_CREATE to EVERY gateway session on a shared central
	// token (P5), so N Voice Instances would each try to handle the same interaction.
	// Only the elected presence owner is active; a non-owner drops the duplicate
	// events it still receives. Atomic so the OwnerElector can flip it from its own
	// goroutine while the disgo event goroutines read it. Default true: a -mode all
	// node and the legacy standalone node are always their own single owner; the
	// -mode voice WORKER flips this false at boot and the elector turns it on only
	// once this Instance wins the presence_owner row.
	active atomic.Bool

	// audit, when set ([Registry.SetAudit]), records every slash command the
	// elected owner dispatched — who ran what in which Guild, and how it ended
	// (ADR-0068). Autocomplete and component clicks are not recorded.
	audit audit.Sink

	// limiter, when set ([Registry.SetLimiter]), bounds slash commands per
	// Discord user (ADR-0069). Nil is unlimited.
	limiter   *limits.Limiter
	slashRate limits.Rate

	mu    sync.RWMutex
	cmds  map[string]Command // dispatch key -> command
	order []string           // registration order, for deterministic Definitions
	// componentHandlers are the message-component (button/select) listeners, invoked
	// in registration order for every component interaction. Each decides by custom
	// id whether it owns the interaction (the tape-consent buttons, #306); a handler
	// that does not own it returns without responding. Registered at boot alongside
	// commands (they need no Guild registration — buttons carry their own ids).
	componentHandlers []func(*events.ComponentInteractionCreate)
}

// NewRegistry builds an empty Registry over a Gate. Register commands at boot,
// before the presence opens its gateway.
func NewRegistry(gate *Gate, log *slog.Logger) *Registry {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	r := &Registry{gate: gate, log: log, cmds: map[string]Command{}, responseTimeout: interactionTimeout}
	// Default active: -mode all and the legacy standalone node are always their own
	// single presence owner. The -mode voice worker calls SetActive(false) at boot
	// and lets its OwnerElector flip it on only when it wins the election (#492).
	r.active.Store(true)
	return r
}

// SetActive flips whether this Registry acts on inbound interactions (#492,
// ADR-0057 (c)). The OwnerElector calls it: true once this Voice Instance wins the
// presence_owner election, false when it loses or drains. An inactive Registry
// early-returns from every interaction path — HandleCommand, HandleAutocomplete,
// HandleComponent — so a non-owner drops the duplicate events Discord still
// delivers to it (every session on a shared token receives the full stream, P5),
// making N Voice Instances on one central token safe. Atomic; safe to call from
// the elector goroutine while disgo event goroutines read it.
func (r *Registry) SetActive(active bool) { r.active.Store(active) }

// Register adds commands to the surface. Boot-time only (before the first
// Ensure); the dispatch key is the command's Path.
func (r *Registry) Register(cmds ...Command) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range cmds {
		if _, dup := r.cmds[c.Path]; !dup {
			r.order = append(r.order, c.Path)
		}
		r.cmds[c.Path] = c
	}
}

// RegisterComponentHandler adds a message-component (button/select) listener,
// invoked for every component interaction (#306). Boot-time only. The handler owns
// its own custom-id namespace and must ignore interactions it does not recognise.
func (r *Registry) RegisterComponentHandler(h func(*events.ComponentInteractionCreate)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.componentHandlers = append(r.componentHandlers, h)
}

// HandleComponent is the disgo listener for message-component interactions: it
// fans the event out to every registered component handler, each of which decides
// by custom id whether the interaction is theirs.
func (r *Registry) HandleComponent(e *events.ComponentInteractionCreate) {
	defer safego.Recover(safego.WithLogger(context.Background(), r.log), safego.ComponentPresence)
	if !r.active.Load() {
		// Non-owner (#492): drop the duplicate component interaction; the elected owner
		// runs its handlers.
		return
	}
	r.mu.RLock()
	handlers := r.componentHandlers
	r.mu.RUnlock()
	for _, h := range handlers {
		safego.Call(safego.WithLogger(context.Background(), r.log), safego.ComponentPresence, func() {
			h(e)
		})
	}
}

// Definitions is the per-Guild registration payload: flat commands as their own
// SlashCommandCreate, and every `"<group> <sub>"` merged into ONE command per
// known group in [commandGroups] carrying each sub as a SubCommand option
// (ADR-0010/ADR-0081). Flat commands come first, then the merged groups, in
// deterministic registration order.
func (r *Registry) Definitions() []discord.ApplicationCommandCreate {
	r.mu.RLock()
	defer r.mu.RUnlock()

	var flat []discord.ApplicationCommandCreate
	groups := make(map[string]*discord.SlashCommandCreate, len(commandGroups))
	var groupOrder []string

	for _, path := range r.order {
		c := r.cmds[path]
		prefix, sub, isSub := strings.Cut(path, " ")
		if !isSub {
			flat = append(flat, discord.SlashCommandCreate{
				Name:        path,
				Description: c.Description,
				Options:     c.Options,
			})
			continue
		}
		desc, known := commandGroups[prefix]
		if !known {
			// A stray grouped Path not listed in commandGroups is a programming
			// error; drop it rather than emit a bad command.
			r.log.Warn("presence: ignoring command with unknown group prefix", "path", path)
			continue
		}
		g, ok := groups[prefix]
		if !ok {
			g = &discord.SlashCommandCreate{Name: prefix, Description: desc}
			groups[prefix] = g
			groupOrder = append(groupOrder, prefix)
		}
		g.Options = append(g.Options, discord.ApplicationCommandOptionSubCommand{
			Name:        sub,
			Description: c.Description,
			Options:     c.Options,
		})
	}

	defs := make([]discord.ApplicationCommandCreate, 0, len(flat)+len(groupOrder))
	defs = append(defs, flat...)
	for _, prefix := range groupOrder {
		defs = append(defs, *groups[prefix])
	}
	return defs
}

// SetAudit wires the Audit Trail sink for slash commands (ADR-0068). Call it
// before the presence starts dispatching; nil turns recording off.
func (r *Registry) SetAudit(sink audit.Sink) { r.audit = sink }

// SetLimiter bounds slash commands per Discord user at rate (ADR-0069). Call
// it before the presence starts dispatching; a nil limiter is unlimited.
func (r *Registry) SetLimiter(l *limits.Limiter, rate limits.Rate) {
	r.limiter, r.slashRate = l, rate
}

// slashSlowDown is the ephemeral answer to a command past the user's budget.
const slashSlowDown = "You're sending commands too quickly. Wait a moment and try again."

// recordCommand writes one slash command's Audit Trail row.
func (r *Registry) recordCommand(ctx context.Context, key string, ic *Interaction, tenantID uuid.UUID, outcome string, took time.Duration) {
	if r.audit == nil {
		return
	}
	e := storage.AuditEvent{
		Source:         storage.AuditSourceDiscord,
		Action:         "/" + key,
		Outcome:        outcome,
		ActorDiscordID: ic.userID,
		Duration:       took,
	}
	if ic.guildID != "" {
		e.Targets = map[string]string{"guild_id": ic.guildID}
	}
	if tenantID != uuid.Nil {
		e.TenantID = &tenantID
	}
	// audit.Recorder.Record writes the log line synchronously and enqueues the
	// DB insert without blocking, so calling it directly keeps one concurrency
	// model across Discord and web entry points (#749).
	r.audit.Record(ctx, e)
}

// HandleCommand is the disgo listener for slash-command interactions. It builds
// an Interaction over the event and dispatches it; every path answers the
// interaction (a reply or an ephemeral error), never a silent drop.
func (r *Registry) HandleCommand(e *events.ApplicationCommandInteractionCreate) {
	defer safego.Recover(safego.WithLogger(context.Background(), r.log), safego.ComponentPresence)
	data, ok := e.Data.(discord.SlashCommandInteractionData)
	if !ok {
		// We register only slash commands, so a non-slash application command is
		// never expected; ignore it rather than panic on the type assertion.
		return
	}
	ic := &Interaction{
		guildID:        snowflakePtrString(e.GuildID()),
		userID:         e.User().ID.String(),
		voiceChannelID: invokerVoiceChannel(e),
		opts:           data,
		resp:           &eventResponder{event: e},
	}
	r.dispatch(context.Background(), dispatchKey(data.CommandName(), data.SubCommandName), ic)
}

// dispatch is the transport-agnostic command core: look up, authorize, run. It
// is separated from HandleCommand so it can be unit-tested with a fake
// Interaction (a fake responder + fake options), no live Discord event needed.
func (r *Registry) dispatch(base context.Context, key string, ic *Interaction) {
	if !r.active.Load() {
		// Not the elected presence owner (#492): drop the duplicate interaction Discord
		// delivered to this session's token. No reply — another Voice Instance (the
		// owner) answers it; replying here would double-respond the user.
		return
	}
	// One first-response deadline for the whole interaction (S6): the Gate and the
	// handler draw on the same budget, so the first reply always beats Discord's 3s.
	deadline := time.Now().Add(r.responseTimeout)
	ic.log = r.log
	cmd, ok := r.lookup(key)
	if !ok {
		_ = ic.ReplyEphemeral("Unknown command.")
		r.log.Warn("presence: unknown slash command", "command", key)
		return
	}
	// The per-user slash budget comes before the Gate's database read, and a
	// refusal writes no Audit Trail row (ADR-0069).
	if ok, _ := r.limiter.Allow(limits.ScopeSlash, "d:"+ic.userID, r.slashRate); !ok {
		r.limiter.Refused("slash", limits.ScopeSlash)
		_ = ic.ReplyEphemeral(slashSlowDown)
		return
	}
	// Authorize does a Guild→Tenant DB read (#490); bound it inside the budget (this
	// runs on the disgo event goroutine, so a hung DB must not stall it).
	authCtx, authCancel := context.WithDeadline(base, earlier(deadline, time.Now().Add(gateAuthTimeout)))
	tenantID, err := r.gate.Authorize(authCtx, ic.guildID, ic.userID, cmd.GMOnly)
	authCancel()
	if err != nil {
		_ = ic.ReplyEphemeral(gateMessage(err))
		r.recordCommand(base, key, ic, uuid.Nil, "denied", 0)
		return
	}
	// Thread the resolved Tenant into the handler: every campaign read below is
	// tenant-scoped (#490), so a command only ever touches its own Tenant's data.
	ic.tenantID = tenantID
	// Bound the handler by Discord's ~3s first-response deadline via a watchdog
	// that cancels the ctx. A Defer (which ACKs within that window and opens the
	// minutes-long follow-up window) stops the watchdog so a slow deferred handler
	// — #120's transcript search — is not killed at the deadline. After a Defer,
	// ic routes replies through Followup, so a handler error still reaches the
	// user instead of a Discord 40060 ("already acknowledged") on CreateMessage.
	ctx, cancel := context.WithCancel(base)
	defer cancel()
	watchdog := time.AfterFunc(time.Until(deadline), cancel)
	defer watchdog.Stop()
	ic.onDefer = func() { watchdog.Stop() }
	start := time.Now()
	outcome := storage.AuditOutcomeOK
	panicked := safego.Call(
		safego.WithLogger(ctx, r.log, slog.String("command", key)),
		safego.ComponentPresence,
		func() {
			if err := cmd.Handle(ctx, ic); err != nil {
				outcome = "error"
				r.log.Error("presence: slash command handler failed", "command", key, "err", err)
				_ = ic.ReplyEphemeral("Something went wrong handling that command.")
			}
		},
	)
	if panicked {
		outcome = "error"
		_ = ic.ReplyEphemeral("Something went wrong handling that command.")
	}
	r.recordCommand(base, key, ic, tenantID, outcome, time.Since(start))
}

// HandleAutocomplete is the disgo listener for autocomplete interactions. It
// always responds with a choice slice (possibly empty), so a focused option
// never hangs.
func (r *Registry) HandleAutocomplete(e *events.AutocompleteInteractionCreate) {
	defer safego.Recover(safego.WithLogger(context.Background(), r.log), safego.ComponentPresence)
	data := e.Data
	ac := &Autocomplete{
		guildID: snowflakePtrString(e.GuildID()),
		userID:  e.User().ID.String(),
		data:    data,
	}
	r.handleAutocomplete(context.Background(), dispatchKey(data.CommandName, data.SubCommandName), ac, eventAutocompleteResponder{event: e})
}

// handleAutocomplete is the testable autocomplete core: the send is injectable so a
// test can assert whether ANY response was sent. A non-owner (#492) DROPS the
// interaction entirely — it sends NO AutocompleteResult at all (not an empty choice
// list), because the elected owner answers it; a stray empty result from a non-owner
// would race the owner's real choices.
func (r *Registry) handleAutocomplete(base context.Context, key string, ac *Autocomplete, resp autocompleteResponder) {
	defer safego.Recover(safego.WithLogger(base, r.log, slog.String("command", key)), safego.ComponentPresence)
	if !r.active.Load() {
		return
	}
	_ = resp.result(r.autocompleteChoices(base, key, ac))
}

// autocompleteChoices is the testable autocomplete core: it returns the handler
// choices, or an EMPTY (never nil) slice when the command is unknown, has no
// autocomplete, the invoker is not authorized (no name leak), or the handler
// fails.
func (r *Registry) autocompleteChoices(base context.Context, key string, ac *Autocomplete) []discord.AutocompleteChoice {
	empty := []discord.AutocompleteChoice{}
	cmd, ok := r.lookup(key)
	if !ok || cmd.Autocomplete == nil {
		return empty
	}
	// The same single budget as dispatch (S6): authorization and choices together.
	deadline := time.Now().Add(r.responseTimeout)
	authCtx, authCancel := context.WithDeadline(base, earlier(deadline, time.Now().Add(gateAuthTimeout)))
	tenantID, err := r.gate.Authorize(authCtx, ac.guildID, ac.userID, cmd.GMOnly)
	authCancel()
	if err != nil {
		return empty
	}
	// Tenant-scope the autocomplete so a command's campaign choices are leak-free
	// (a foreign Tenant's campaigns never appear, #490).
	ac.tenantID = tenantID
	ctx, cancel := context.WithDeadline(base, deadline)
	defer cancel()
	var choices []discord.AutocompleteChoice
	panicked := safego.Call(
		safego.WithLogger(ctx, r.log, slog.String("command", key)),
		safego.ComponentPresence,
		func() {
			choices, err = cmd.Autocomplete(ctx, ac)
		},
	)
	if panicked {
		return empty
	}
	if err != nil {
		r.log.Error("presence: autocomplete handler failed", "command", key, "err", err)
		return empty
	}
	if choices == nil {
		return empty
	}
	return choices
}

func (r *Registry) lookup(key string) (Command, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	c, ok := r.cmds[key]
	return c, ok
}

// dispatchKey is the map key for an inbound interaction: the flat command name,
// or "<name> <sub>" for a grouped subcommand — matching Command.Path.
func dispatchKey(name string, sub *string) string {
	if sub != nil {
		return name + " " + *sub
	}
	return name
}

// gateMessage maps a Gate denial to its distinct ephemeral text.
func gateMessage(err error) string {
	switch {
	case errors.Is(err, ErrNotOperator):
		return "You're not authorized to use this command."
	case errors.Is(err, ErrWrongGuild):
		return "This command isn't available here."
	default:
		return "You can't use this command."
	}
}

// Interaction is the handler's view of one slash-command interaction: its option
// values, the invoker's identity, and the reply methods. The response path is
// injectable (responder) so the Registry dispatches in unit tests without a live
// Discord connection.
type Interaction struct {
	guildID string
	userID  string
	// voiceChannelID is the Discord voice channel the invoking user is currently
	// connected to in guildID (from the standing client's VoiceStateCache), or ""
	// when the user is not in voice or no cache is attached.
	voiceChannelID string
	// tenantID is the Guild's resolved owning Tenant, set by dispatch after the
	// Gate authorizes the interaction (#490). uuid.Nil outside dispatch (tests that
	// invoke a handler directly set it explicitly).
	tenantID uuid.UUID
	opts     optionSource
	resp     responder
	// deferred is set once Defer succeeds: after it, Reply/ReplyEphemeral route
	// through the post-Defer path, because the interaction is already acknowledged
	// and a fresh CreateMessage would be a Discord 40060 ("already acknowledged").
	deferred bool
	// originalConsumed is set once the deferred "thinking…" placeholder has been
	// resolved by the first post-Defer reply. It drives the registry-wide routing rule
	// (#335): the FIRST post-Defer reply edits the placeholder, every later one is a
	// fresh Followup.
	originalConsumed bool
	// onDefer is installed by dispatch to stop the first-response watchdog when
	// the handler Defers; nil when the Interaction is invoked outside dispatch.
	onDefer func()
	// log is the Registry's logger, set by dispatch; nil outside dispatch
	// (handler tests), where logger() discards.
	log *slog.Logger
}

// logger is the logger a handler reports unexpected failures on.
func (ic *Interaction) logger() *slog.Logger {
	if ic.log == nil {
		return slog.New(slog.DiscardHandler)
	}
	return ic.log
}

// GuildID is the Guild the interaction happened in, or "" for a DM.
func (ic *Interaction) GuildID() string { return ic.guildID }

// TenantID is the Guild's resolved owning Tenant (#490), set by dispatch before
// the handler runs. Handlers thread it into the tenant-scoped storage reads so a
// command only ever touches its own Tenant's data.
func (ic *Interaction) TenantID() uuid.UUID { return ic.tenantID }

// UserID is the invoking Discord User's snowflake.
func (ic *Interaction) UserID() string { return ic.userID }

// VoiceChannelID is the Discord voice channel the invoking user is currently
// connected to in the interaction's Guild, or "" when not in voice.
func (ic *Interaction) VoiceChannelID() string { return ic.voiceChannelID }

// String reads a string option by name; ok is false when it was not supplied.
func (ic *Interaction) String(name string) (string, bool) {
	if ic.opts == nil {
		return "", false
	}
	return ic.opts.OptString(name)
}

// Int reads an integer option by name; ok is false when it was not supplied.
func (ic *Interaction) Int(name string) (int64, bool) {
	if ic.opts == nil {
		return 0, false
	}
	v, ok := ic.opts.OptInt(name)
	return int64(v), ok
}

// Bool reads a boolean option by name; ok is false when it was not supplied.
func (ic *Interaction) Bool(name string) (bool, bool) {
	if ic.opts == nil {
		return false, false
	}
	return ic.opts.OptBool(name)
}

// Channel reads a resolved channel option by name; ok is false when it was not
// supplied.
func (ic *Interaction) Channel(name string) (discord.ResolvedChannel, bool) {
	if ic.opts == nil {
		return discord.ResolvedChannel{}, false
	}
	return ic.opts.OptChannel(name)
}

// Reply answers the interaction with a public in-channel message (a Followup
// once the interaction has been Deferred).
func (ic *Interaction) Reply(content string) error { return ic.reply(content, false) }

// ReplyEphemeral answers with a message only the invoker sees (a Followup once
// Deferred).
func (ic *Interaction) ReplyEphemeral(content string) error { return ic.reply(content, true) }

// reply routes a message to the correct Discord response call: a fresh
// CreateMessage before a Defer, the post-Defer path after (a post-ACK CreateMessage
// is a 40060). This makes both a handler's domain-error reply and the Registry's
// generic-error reply reach the user after a Defer.
func (ic *Interaction) reply(content string, ephemeral bool) error {
	if ic.deferred {
		return ic.sendPostDefer(content, ephemeral)
	}
	return ic.resp.reply(content, ephemeral)
}

// sendPostDefer is the registry-wide post-Defer routing rule (#335). Discord
// DEPRECATED the shim where the first CreateFollowupMessage after a deferred
// response implicitly edited the "thinking…" placeholder; a followup now always
// creates a fresh message, leaving the placeholder dangling. So the FIRST post-Defer
// reply resolves the placeholder via EditOriginal (its visibility fixed to the
// Defer's), and every later one is a real Followup honoring its own flag. Owned here
// at the Interaction level so every command — not just recap's public path — routes
// identically.
func (ic *Interaction) sendPostDefer(content string, ephemeral bool) error {
	if !ic.originalConsumed {
		// Mark consumed only AFTER the edit succeeds: if Discord 5xxs the edit the
		// placeholder is still unresolved, so the retry (the dispatch generic-error
		// ReplyEphemeral) must edit again — not route to a followup that would leave the
		// "thinking…" placeholder dangling forever.
		if err := ic.resp.editOriginal(content); err != nil {
			return err
		}
		ic.originalConsumed = true
		return nil
	}
	return ic.resp.followup(content, ephemeral)
}

// Defer acknowledges the interaction with a "thinking…" placeholder, buying a
// slow handler time past the 3s deadline; it later sends the real reply with
// Followup (or Reply, which routes to Followup once deferred). Defer also stops
// the dispatch first-response watchdog so the handler's own work is not killed.
//
// The watchdog is stopped BEFORE the Defer goes out: the gate may have used
// most of the shared first-response budget, and a watchdog firing while
// Discord is accepting the Defer would leave the handler holding a dead ctx
// for work Discord now expects it to finish.
func (ic *Interaction) Defer(ephemeral bool) error {
	if ic.onDefer != nil {
		ic.onDefer()
	}
	if err := ic.resp.deferResponse(ephemeral); err != nil {
		return err
	}
	ic.deferred = true
	return nil
}

// Followup sends a message after a Defer. It obeys the registry-wide post-Defer rule
// (#335): the FIRST post-Defer message resolves the deferred placeholder via
// EditOriginal (its visibility fixed to the Defer's), and later ones create fresh
// messages honoring their own flag. So a handler no longer has to EditOriginal by
// hand before a public Followup — it just replies, and the first reply is the
// placeholder edit. Called before a Defer it falls back to a plain followup.
func (ic *Interaction) Followup(content string, ephemeral bool) error {
	if ic.deferred {
		return ic.sendPostDefer(content, ephemeral)
	}
	return ic.resp.followup(content, ephemeral)
}

// Autocomplete is the handler's view of one autocomplete interaction.
type Autocomplete struct {
	guildID  string
	userID   string
	tenantID uuid.UUID
	data     discord.AutocompleteInteractionData
}

// TenantID is the Guild's resolved owning Tenant (#490), set by the autocomplete
// dispatch so choices are tenant-scoped (leak-free).
func (ac *Autocomplete) TenantID() uuid.UUID { return ac.tenantID }

// Focused is the option the user is currently typing (its name and partial
// value). The value is decoded defensively: disgo's own accessor panics on a
// non-string or absent value, but an autocomplete can fire before any character
// is typed, so this returns "" rather than crash the gateway goroutine.
func (ac *Autocomplete) Focused() (name, value string) {
	f := ac.data.Focused()
	if len(f.Value) == 0 {
		return f.Name, ""
	}
	var s string
	if err := json.Unmarshal(f.Value, &s); err == nil {
		return f.Name, s
	}
	return f.Name, strings.TrimSpace(string(f.Value))
}

// Option reads a SIBLING option's current value while another one is focused —
// what a dependent autocomplete needs (/where's pin list depends on the map the
// GM has already picked). Decoded defensively for the same reason Focused is:
// half-typed input reaches here, and a panic in an autocomplete kills the
// gateway goroutine.
func (ac *Autocomplete) Option(name string) string {
	opt, ok := ac.data.Option(name)
	if !ok || len(opt.Value) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(opt.Value, &s); err == nil {
		return s
	}
	return strings.TrimSpace(string(opt.Value))
}

// UserID is the invoking Discord User's snowflake.
func (ac *Autocomplete) UserID() string { return ac.userID }

// GuildID is the Guild the interaction happened in, or "" for a DM.
func (ac *Autocomplete) GuildID() string { return ac.guildID }

// optionSource is the option-reading surface an Interaction needs;
// discord.SlashCommandInteractionData satisfies it in production, a fake map in
// tests.
type optionSource interface {
	OptString(name string) (string, bool)
	OptInt(name string) (int, bool)
	OptBool(name string) (bool, bool)
	OptChannel(name string) (discord.ResolvedChannel, bool)
}

// responder is the injectable interaction-response sink: production wraps the
// disgo event, tests record the calls.
type responder interface {
	reply(content string, ephemeral bool) error
	deferResponse(ephemeral bool) error
	followup(content string, ephemeral bool) error
	editOriginal(content string) error
}

// autocompleteResponder is the injectable autocomplete-result sink: production wraps
// the disgo event, tests record whether a result was sent (so the non-owner DROP is
// verifiable — no result at all, #492).
type autocompleteResponder interface {
	result(choices []discord.AutocompleteChoice) error
}

// eventAutocompleteResponder is the production autocomplete responder over a live
// autocomplete event.
type eventAutocompleteResponder struct {
	event *events.AutocompleteInteractionCreate
}

func (r eventAutocompleteResponder) result(choices []discord.AutocompleteChoice) error {
	return r.event.AutocompleteResult(choices)
}

// eventResponder is the production responder over a live slash-command event.
type eventResponder struct {
	event *events.ApplicationCommandInteractionCreate
}

func (r *eventResponder) reply(content string, ephemeral bool) error {
	return r.event.CreateMessage(ephemeralMessage(content, ephemeral))
}

func (r *eventResponder) deferResponse(ephemeral bool) error {
	return r.event.DeferCreateMessage(ephemeral)
}

func (r *eventResponder) followup(content string, ephemeral bool) error {
	_, err := r.event.Client().Rest.CreateFollowupMessage(
		r.event.ApplicationID(), r.event.Token(), ephemeralMessage(content, ephemeral))
	return err
}

// editOriginal edits the original interaction response — the deferred placeholder —
// in place (Discord's Edit Original Interaction Response). It carries no ephemeral
// flag: the original's visibility (set at Defer time) is preserved regardless.
func (r *eventResponder) editOriginal(content string) error {
	_, err := r.event.Client().Rest.UpdateInteractionResponse(
		r.event.ApplicationID(), r.event.Token(), placeholderEdit(content))
	return err
}

// placeholderEdit builds the edit that resolves a deferred placeholder, with
// mentions suppressed like every other reply (see ephemeralMessage).
func placeholderEdit(content string) discord.MessageUpdate {
	return discord.MessageUpdate{Content: &content, AllowedMentions: wirenpc.NoMentions()}
}

// ephemeralMessage builds a MessageCreate, flagged ephemeral when requested.
// Every reply suppresses mentions (S8): replies quote transcript lines, LLM
// recaps and NPC names, and a public one must never ping the server.
func ephemeralMessage(content string, ephemeral bool) discord.MessageCreate {
	mc := discord.MessageCreate{Content: content, AllowedMentions: wirenpc.NoMentions()}
	if ephemeral {
		mc.Flags = mc.Flags.Add(discord.MessageFlagEphemeral)
	}
	return mc
}

// earlier returns the earlier of two instants.
func earlier(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

// snowflakePtrString renders an optional Guild snowflake as a string, "" for a
// nil (DM) pointer.
func snowflakePtrString(id *snowflake.ID) string {
	if id == nil {
		return ""
	}
	return id.String()
}

// invokerVoiceChannel looks up the invoking user's current voice channel in the
// interaction's Guild from the standing client's VoiceStateCache. Returns ""
// when the user is not in a voice channel, the interaction is a DM, or no
// client/cache is attached (unit tests with synthetic events).
func invokerVoiceChannel(e *events.ApplicationCommandInteractionCreate) string {
	if e == nil || e.GenericEvent == nil || e.GuildID() == nil {
		return ""
	}
	client := e.Client()
	if client == nil || client.Caches == nil {
		return ""
	}
	vs, ok := client.Caches.VoiceState(*e.GuildID(), e.User().ID)
	if !ok || vs.ChannelID == nil {
		return ""
	}
	return vs.ChannelID.String()
}

// compile-time proof the production responder satisfies the seam.
var _ responder = (*eventResponder)(nil)

// compile-time proof disgo's slash data satisfies the option seam.
var _ optionSource = discord.SlashCommandInteractionData{}
