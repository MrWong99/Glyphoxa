package browsercall_test

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"go.uber.org/goleak"

	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/browsercall"
	"github.com/MrWong99/Glyphoxa/internal/planchat"
	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/spend"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/storage/crypto"
	"github.com/MrWong99/Glyphoxa/pkg/voice/audio"
	"github.com/MrWong99/Glyphoxa/pkg/voice/speech"
	"github.com/MrWong99/Glyphoxa/pkg/voice/stt"
	"github.com/MrWong99/Glyphoxa/pkg/voice/tts"
	"github.com/MrWong99/Glyphoxa/pkg/voice/vad"
)

type fakeStore struct {
	mu           sync.Mutex
	tenants      map[uuid.UUID]uuid.UUID // userID -> ownTenantID
	campaigns    map[uuid.UUID]storage.Campaign
	threads      map[uuid.UUID]storage.PlanningThread
	guests       map[uuid.UUID]storage.CampaignGuest // userID -> guest
	butlers      map[uuid.UUID]storage.Agent
	agents       map[uuid.UUID][]storage.Agent
	characters   map[uuid.UUID][]storage.Character
	nodes        map[uuid.UUID][]storage.KGNode
	scenes       map[uuid.UUID][]storage.Scene
	maps         map[uuid.UUID][]storage.CampaignMap
	configs      map[storage.Component]storage.ProviderConfig
	spendCaps    storage.SpendCaps
	usageRows    []storage.UsageRow
	addUsageCall int
}

func (f *fakeStore) TenantForUser(_ context.Context, userID uuid.UUID) (uuid.UUID, error) {
	if tid, ok := f.tenants[userID]; ok {
		return tid, nil
	}
	return uuid.Nil, storage.ErrNotFound
}

func (f *fakeStore) GetCampaignInTenant(_ context.Context, tenantID, id uuid.UUID) (storage.Campaign, error) {
	c, ok := f.campaigns[id]
	if !ok || c.TenantID != tenantID {
		return storage.Campaign{}, storage.ErrNotFound
	}
	return c, nil
}

func (f *fakeStore) GetPlanningThread(_ context.Context, campaignID, threadID uuid.UUID) (storage.PlanningThread, error) {
	th, ok := f.threads[threadID]
	if !ok || th.CampaignID != campaignID {
		return storage.PlanningThread{}, storage.ErrNotFound
	}
	return th, nil
}

func (f *fakeStore) GetCampaignGuest(_ context.Context, campaignID, userID uuid.UUID) (storage.CampaignGuest, error) {
	g, ok := f.guests[userID]
	if !ok || g.CampaignID != campaignID {
		return storage.CampaignGuest{}, storage.ErrNotFound
	}
	return g, nil
}

func (f *fakeStore) GetButler(_ context.Context, campaignID uuid.UUID) (storage.Agent, error) {
	if b, ok := f.butlers[campaignID]; ok {
		return b, nil
	}
	return storage.Agent{}, storage.ErrNotFound
}

func (f *fakeStore) ListAgents(_ context.Context, campaignID uuid.UUID) ([]storage.Agent, error) {
	return append([]storage.Agent(nil), f.agents[campaignID]...), nil
}

func (f *fakeStore) ListCharacters(_ context.Context, campaignID uuid.UUID) ([]storage.Character, error) {
	return append([]storage.Character(nil), f.characters[campaignID]...), nil
}

func (f *fakeStore) ListNodes(_ context.Context, campaignID uuid.UUID) ([]storage.KGNode, error) {
	return append([]storage.KGNode(nil), f.nodes[campaignID]...), nil
}

func (f *fakeStore) ListScenes(_ context.Context, campaignID uuid.UUID) ([]storage.Scene, error) {
	return append([]storage.Scene(nil), f.scenes[campaignID]...), nil
}

func (f *fakeStore) ListMaps(_ context.Context, campaignID uuid.UUID) ([]storage.CampaignMap, error) {
	return append([]storage.CampaignMap(nil), f.maps[campaignID]...), nil
}

func (f *fakeStore) GetProviderConfigByComponent(_ context.Context, _ uuid.UUID, component storage.Component) (storage.ProviderConfig, error) {
	if cfg, ok := f.configs[component]; ok {
		return cfg, nil
	}
	return storage.ProviderConfig{}, storage.ErrNotFound
}

func (f *fakeStore) GetTenantSpendCaps(_ context.Context, _ uuid.UUID) (storage.SpendCaps, error) {
	return f.spendCaps, nil
}

func (f *fakeStore) AddUsage(_ context.Context, rows []storage.UsageRow) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.addUsageCall++
	f.usageRows = append(f.usageRows, rows...)
	return nil
}

func (f *fakeStore) usageSnapshot() []storage.UsageRow {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]storage.UsageRow(nil), f.usageRows...)
}

type fakePresence struct {
	voiceSession bool
	discordCall  bool
}

func (p *fakePresence) ActiveVoiceSession(context.Context, uuid.UUID) (bool, error) {
	return p.voiceSession, nil
}

