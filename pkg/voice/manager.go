package voice

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/voice"
	"github.com/disgoorg/snowflake/v2"
)

// Manager owns one disgo [bot.Client] and a [Session] per Guild. Construct it
// with [NewManager]; it is safe for concurrent use across many Guilds.
type Manager struct {
	vm     voiceManager
	logger *slog.Logger

	defaults sessionConfig

	mu       sync.Mutex
	sessions map[snowflake.ID]*Session
	// opening holds one mutex per guild, serializing concurrent Opens for the
	// SAME guild end-to-end (close-stale → CreateConn → newSession → store).
	// Without it two racing Opens both pass the existing-session check, both
	// CreateConn for the guild, and the loser's Session is overwritten in the
	// map without ever being Closed — leaking its Inbound consumer forever.
	// Opens for different guilds stay concurrent. Entries are tiny and guilds
	// are few, so the map is never pruned.
	opening map[snowflake.ID]*sync.Mutex
}

// ManagerOption configures a [Manager] in [NewManager].
type ManagerOption func(*managerConfig)

type managerConfig struct {
	logger   *slog.Logger
	dave     bool
	defaults sessionConfig
}

// sessionConfig is the per-Session settings every [Manager.Open] applies,
// taken from the Manager's options.
type sessionConfig struct {
	logger        *slog.Logger
	metrics       MetricsRecorder
	selfMute      bool
	selfDeaf      bool
	inboundBuffer int
}

const defaultInboundBuffer = 64

// WithLogger sets the logger for the Manager and as the default for Sessions.
func WithLogger(logger *slog.Logger) ManagerOption {
	return func(c *managerConfig) {
		if logger != nil {
			c.logger = logger
			c.defaults.logger = logger
		}
	}
}

// WithDave declares whether this Manager expects DAVE/MLS end-to-end voice
// encryption (default true). It is an intent gate, not the wiring: the DAVE
// session-create func is installed at client construction via [DaveOption]
// (disgo builds the voice manager before [NewManager] runs). When DAVE is
// expected but this build cannot provide it (see [DaveAvailable]), NewManager
// logs a warning so a misconfigured production Voice Instance is visible rather
// than silently unencrypted. Pass WithDave(false) for local tooling that
// intentionally runs without encryption.
func WithDave(enabled bool) ManagerOption {
	return func(c *managerConfig) { c.dave = enabled }
}

// WithMetrics sets the default [MetricsRecorder] for Sessions.
func WithMetrics(m MetricsRecorder) ManagerOption {
	return func(c *managerConfig) {
		if m != nil {
			c.defaults.metrics = m
		}
	}
}

// WithSelfDeaf sets whether Sessions join self-deafened by default.
func WithSelfDeaf(deaf bool) ManagerOption {
	return func(c *managerConfig) { c.defaults.selfDeaf = deaf }
}

// WithSelfMute sets whether Sessions join self-muted by default.
func WithSelfMute(mute bool) ManagerOption {
	return func(c *managerConfig) { c.defaults.selfMute = mute }
}

// WithInboundBuffer sets the default inbound [Frame] buffer size. Values <= 0
// fall back to the default of 64.
func WithInboundBuffer(n int) ManagerOption {
	return func(c *managerConfig) {
		if n > 0 {
			c.defaults.inboundBuffer = n
		}
	}
}

// NewManager creates a Manager over client's voice manager. DAVE is wired by the
// caller at client construction (see [DaveOption]); NewManager only borrows the
// already-built voice manager. Voice-manager operations serialize against
// [CloseClient] via client's per-client guard (#799).
func NewManager(client *bot.Client, opts ...ManagerOption) *Manager {
	return newManager(disgoVoiceManager{
		m:  client.VoiceManager,
		mu: clientLock(client),
	}, opts...)
}

// newManager is the internal constructor over the voiceManager seam, so tests
// supply a fake without a live client.
func newManager(vm voiceManager, opts ...ManagerOption) *Manager {
	cfg := managerConfig{
		logger: discardLogger(),
		dave:   true, // ADR-0006: DAVE is the production default
		defaults: sessionConfig{
			logger:        discardLogger(),
			metrics:       DiscardMetrics{},
			inboundBuffer: defaultInboundBuffer,
		},
	}
	for _, opt := range opts {
		opt(&cfg)
	}
	if cfg.dave && !DaveAvailable() {
		// The caller expects encryption but this build has no DAVE stack; surface
		// it loudly rather than connect silently unencrypted (close code 4017).
		cfg.logger.Warn("voice: DAVE expected but unavailable in this build; build with -tags dave for production")
	}
	return &Manager{
		vm:       vm,
		logger:   cfg.logger,
		defaults: cfg.defaults,
		sessions: make(map[snowflake.ID]*Session),
		opening:  make(map[snowflake.ID]*sync.Mutex),
	}
}