func (p *fakePresence) ActiveDiscordPlanningCall(context.Context, uuid.UUID) (bool, error) {
	return p.discordCall, nil
}

type fakeAllowance struct {
	state spend.AllowanceState
}

func (a fakeAllowance) AllowanceState(context.Context, uuid.UUID) (spend.AllowanceState, error) {
	return a.state, nil
}

// scriptedVAD detects voiced audio whenever the first sample of a frame is
// non-zero (amplitude >= 1000), emitting VADSpeechStart / Continue /
// VoicingStopped / SpeechEnd deterministically without depending on speech
// acoustics.
type scriptedVAD struct{}

func (scriptedVAD) NewSession(vad.Config) (vad.SessionHandle, error) {
	return &scriptedVADSession{}, nil
}

type scriptedVADSession struct {
	speaking     bool
	voicing      bool
	silenceCount int
}

func (s *scriptedVADSession) ProcessFrame(frame audio.Frame) (vad.VADEvent, error) {
	voiced := false
	for _, sample := range frame.Samples() {
		if sample >= 1000 || sample <= -1000 {
			voiced = true
			break
		}
	}
	if voiced {
		s.silenceCount = 0
		if !s.speaking {
			s.speaking = true
			s.voicing = true
			return vad.VADEvent{Type: vad.VADSpeechStart, Probability: 0.95}, nil
		}
		if !s.voicing {
			s.voicing = true
			return vad.VADEvent{Type: vad.VADVoicingResumed, Probability: 0.95}, nil
		}
		return vad.VADEvent{Type: vad.VADSpeechContinue, Probability: 0.95}, nil
	}
	if s.speaking {
		s.silenceCount++
		if s.voicing {
			s.voicing = false
			return vad.VADEvent{Type: vad.VADVoicingStopped, Probability: 0.05}, nil
		}
		if s.silenceCount >= 3 {
			s.speaking = false
			s.silenceCount = 0
			return vad.VADEvent{Type: vad.VADSpeechEnd, Probability: 0.05}, nil
		}
		return vad.VADEvent{Type: vad.VADSpeechContinue, Probability: 0.05}, nil
	}
	return vad.VADEvent{Type: vad.VADSilence, Probability: 0.01}, nil
}

func (s *scriptedVADSession) Reset() {
	s.speaking = false
	s.voicing = false
	s.silenceCount = 0
}

func (s *scriptedVADSession) Close() error { return nil }

type fakeSTT struct {
	mu      sync.Mutex
	lastCfg speech.STTConfig
	text    string
	calls   int
}

func (f *fakeSTT) Transcribe(_ context.Context, _ []audio.Frame) (stt.Transcript, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return stt.Transcript{Text: f.text}, nil
}

type fakeTTS struct {
	mu          sync.Mutex
	sentences   []string
	chunkDelay  time.Duration
	chunkCount  int
	chunkBytes  int
	sampleRate  int
	onFirstSent func()
}

func (f *fakeTTS) Synthesize(ctx context.Context, req tts.SynthesizeRequest) (<-chan tts.AudioChunk, error) {
	f.mu.Lock()
	f.sentences = append(f.sentences, req.Sentence)
	delay := f.chunkDelay
	count := f.chunkCount
	if count <= 0 {
		count = 2
	}
	size := f.chunkBytes
	if size <= 0 {
		size = 480
	}
	rate := f.sampleRate
	if rate <= 0 {
		rate = 24000
	}
	onFirst := f.onFirstSent
	f.mu.Unlock()

	ch := make(chan tts.AudioChunk, count)
	go func() {
		defer close(ch)
		for i := range count {
			if delay > 0 {
				select {
				case <-ctx.Done():
					return
				case <-time.After(delay):
				}
			}
			if ctx.Err() != nil {
				return
			}
			pcm := make([]byte, size)
			binary.LittleEndian.PutUint16(pcm[0:2], uint16(i+1))
			ch <- tts.AudioChunk{PCM: pcm, SampleRate: rate, Channels: 1}
			if i == 0 && onFirst != nil {
				onFirst()
			}
		}
	}()
	return ch, nil
}

func (f *fakeTTS) AudioMarkupPrompt(tts.Voice) string { return "" }

type fakeExchanger struct {
	mu         sync.Mutex
	butlerName string
	replyParts []string
	exchanges  []string
	replyDelay time.Duration
}

func (e *fakeExchanger) VoiceGreetingFacts(context.Context, uuid.UUID, storage.Campaign) (planchat.GreetingFacts, error) {
	return planchat.GreetingFacts{
		ButlerName: e.butlerName,
		Tools:      []string{"recap", "prepare_scene"},
	}, nil
}