// guildMu returns the per-guild mutex serializing [Manager.Open] for one guild.
func (m *Manager) guildMu(guild snowflake.ID) *sync.Mutex {
	m.mu.Lock()
	defer m.mu.Unlock()
	mu, ok := m.opening[guild]
	if !ok {
		mu = &sync.Mutex{}
		m.opening[guild] = mu
	}
	return mu
}

// Open joins guild's voice channel and returns its Session. If a Session for
// guild already exists it is closed and replaced — one Session per Guild. Open
// blocks until the connection is ready or ctx is cancelled.
func (m *Manager) Open(ctx context.Context, guild, channel snowflake.ID) (*Session, error) {
	// Serialize the whole open sequence per guild (see Manager.opening). m.mu
	// itself must not be held across Close/CreateConn/newSession — Close blocks
	// on a playback Stop, and newSession blocks on the voice gateway.
	gmu := m.guildMu(guild)
	gmu.Lock()
	defer gmu.Unlock()

	m.mu.Lock()
	existing, replace := m.sessions[guild]
	if replace {
		// Drop the stale Session before opening a fresh connection so we never
		// hold two for one Guild.
		delete(m.sessions, guild)
	}
	m.mu.Unlock()
	if replace {
		_ = existing.Close()
		// Release disgo's conn for the displaced session (mirrors Manager.Close)
		// so CreateConn below hands back a fresh one, not the closed husk.
		m.vm.RemoveConn(guild)
	}

	conn := m.vm.CreateConn(guild)
	sess, err := newSession(ctx, guild, channel, conn, m.defaults)
	if err != nil {
		// Open may already have sent the voice-state JOIN (and opened the voice
		// gateway/UDP) before it failed or the ctx fired: Close sends the LEAVE
		// and tears those down, RemoveConn alone only forgot the handle and left
		// a ghost Bot presence in the channel plus the leaked goroutines. Bounded
		// and detached from the possibly-cancelled caller ctx so the leave goes
		// out; RemoveConn stays for the mock seam (idempotent with disgo's own).
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		conn.Close(cctx)
		cancel()
		m.vm.RemoveConn(guild)
		return nil, err
	}

	m.mu.Lock()
	m.sessions[guild] = sess
	m.mu.Unlock()
	return sess, nil
}

// Close closes every open Session and forgets them. It is safe to call once at
// shutdown; the Manager should not be reused afterwards.
func (m *Manager) Close() error {
	m.mu.Lock()
	sessions := m.sessions
	m.sessions = make(map[snowflake.ID]*Session)
	m.mu.Unlock()

	for guild, sess := range sessions {
		_ = sess.Close()
		m.vm.RemoveConn(guild)
	}
	return nil
}

// disgoVoiceManager adapts disgo's voice.Manager to the voiceManager seam,
// serializing CreateConn, RemoveConn, and returned conn.Close calls against
// [CloseClient] via the client's per-client mutex (#799).
type disgoVoiceManager struct {
	m  voice.Manager
	mu *sync.Mutex
}

func (d disgoVoiceManager) CreateConn(guild snowflake.ID) voiceConn {
	d.mu.Lock()
	conn := d.m.CreateConn(guild)
	d.mu.Unlock()
	if conn == nil {
		return nil
	}
	return &lockedVoiceConn{Conn: conn, mu: d.mu}
}

func (d disgoVoiceManager) RemoveConn(guild snowflake.ID) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.m.RemoveConn(guild)
}

// lockedVoiceConn wraps disgo's voice.Conn so Close holds the per-client mutex
// across conn.Close (which invokes removeConnFunc -> VoiceManager.RemoveConn,
// mutating the same map disgo's VoiceManager.Close iterates without connsMu,
// #799). Embedding voice.Conn preserves UDP()/Gateway() for [Session.MediaLiveness].
type lockedVoiceConn struct {
	voice.Conn
	mu *sync.Mutex
}

func (c *lockedVoiceConn) Close(ctx context.Context) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.Conn.Close(ctx)
}

// serverDeaf forwards the server-deafened flag exposed by guardedConn through
// the lockedVoiceConn wrapper so [Session.MediaLiveness] can observe it (#688).
func (c *lockedVoiceConn) serverDeaf() bool {
	if sd, ok := c.Conn.(interface{ serverDeaf() bool }); ok {
		return sd.serverDeaf()
	}
	return false
}

// Compile-time guards that disgo's voice.Conn and lockedVoiceConn satisfy our
// voiceConn subset; if disgo's method signatures drift this fails to build, not
// at runtime.
var (
	_ voiceConn = (voice.Conn)(nil)
	_ voiceConn = (*lockedVoiceConn)(nil)
)