func (e *fakeExchanger) VoiceExchange(ctx context.Context, _ uuid.UUID, _ storage.Campaign, _ uuid.UUID, text string, ev planchat.Events, _ planchat.VoiceOptions) (planchat.Result, error) {
	e.mu.Lock()
	e.exchanges = append(e.exchanges, text)
	parts := append([]string(nil), e.replyParts...)
	delay := e.replyDelay
	e.mu.Unlock()

	var full strings.Builder
	for _, p := range parts {
		if delay > 0 {
			select {
			case <-ctx.Done():
				return planchat.Result{}, ctx.Err()
			case <-time.After(delay):
			}
		}
		if err := ev.Text(p); err != nil {
			return planchat.Result{}, err
		}
		full.WriteString(p)
	}
	return planchat.Result{
		AssistantMessage: storage.PlanningMessage{Content: full.String()},
	}, nil
}

type testRig struct {
	tenantID uuid.UUID
	userID   uuid.UUID
	campID   uuid.UUID
	threadID uuid.UUID
	store    *fakeStore
	presence *fakePresence
	stt      *fakeSTT
	tts      *fakeTTS
	exch     *fakeExchanger
	hub      *browsercall.Hub
	server   *httptest.Server
	ctxWrap  func(http.Handler) http.Handler
}

func newTestRig(t *testing.T, opts ...func(*browsercall.Config, *fakeStore)) *testRig {
	t.Helper()
	cipher, err := crypto.New(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	tenantID := uuid.New()
	userID := uuid.New()
	campID := uuid.New()
	threadID := uuid.New()
	butlerVoice, _ := json.Marshal(tts.Voice{ProviderID: "elevenlabs", VoiceID: "butler-v1"})
	sttEnc, _ := cipher.Seal([]byte("stt-key"))
	ttsEnc, _ := cipher.Seal([]byte("tts-key"))

	st := &fakeStore{
		tenants: map[uuid.UUID]uuid.UUID{userID: tenantID},
		campaigns: map[uuid.UUID]storage.Campaign{
			campID: {ID: campID, TenantID: tenantID, Name: "Testibus", Language: "en-US"},
		},
		threads: map[uuid.UUID]storage.PlanningThread{
			threadID: {ID: threadID, CampaignID: campID, Title: "Session 5 Prep"},
		},
		guests: map[uuid.UUID]storage.CampaignGuest{},
		butlers: map[uuid.UUID]storage.Agent{
			campID: {ID: uuid.New(), CampaignID: campID, Name: "Glyphoxa", Role: storage.AgentRoleButler, Voice: butlerVoice},
		},
		agents: map[uuid.UUID][]storage.Agent{
			campID: {
				{ID: uuid.New(), CampaignID: campID, Name: "Glyphoxa", Role: storage.AgentRoleButler},
				{ID: uuid.New(), CampaignID: campID, Name: "Flo", Role: storage.AgentRoleCharacter},
			},
		},
		scenes: map[uuid.UUID][]storage.Scene{
			campID: {{ID: uuid.New(), CampaignID: campID, Name: "Taverne"}},
		},
		maps: map[uuid.UUID][]storage.CampaignMap{
			campID: {{ID: uuid.New(), CampaignID: campID, Name: "Schmiede"}},
		},
		configs: map[storage.Component]storage.ProviderConfig{
			storage.ComponentSTT: {Component: storage.ComponentSTT, Provider: "elevenlabs", CredentialsLast4: "1234", CredentialsCiphertext: sttEnc},
			storage.ComponentTTS: {Component: storage.ComponentTTS, Provider: "elevenlabs", CredentialsLast4: "5678", CredentialsCiphertext: ttsEnc},
		},
	}
	pres := &fakePresence{}
	fstt := &fakeSTT{text: "Prepare a scene in the Taverne."}
	ftts := &fakeTTS{chunkCount: 2, chunkBytes: 480, sampleRate: 24000}
	exch := &fakeExchanger{
		butlerName: "Glyphoxa",
		replyParts: []string{"Certainly, ", "let us prepare the **Taverne** scene! ", "Who should greet the party?"},
	}

	reg := speech.NewRegistry()
	reg.RegisterSTT("elevenlabs", func(cfg speech.STTConfig) (stt.Recognizer, error) {
		fstt.mu.Lock()
		fstt.lastCfg = cfg
		fstt.mu.Unlock()
		return fstt, nil
	})
	reg.RegisterTTS("elevenlabs", func(speech.TTSConfig) (tts.Synthesizer, error) {
		return ftts, nil
	})

	cfg := browsercall.Config{
		Store:                st,
		Cipher:               cipher,
		Engine:               exch,
		Speech:               reg,
		VAD:                  scriptedVAD{},
		Presence:             pres,
		BargeInConfirmWindow: 100 * time.Millisecond,
		IdleTimeout:          30 * time.Second,
		KeepaliveInterval:    5 * time.Second,
		PongWait:             15 * time.Second,
		UsageFlushInterval:   10 * time.Second,
	}
	for _, opt := range opts {
		opt(&cfg, st)
	}
	hub := browsercall.NewHub(cfg)

	rig := &testRig{
		tenantID: tenantID,
		userID:   userID,
		campID:   campID,
		threadID: threadID,
		store:    st,
		presence: pres,
		stt:      fstt,
		tts:      ftts,
		exch:     exch,
		hub:      hub,
	}
	rig.ctxWrap = func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := auth.WithUser(r.Context(), storage.User{ID: userID, DiscordUserID: "gm-1"})
			ctx = auth.WithTenant(ctx, tenantID)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
	mux := http.NewServeMux()
	mux.Handle("GET /api/v1/planning-calls/ws", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rig.ctxWrap(http.HandlerFunc(hub.ServeWS)).ServeHTTP(w, r)
	}))
	rig.server = httptest.NewServer(mux)
	t.Cleanup(func() {
		hub.Shutdown(context.Background())
		rig.server.Close()
	})
	return rig
}

func (r *testRig) wsURL(campID, threadID uuid.UUID) string {
	return "ws" + strings.TrimPrefix(r.server.URL, "http") +
		"/api/v1/planning-calls/ws?campaign=" + campID.String() + "&thread=" + threadID.String()
}

func (r *testRig) dial(t *testing.T) (*websocket.Conn, *http.Response, error) {
	t.Helper()
	hdr := http.Header{"Origin": []string{r.server.URL}}
	return websocket.DefaultDialer.Dial(r.wsURL(r.campID, r.threadID), hdr)
}

func makeFrameBytes(amplitude int16, frames int) []byte {
	out := make([]byte, frames*browsercall.InputFrameBytes)
	for i := 0; i < len(out); i += 2 {
		binary.LittleEndian.PutUint16(out[i:i+2], uint16(amplitude))
	}
	return out
}

type wsEvent struct {
	msgType int
	raw     []byte
	json    map[string]any
}

func readEvent(t *testing.T, conn *websocket.Conn, timeout time.Duration) wsEvent {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(timeout))
	mt, data, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("ReadMessage: %v", err)
	}
	ev := wsEvent{msgType: mt, raw: data}
	if mt == websocket.TextMessage {
		_ = json.Unmarshal(data, &ev.json)
	}
	return ev
}

func TestServeWS_AuthOriginAndPreUpgradeGuards(t *testing.T) {
	t.Run("rejects missing or foreign Origin before upgrade", func(t *testing.T) {
		rig := newTestRig(t)
		_, resp, err := websocket.DefaultDialer.Dial(rig.wsURL(rig.campID, rig.threadID), http.Header{})
		if err == nil || resp.StatusCode != http.StatusForbidden {
			t.Fatalf("missing origin = (%v, %v), want 403", err, resp)
		}
		_, resp, err = websocket.DefaultDialer.Dial(rig.wsURL(rig.campID, rig.threadID), http.Header{"Origin": []string{"https://evil.example"}})
		if err == nil || resp.StatusCode != http.StatusForbidden {
			t.Fatalf("foreign origin = (%v, %v), want 403", err, resp)
		}
	})

	t.Run("rejects unauthenticated request with 401", func(t *testing.T) {
		rig := newTestRig(t)
		rig.ctxWrap = func(next http.Handler) http.Handler { return next }
		_, resp, err := rig.dial(t)
		if err == nil || resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("unauthenticated = (%v, %v), want 401", err, resp)
		}
	})

	t.Run("rejects Campaign Guest with 403", func(t *testing.T) {
		rig := newTestRig(t)
		rig.ctxWrap = func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ctx := auth.WithUser(r.Context(), storage.User{ID: uuid.New()})
				ctx = auth.WithTenant(ctx, rig.tenantID)
				ctx = auth.WithGuest(ctx, auth.GuestScope{CampaignID: rig.campID, Rights: auth.NewRightSet(auth.RightPlanningUse)})
				next.ServeHTTP(w, r.WithContext(ctx))
			})
		}
		_, resp, err := rig.dial(t)
		if err == nil || resp.StatusCode != http.StatusForbidden {
			t.Fatalf("guest = (%v, %v), want 403", err, resp)
		}
	})

	t.Run("rejects non-operator user (e.g. foreign Platform Admin) with 403", func(t *testing.T) {
		rig := newTestRig(t)
		otherUser := uuid.New()
		rig.store.tenants[otherUser] = uuid.New() // owns a different Tenant
		rig.ctxWrap = func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ctx := auth.WithUser(r.Context(), storage.User{ID: otherUser})
				ctx = auth.WithTenant(ctx, rig.tenantID)
				next.ServeHTTP(w, r.WithContext(ctx))
			})
		}
		_, resp, err := rig.dial(t)
		if err == nil || resp.StatusCode != http.StatusForbidden {
			t.Fatalf("non-operator = (%v, %v), want 403", err, resp)
		}
	})

	t.Run("rejects foreign campaign or thread with 404 and guest-owned thread with 403", func(t *testing.T) {
		rig := newTestRig(t)
		hdr := http.Header{"Origin": []string{rig.server.URL}}
		_, resp, err := websocket.DefaultDialer.Dial(rig.wsURL(uuid.New(), rig.threadID), hdr)
		if err == nil || resp.StatusCode != http.StatusNotFound {
			t.Fatalf("foreign campaign = (%v, %v), want 404", err, resp)
		}
		_, resp, err = websocket.DefaultDialer.Dial(rig.wsURL(rig.campID, uuid.New()), hdr)
		if err == nil || resp.StatusCode != http.StatusNotFound {
			t.Fatalf("foreign thread = (%v, %v), want 404", err, resp)
		}

		guestUser := uuid.New()
		guestThread := uuid.New()
		rig.store.guests[guestUser] = storage.CampaignGuest{CampaignID: rig.campID, UserID: guestUser}
		rig.store.threads[guestThread] = storage.PlanningThread{
			ID:         guestThread,
			CampaignID: rig.campID,
			CreatedBy:  uuid.NullUUID{UUID: guestUser, Valid: true},
		}
		_, resp, err = websocket.DefaultDialer.Dial(rig.wsURL(rig.campID, guestThread), hdr)
		if err == nil || resp.StatusCode != http.StatusForbidden {
			t.Fatalf("guest thread = (%v, %v), want 403", err, resp)
		}
	})

	t.Run("enforces one-voice-presence with 409 Conflict across Discord Voice Session, Discord Planning Call, and concurrent Browser Call", func(t *testing.T) {
		rig := newTestRig(t)
		rig.presence.voiceSession = true
		_, resp, err := rig.dial(t)
		if err == nil || resp.StatusCode != http.StatusConflict {
			t.Fatalf("voice session conflict = (%v, %v), want 409", err, resp)
		}

		rig.presence.voiceSession = false
		rig.presence.discordCall = true
		_, resp, err = rig.dial(t)
		if err == nil || resp.StatusCode != http.StatusConflict {
			t.Fatalf("discord planning call conflict = (%v, %v), want 409", err, resp)
		}

		rig.presence.discordCall = false
		conn1, _, err := rig.dial(t)
		if err != nil {
			t.Fatalf("first browser call dial: %v", err)
		}
		defer conn1.Close()

		// Wait until ready so first call is committed.
		ev := readEvent(t, conn1, 3*time.Second)
		if ev.json["type"] != "ready" {
			t.Fatalf("first event = %v, want ready", ev.json)
		}

		// Second concurrent browser call for the same Tenant fails with 409.
		_, resp, err = rig.dial(t)
		if err == nil || resp.StatusCode != http.StatusConflict {
			t.Fatalf("second browser call = (%v, %v), want 409", err, resp)
		}

		// PlanningCallStatus reflects active browser call and Hub.Stop stops it.
		status, ok := rig.hub.PlanningCallStatus(rig.tenantID)
		if !ok || status.ChannelID != browsercall.BrowserChannelID || status.State != session.PlanningStateLive {
			t.Fatalf("PlanningCallStatus = (%+v, %v), want live browser call", status, ok)
		}
		ended, err := rig.hub.Stop(context.Background(), rig.tenantID)
		if err != nil || ended.State != session.PlanningStateEnded || ended.EndReason != session.PlanningEndStopped {
			t.Fatalf("Hub.Stop = (%+v, %v), want ended/stopped", ended, err)
		}
	})

	t.Run("rejects exhausted plan allowance before upgrade", func(t *testing.T) {
		capUSD := 1.0
		rig := newTestRig(t, func(cfg *browsercall.Config, _ *fakeStore) {
			cfg.Allowance = fakeAllowance{state: spend.AllowanceState{IncludedUSD: &capUSD, MonthUSD: 2.0}}
		})
		_, resp, err := rig.dial(t)
		if err == nil || resp.StatusCode != http.StatusPaymentRequired {
			t.Fatalf("exhausted allowance = (%v, %v), want 402", err, resp)
		}
	})
}

func verifyNoLeaks(t *testing.T) {
	t.Helper()
	ignore := goleak.IgnoreCurrent()
	t.Cleanup(func() {
		goleak.VerifyNone(t, ignore)
	})
}

func TestBrowserCall_FullDuplexPipelineGreetingUtteranceAndUsageFlush(t *testing.T) {
	verifyNoLeaks(t)

	rig := newTestRig(t)
	conn, _, err := rig.dial(t)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()

	// Drain until greeting finishes (ready -> state -> audio_start -> binary -> audio_end -> transcript -> idle).
	var (
		gotReady         bool
		gotGreetingAudio bool
		gotGreetingText  bool
	)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && (!gotReady || !gotGreetingAudio || !gotGreetingText) {
		ev := readEvent(t, conn, 3*time.Second)
		if ev.msgType == websocket.BinaryMessage {
			gotGreetingAudio = true
			continue
		}
		switch ev.json["type"] {
		case "ready":
			gotReady = true
			if ev.json["butler_name"] != "Glyphoxa" || ev.json["thread_id"] != rig.threadID.String() {
				t.Fatalf("unexpected ready payload: %v", ev.json)
			}
		case "transcript":
			if ev.json["role"] == "assistant" && strings.Contains(ev.json["text"].(string), "Glyphoxa") {
				gotGreetingText = true
			}
		}
	}
	if !gotReady || !gotGreetingAudio || !gotGreetingText {
		t.Fatalf("greeting incomplete: ready=%v audio=%v text=%v", gotReady, gotGreetingAudio, gotGreetingText)
	}

	// Verify STT received full GM Campaign Keyterms (NPCs, Scenes, Maps).
	rig.stt.mu.Lock()
	terms := append([]string(nil), rig.stt.lastCfg.Terms...)
	rig.stt.mu.Unlock()
	for _, want := range []string{"Flo", "Glyphoxa", "Taverne", "Schmiede"} {
		if !slices.Contains(terms, want) {
			t.Errorf("STT keyterms missing %q: %v", want, terms)
		}
	}

	// Ping/pong control check.
	if err := conn.WriteJSON(map[string]any{"type": "ping"}); err != nil {
		t.Fatal(err)
	}

	// Stream arbitrary chunked 16 kHz PCM16: voiced frames split across uneven chunks + silence frames.
	voiced := makeFrameBytes(5000, 3) // 3 * 1024 = 3072 bytes
	silent := makeFrameBytes(0, 4)    // 4 * 1024 = 4096 bytes
	if err := conn.WriteMessage(websocket.BinaryMessage, voiced[:1500]); err != nil {
		t.Fatal(err)
	}
	if err := conn.WriteMessage(websocket.BinaryMessage, voiced[1500:]); err != nil {
		t.Fatal(err)
	}
	if err := conn.WriteMessage(websocket.BinaryMessage, silent); err != nil {
		t.Fatal(err)
	}

	var (
		gotPong       bool
		gotUserTrans  bool
		gotReplyAudio bool
		gotReplyText  bool
		gotAudioEnd   bool
	)
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && (!gotPong || !gotUserTrans || !gotReplyAudio || !gotReplyText || !gotAudioEnd) {
		ev := readEvent(t, conn, 4*time.Second)
		if ev.msgType == websocket.BinaryMessage {
			gotReplyAudio = true
			continue
		}
		switch ev.json["type"] {
		case "pong":
			gotPong = true
		case "transcript":
			if ev.json["role"] == "user" && ev.json["text"] == "Prepare a scene in the Taverne." {
				gotUserTrans = true
			}
			if ev.json["role"] == "assistant" && strings.Contains(ev.json["text"].(string), "Taverne") {
				gotReplyText = true
			}
		case "audio_end":
			if gotUserTrans {
				gotAudioEnd = true
			}
		}
	}
	if !gotPong || !gotUserTrans || !gotReplyAudio || !gotReplyText || !gotAudioEnd {
		t.Fatalf("turn incomplete: pong=%v user=%v audio=%v reply=%v end=%v",
			gotPong, gotUserTrans, gotReplyAudio, gotReplyText, gotAudioEnd)
	}

	// Graceful stop sends "ended" with reason "stopped".
	if err := conn.WriteJSON(map[string]any{"type": "stop"}); err != nil {
		t.Fatal(err)
	}
	var gotEnded bool
	for range 10 {
		ev := readEvent(t, conn, 3*time.Second)
		if ev.msgType == websocket.TextMessage && ev.json["type"] == "ended" {
			if ev.json["reason"] != string(browsercall.EndReasonStopped) {
				t.Fatalf("ended reason = %v, want stopped", ev.json["reason"])
			}
			gotEnded = true
			break
		}
	}
	if !gotEnded {
		t.Fatal("did not receive terminal ended frame")
	}
	_ = conn.Close()

	// Wait briefly for server teardown + usage flush.
	waitUntil(t, 2*time.Second, func() bool { return !rig.hub.IsActive(rig.tenantID) })
	rows := rig.store.usageSnapshot()
	var hasSTT, hasTTS bool
	for _, row := range rows {
		if row.Component == storage.ComponentSTT && row.STTAudioSeconds > 0 {
			hasSTT = true
		}
		if row.Component == storage.ComponentTTS && row.TTSCharacters > 0 {
			hasTTS = true
		}
	}
	if !hasSTT || !hasTTS {
		t.Fatalf("expected both STT and TTS usage rows flushed, got %+v", rows)
	}
}

func TestBrowserCall_VADBargeInAndManualBargeIn(t *testing.T) {
	verifyNoLeaks(t)

	var firstAudioSent atomic.Bool
	rig := newTestRig(t, func(cfg *browsercall.Config, _ *fakeStore) {
		cfg.BargeInConfirmWindow = 80 * time.Millisecond
	})
	rig.tts.chunkCount = 20
	rig.tts.chunkDelay = 40 * time.Millisecond
	rig.tts.onFirstSent = func() { firstAudioSent.Store(true) }

	conn, _, err := rig.dial(t)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()

	// Wait until Butler's greeting has actually started streaming audio.
	var greetingTurnID string
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && greetingTurnID == "" {
		ev := readEvent(t, conn, 3*time.Second)
		if ev.msgType == websocket.TextMessage && ev.json["type"] == "audio_start" {
			greetingTurnID, _ = ev.json["turn_id"].(string)
		}
	}
	if greetingTurnID == "" {
		t.Fatal("greeting never emitted audio_start")
	}

	// Send continuous voiced frames exceeding the 80ms barge-in confirm window.
	for range 5 {
		if err := conn.WriteMessage(websocket.BinaryMessage, makeFrameBytes(6000, 1)); err != nil {
			t.Fatal(err)
		}
		time.Sleep(30 * time.Millisecond)
	}

	var gotBarge bool
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && !gotBarge {
		ev := readEvent(t, conn, 2*time.Second)
		if ev.msgType == websocket.TextMessage && ev.json["type"] == "barge_in" {
			if ev.json["turn_id"] != greetingTurnID {
				t.Fatalf("barge_in turn_id = %v, want %q", ev.json["turn_id"], greetingTurnID)
			}
			gotBarge = true
		}
	}
	if !gotBarge {
		t.Fatal("expected VAD barge_in event during audible greeting")
	}

	// Mute flushes cleanly and stops further audio from triggering STT.
	if err := conn.WriteJSON(map[string]any{"type": "mute", "muted": true}); err != nil {
		t.Fatal(err)
	}
	if err := conn.WriteJSON(map[string]any{"type": "stop"}); err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	waitUntil(t, 2*time.Second, func() bool { return !rig.hub.IsActive(rig.tenantID) })
}

func TestBrowserCall_ManualBargeInAndIdleCloseAndSpendCap(t *testing.T) {
	t.Run("manual client barge_in cancels answering turn immediately", func(t *testing.T) {
		verifyNoLeaks(t)
		rig := newTestRig(t)
		rig.tts.chunkCount = 20
		rig.tts.chunkDelay = 40 * time.Millisecond

		conn, _, err := rig.dial(t)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()

		var turnID string
		for turnID == "" {
			ev := readEvent(t, conn, 3*time.Second)
			if ev.msgType == websocket.TextMessage && ev.json["type"] == "audio_start" {
				turnID, _ = ev.json["turn_id"].(string)
			}
		}
		if err := conn.WriteJSON(map[string]any{"type": "barge_in"}); err != nil {
			t.Fatal(err)
		}
		var gotBarge bool
		for !gotBarge {
			ev := readEvent(t, conn, 3*time.Second)
			if ev.msgType == websocket.TextMessage && ev.json["type"] == "barge_in" && ev.json["turn_id"] == turnID {
				gotBarge = true
			}
		}
		_ = conn.WriteJSON(map[string]any{"type": "stop"})
		_ = conn.Close()
		waitUntil(t, 2*time.Second, func() bool { return !rig.hub.IsActive(rig.tenantID) })
	})

	t.Run("idle close ends call with idle_no_audio", func(t *testing.T) {
		verifyNoLeaks(t)
		rig := newTestRig(t, func(cfg *browsercall.Config, _ *fakeStore) {
			cfg.IdleTimeout = 120 * time.Millisecond
		})
		conn, _, err := rig.dial(t)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()

		var gotIdle bool
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) && !gotIdle {
			ev := readEvent(t, conn, 2*time.Second)
			if ev.msgType == websocket.TextMessage && ev.json["type"] == "ended" && ev.json["reason"] == string(browsercall.EndReasonIdleNoAudio) {
				gotIdle = true
			}
		}
		if !gotIdle {
			t.Fatal("expected idle_no_audio termination")
		}
		_ = conn.Close()
		waitUntil(t, 2*time.Second, func() bool { return !rig.hub.IsActive(rig.tenantID) })
	})

	t.Run("spend cap ends call with spend_cap", func(t *testing.T) {
		verifyNoLeaks(t)
		tinyCap := 0.000001
		rig := newTestRig(t, func(_ *browsercall.Config, st *fakeStore) {
			st.spendCaps = storage.SpendCaps{SoftUSD: &tinyCap}
		})
		conn, _, err := rig.dial(t)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()

		var gotSpendCap bool
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) && !gotSpendCap {
			ev := readEvent(t, conn, 2*time.Second)
			if ev.msgType == websocket.TextMessage && ev.json["type"] == "ended" && ev.json["reason"] == string(browsercall.EndReasonSpendCap) {
				gotSpendCap = true
			}
		}
		if !gotSpendCap {
			t.Fatal("expected spend_cap termination once greeting TTS exceeded soft cap")
		}
		_ = conn.Close()
		waitUntil(t, 2*time.Second, func() bool { return !rig.hub.IsActive(rig.tenantID) })
	})
}

func TestBrowserCall_RealSileroVADSmoke(t *testing.T) {
	verifyNoLeaks(t)
	// Leaving cfg.VAD nil uses the real embedded pure-Go Silero VAD v5 engine.
	rig := newTestRig(t, func(cfg *browsercall.Config, _ *fakeStore) {
		cfg.VAD = nil
	})
	conn, _, err := rig.dial(t)
	if err != nil {
		t.Fatalf("dial with real Silero VAD: %v", err)
	}
	defer conn.Close()

	ev := readEvent(t, conn, 3*time.Second)
	if ev.json["type"] != "ready" {
		t.Fatalf("first event = %v, want ready", ev.json)
	}
	// Stream 5 silent frames through real Silero VAD v5 to confirm zero errors/panics.
	if err := conn.WriteMessage(websocket.BinaryMessage, makeFrameBytes(0, 5)); err != nil {
		t.Fatal(err)
	}
	if err := conn.WriteJSON(map[string]any{"type": "stop"}); err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	waitUntil(t, 2*time.Second, func() bool { return !rig.hub.IsActive(rig.tenantID) })
}

func TestBrowserCall_BargeInDuringBufferedClientPlaybackAfterFastTTS(t *testing.T) {
	verifyNoLeaks(t)
	rig := newTestRig(t, func(cfg *browsercall.Config, _ *fakeStore) {
		cfg.BargeInConfirmWindow = 80 * time.Millisecond
	})
	// Fast TTS burst: 2 seconds of 24 kHz mono PCM16 (96,000 bytes) emitted
	// instantly (zero chunkDelay), so audio_end + state:idle arrive right away
	// while ~2s of audio remain audible in the browser's playback queue.
	rig.tts.chunkCount = 1
	rig.tts.chunkBytes = 24000 * 2 * 2 // 2.0 seconds of audio
	rig.tts.chunkDelay = 0

	conn, _, err := rig.dial(t)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()

	// Drain until greeting finishes streaming (audio_start + audio_end + idle).
	var greetingTurnID string
	var gotAudioEnd bool
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) && (greetingTurnID == "" || !gotAudioEnd) {
		ev := readEvent(t, conn, 3*time.Second)
		if ev.msgType != websocket.TextMessage {
			continue
		}
		if ev.json["type"] == "audio_start" {
			greetingTurnID, _ = ev.json["turn_id"].(string)
		}
		if ev.json["type"] == "audio_end" {
			gotAudioEnd = true
		}
	}
	if greetingTurnID == "" || !gotAudioEnd {
		t.Fatalf("expected fast greeting to finish streaming: turn=%q end=%v", greetingTurnID, gotAudioEnd)
	}

	// Send continuous voiced frames > 80ms while browser playback window (2s) is
	// still active; server MUST still emit barge_in for greetingTurnID!
	for range 5 {
		if err := conn.WriteMessage(websocket.BinaryMessage, makeFrameBytes(6000, 1)); err != nil {
			t.Fatal(err)
		}
		time.Sleep(30 * time.Millisecond)
	}

	var gotBarge bool
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && !gotBarge {
		ev := readEvent(t, conn, 2*time.Second)
		if ev.msgType == websocket.TextMessage && ev.json["type"] == "barge_in" {
			if ev.json["turn_id"] != greetingTurnID {
				t.Fatalf("barge_in turn_id = %v, want %q", ev.json["turn_id"], greetingTurnID)
			}
			gotBarge = true
		}
	}
	if !gotBarge {
		t.Fatal("expected barge_in during buffered playback window after fast TTS finished streaming")
	}
	_ = conn.WriteJSON(map[string]any{"type": "stop"})
	_ = conn.Close()
	waitUntil(t, 2*time.Second, func() bool { return !rig.hub.IsActive(rig.tenantID) })
}

func TestServeWS_DiagnosticNonUpgradeProbeReturnsExactRefusalOr426(t *testing.T) {
	rig := newTestRig(t)
	httpURL := rig.server.URL + "/api/v1/planning-calls/ws?campaign=" + rig.campID.String() + "&thread=" + rig.threadID.String()

	// Cross-site non-upgrade probe is still rejected 403.
	req, _ := http.NewRequest(http.MethodGet, httpURL, nil)
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-site probe status = %d, want 403", resp.StatusCode)
	}

	// Same-origin probe when a Discord Voice Session is active returns 409 JSON.
	rig.presence.voiceSession = true
	req2, _ := http.NewRequest(http.MethodGet, httpURL, nil)
	req2.Header.Set("Sec-Fetch-Site", "same-origin")
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	var payload map[string]string
	_ = json.NewDecoder(resp2.Body).Decode(&payload)
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusConflict || payload["code"] != "voice_session_active" {
		t.Fatalf("conflict probe = (%d, %v), want (409, voice_session_active)", resp2.StatusCode, payload)
	}

	// Same-origin probe when all checks pass returns 426 without reserving the slot.
	rig.presence.voiceSession = false
	req3, _ := http.NewRequest(http.MethodGet, httpURL, nil)
	req3.Header.Set("Sec-Fetch-Site", "same-origin")
	resp3, err := http.DefaultClient.Do(req3)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp3.Body.Close()
	if resp3.StatusCode != http.StatusUpgradeRequired {
		t.Fatalf("ready probe status = %d, want 426", resp3.StatusCode)
	}
	if rig.hub.IsActive(rig.tenantID) {
		t.Fatal("diagnostic probe must never reserve or activate a tenant slot")
	}
}

func waitUntil(t *testing.T, timeout time.Duration, pred func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if pred() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !pred() {
		t.Fatalf("condition not met within %v", timeout)
	}
}

var _ = errors.New
