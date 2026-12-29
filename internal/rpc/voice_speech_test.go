package rpc

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/billing"
	"github.com/MrWong99/Glyphoxa/internal/spend"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/storage/crypto"
	"github.com/MrWong99/Glyphoxa/pkg/voice/audio"
	"github.com/MrWong99/Glyphoxa/pkg/voice/speech"
	"github.com/MrWong99/Glyphoxa/pkg/voice/stt"
	"github.com/MrWong99/Glyphoxa/pkg/voice/tts"
)

type fakeVoiceCampaignStore struct {
	mu              sync.Mutex
	campaigns       map[uuid.UUID]storage.Campaign
	agents          map[uuid.UUID][]storage.Agent
	characters      map[uuid.UUID][]storage.Character
	nodes           map[uuid.UUID][]storage.KGNode
	scenes          map[uuid.UUID][]storage.Scene
	maps            map[uuid.UUID][]storage.CampaignMap
	listScenesCalls int
	listMapsCalls   int
}

func (f *fakeVoiceCampaignStore) GetCampaignInTenant(_ context.Context, tenantID, id uuid.UUID) (storage.Campaign, error) {
	c, ok := f.campaigns[id]
	if !ok || c.TenantID != tenantID {
		return storage.Campaign{}, storage.ErrNotFound
	}
	return c, nil
}

func (f *fakeVoiceCampaignStore) ListAgents(_ context.Context, campaignID uuid.UUID) ([]storage.Agent, error) {
	return append([]storage.Agent(nil), f.agents[campaignID]...), nil
}

func (f *fakeVoiceCampaignStore) GetAgent(_ context.Context, id uuid.UUID) (storage.Agent, error) {
	for _, list := range f.agents {
		for _, a := range list {
			if a.ID == id {
				return a, nil
			}
		}
	}
	return storage.Agent{}, storage.ErrNotFound
}

func (f *fakeVoiceCampaignStore) GetButler(_ context.Context, campaignID uuid.UUID) (storage.Agent, error) {
	for _, a := range f.agents[campaignID] {
		if a.Role == storage.AgentRoleButler {
			return a, nil
		}
	}
	return storage.Agent{}, storage.ErrNotFound
}

func (f *fakeVoiceCampaignStore) ListCharacters(_ context.Context, campaignID uuid.UUID) ([]storage.Character, error) {
	return append([]storage.Character(nil), f.characters[campaignID]...), nil
}

func (f *fakeVoiceCampaignStore) ListNodes(_ context.Context, campaignID uuid.UUID) ([]storage.KGNode, error) {
	return append([]storage.KGNode(nil), f.nodes[campaignID]...), nil
}

func (f *fakeVoiceCampaignStore) ListScenes(_ context.Context, campaignID uuid.UUID) ([]storage.Scene, error) {
	f.mu.Lock()
	f.listScenesCalls++
	f.mu.Unlock()
	return append([]storage.Scene(nil), f.scenes[campaignID]...), nil
}

func (f *fakeVoiceCampaignStore) ListMaps(_ context.Context, campaignID uuid.UUID) ([]storage.CampaignMap, error) {
	f.mu.Lock()
	f.listMapsCalls++
	f.mu.Unlock()
	return append([]storage.CampaignMap(nil), f.maps[campaignID]...), nil
}

func (f *fakeVoiceCampaignStore) resetCallCounts() {
	f.mu.Lock()
	f.listScenesCalls = 0
	f.listMapsCalls = 0
	f.mu.Unlock()
}

type recordingSTT struct {
	mu      sync.Mutex
	lastCfg speech.STTConfig
	frames  []audio.Frame
	text    string
	err     error
}

func (r *recordingSTT) Transcribe(_ context.Context, frames []audio.Frame) (stt.Transcript, error) {
	r.mu.Lock()
	r.frames = append([]audio.Frame(nil), frames...)
	text, err := r.text, r.err
	r.mu.Unlock()
	if err != nil {
		return stt.Transcript{}, err
	}
	return stt.Transcript{Text: text}, nil
}

type recordingTTS struct {
	mu       sync.Mutex
	lastCfg  speech.TTSConfig
	requests []tts.SynthesizeRequest
	pcmChunk []byte
	rate     int
	err      error
}

func (r *recordingTTS) Synthesize(_ context.Context, req tts.SynthesizeRequest) (<-chan tts.AudioChunk, error) {
	r.mu.Lock()
	r.requests = append(r.requests, req)
	pcm := append([]byte(nil), r.pcmChunk...)
	rate := r.rate
	err := r.err
	r.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if rate == 0 {
		rate = 24000
	}
	ch := make(chan tts.AudioChunk, 1)
	ch <- tts.AudioChunk{PCM: pcm, SampleRate: rate, Channels: 1}
	close(ch)
	return ch, nil
}

func (r *recordingTTS) AudioMarkupPrompt(tts.Voice) string { return "" }

func makePCM16Silence(samples int) []byte {
	out := make([]byte, samples*2)
	for i := range samples {
		binary.LittleEndian.PutUint16(out[i*2:], uint16(i%100))
	}
	return out
}

func TestDecodeDictationPCM_ValidationAndWAVStripping(t *testing.T) {
	t.Parallel()
	pcm := makePCM16Silence(1600) // 100 ms at 16 kHz mono

	// Raw PCM16 works with empty or explicit format.
	got, err := decodeDictationPCM(pcm, "")
	if err != nil || len(got) != len(pcm) {
		t.Fatalf("raw PCM empty format = (%d, %v), want %d bytes", len(got), err, len(pcm))
	}
	got, err = decodeDictationPCM(pcm, "pcm_s16le_16")
	if err != nil || len(got) != len(pcm) {
		t.Fatalf("raw PCM explicit format = (%d, %v), want %d bytes", len(got), err, len(pcm))
	}

	// Canonical 16 kHz mono WAV strips header cleanly (both explicit "wav" and auto-detect "").
	wav := encodeWAV(pcm, 16000, 1)
	got, err = decodeDictationPCM(wav, "wav")
	if err != nil || len(got) != len(pcm) {
		t.Fatalf("canonical WAV = (%d, %v), want %d bytes", len(got), err, len(pcm))
	}
	got, err = decodeDictationPCM(wav, "")
	if err != nil || len(got) != len(pcm) {
		t.Fatalf("auto-detected WAV = (%d, %v), want %d bytes", len(got), err, len(pcm))
	}

	// WAV with an extra metadata chunk (JUNK) before data.
	var withJunk []byte
	withJunk = append(withJunk, "RIFF"...)
	junkPayload := []byte("abc") // odd length tests word-alignment pad
	totalSize := uint32(4 + (8 + 16) + (8 + len(junkPayload) + 1) + (8 + len(pcm)))
	withJunk = appendU32(withJunk, totalSize)
	withJunk = append(withJunk, "WAVE"...)
	withJunk = append(withJunk, "fmt "...)
	withJunk = appendU32(withJunk, 16)
	withJunk = appendU16(withJunk, 1) // PCM
	withJunk = appendU16(withJunk, 1) // mono
	withJunk = appendU32(withJunk, 16000)
	withJunk = appendU32(withJunk, 32000)
	withJunk = appendU16(withJunk, 2)
	withJunk = appendU16(withJunk, 16)
	withJunk = append(withJunk, "JUNK"...)
	withJunk = appendU32(withJunk, uint32(len(junkPayload)))
	withJunk = append(withJunk, junkPayload...)
	withJunk = append(withJunk, 0) // pad byte
	withJunk = append(withJunk, "data"...)
	withJunk = appendU32(withJunk, uint32(len(pcm)))
	withJunk = append(withJunk, pcm...)
	got, err = decodeDictationPCM(withJunk, "wav")
	if err != nil || len(got) != len(pcm) {
		t.Fatalf("WAV with JUNK chunk = (%d, %v), want %d bytes", len(got), err, len(pcm))
	}

	// Reject bad inputs cleanly.
	badCases := []struct {
		name   string
		data   []byte
		format string
	}{
		{"empty raw", nil, ""},
		{"odd pcm bytes", []byte{1, 2, 3}, "pcm_s16le_16"},
		{"unknown format", pcm, "ogg"},
		{"short wav", []byte("RIFF1234WAVE"), "wav"},
		{"non-wav bytes marked wav", pcm, "wav"},
		{"wrong sample rate 44.1k", encodeWAV(pcm, 44100, 1), "wav"},
		{"stereo wav", encodeWAV(pcm, 16000, 2), "wav"},
		{"truncated data chunk", wav[:len(wav)-10], "wav"},
	}
	for _, tc := range badCases {
		if _, err := decodeDictationPCM(tc.data, tc.format); err == nil {
			t.Errorf("%s: expected error, got nil", tc.name)
		}
	}
}

func TestStripMarkdownForSpeech(t *testing.T) {
	t.Parallel()
	in := "# The **Prancing Pony**\n\n> A _cozy_ tavern in [Bree](https://example.com) with `snake_case_id` and my_var_name.\n\n- Talk to *Bart* ~~the spy~~\n- ![Map](https://img)\n\n```go\nfmt.Println(\"skip\")\n```\n---\nEnd."
	got := stripMarkdownForSpeech(in)
	for _, unwanted := range []string{"#", "**", "https://", "```", "fmt.Println", "~~", "---"} {
		if strings.Contains(got, unwanted) {
			t.Errorf("stripped markdown still contains %q:\n%s", unwanted, got)
		}
	}
	for _, want := range []string{"The Prancing Pony", "A cozy tavern in Bree with snake_case_id and my_var_name.", "Talk to Bart the spy", "Map", "End."} {
		if !strings.Contains(got, want) {
			t.Errorf("stripped markdown missing %q:\n%s", want, got)
		}
	}
}

func TestSplitSpeechChunks(t *testing.T) {
	t.Parallel()
	text := strings.Repeat("The innkeeper pours another mug of ale. ", 40) // ~1600 runes
	chunks := splitSpeechChunks(text, 500)
	if len(chunks) < 3 {
		t.Fatalf("expected >= 3 chunks, got %d", len(chunks))
	}
	for i, c := range chunks {
		if len([]rune(c)) > 500 {
			t.Errorf("chunk %d length %d exceeds 500", i, len([]rune(c)))
		}
		if !strings.HasSuffix(c, ".") {
			t.Errorf("chunk %d did not split on sentence boundary: %q", i, c)
		}
	}
}

func TestTranscribeAudio_CampaignKeytermsAndGuestPrivacyInvariant(t *testing.T) {
	t.Parallel()
	cipher, err := crypto.New(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	tenantID := uuid.New()
	campID := uuid.New()
	otherCampID := uuid.New()
	publicNPCID := uuid.New()
	secretNPCID := uuid.New()
	unlinkedSecretNPCID := uuid.New()
	butlerID := uuid.New()

	campStore := &fakeVoiceCampaignStore{
		campaigns: map[uuid.UUID]storage.Campaign{
			campID: {ID: campID, TenantID: tenantID, Name: "Testibus", Language: "de-DE"},
		},
		agents: map[uuid.UUID][]storage.Agent{
			campID: {
				{ID: publicNPCID, CampaignID: campID, Name: "Flo", Aliases: []string{"Florentin"}, Role: storage.AgentRoleCharacter},
				{ID: secretNPCID, CampaignID: campID, Name: "Malakor", Aliases: []string{"ShadowLord"}, Role: storage.AgentRoleCharacter},
				{ID: unlinkedSecretNPCID, CampaignID: campID, Name: "UnlinkedAssassin", Aliases: []string{"SilentBlade"}, Role: storage.AgentRoleCharacter},
				{ID: butlerID, CampaignID: campID, Name: "Glyphoxa", Role: storage.AgentRoleButler},
			},
		},
		characters: map[uuid.UUID][]storage.Character{
			campID: {
				{ID: uuid.New(), CampaignID: campID, Name: "Kaelen", Aliases: []string{"Kael"}},
			},
		},
		nodes: map[uuid.UUID][]storage.KGNode{
			campID: {
				{ID: uuid.New(), CampaignID: campID, Name: "Waterdeep", GMPrivate: false},
				{ID: uuid.New(), CampaignID: campID, Name: "Flo", GMPrivate: false, AgentID: uuid.NullUUID{UUID: publicNPCID, Valid: true}},
				{ID: uuid.New(), CampaignID: campID, Name: "SecretTraitorPlot", GMPrivate: true},
				{ID: uuid.New(), CampaignID: campID, Name: "MalakorNode", GMPrivate: true, AgentID: uuid.NullUUID{UUID: secretNPCID, Valid: true}},
			},
		},
		scenes: map[uuid.UUID][]storage.Scene{
			campID: {
				{ID: uuid.New(), CampaignID: campID, Name: "Taverne Zum Anker"},
				{ID: uuid.New(), CampaignID: campID, Name: "Geheime Kultkammer"},
			},
		},
		maps: map[uuid.UUID][]storage.CampaignMap{
			campID: {
				{ID: uuid.New(), CampaignID: campID, Name: "Schmiedegasse", GMPrivate: false},
				{ID: uuid.New(), CampaignID: campID, Name: "Fallengrube", GMPrivate: true},
			},
		},
	}

	store := &fakeVoiceStore{
		configs: map[storage.Component]storage.ProviderConfig{
			storage.ComponentSTT: savedConfig(t, cipher, storage.ComponentSTT, "elevenlabs", "stt-secret-key"),
		},
	}
	rec := &recordingSTT{text: "Hallo Flo in Waterdeep"}
	reg := speech.NewRegistry()
	reg.RegisterSTT("elevenlabs", func(cfg speech.STTConfig) (stt.Recognizer, error) {
		rec.lastCfg = cfg
		return rec, nil
	})

	srv := NewVoiceServer(store, cipher, nil)
	srv.SetSpeechRegistry(reg)
	srv.SetCampaignStore(campStore)

	pcm := makePCM16Silence(16000) // 1.0s at 16 kHz mono

	t.Run("GM receives full keyterms including GM-private nodes, agents, scenes, and maps", func(t *testing.T) {
		campStore.resetCallCounts()
		ctx := auth.WithTenant(t.Context(), tenantID)
		res, err := srv.TranscribeAudio(ctx, connect.NewRequest(&managementv1.TranscribeAudioRequest{
			Audio:      encodeWAV(pcm, 16000, 1),
			CampaignId: campID.String(),
			Format:     "wav",
		}))
		if err != nil {
			t.Fatalf("TranscribeAudio GM: %v", err)
		}
		if res.Msg.GetText() != "Hallo Flo in Waterdeep" || res.Msg.GetLanguage() != "de" || res.Msg.GetProvider() != "elevenlabs" || res.Msg.GetDurationMs() != 1000 {
			t.Fatalf("unexpected response: %+v", res.Msg)
		}
		if rec.lastCfg.APIKey != "stt-secret-key" {
			t.Errorf("APIKey = %q, want stt-secret-key", rec.lastCfg.APIKey)
		}
		for _, want := range []string{
			"Flo", "Malakor", "Glyphoxa", "Kaelen", "Waterdeep", "SecretTraitorPlot",
			"Taverne Zum Anker", "Geheime Kultkammer", "Schmiedegasse", "Fallengrube",
		} {
			if !slices.Contains(rec.lastCfg.Terms, want) {
				t.Errorf("GM keyterms missing %q: %v", want, rec.lastCfg.Terms)
			}
		}
		if campStore.listScenesCalls != 1 || campStore.listMapsCalls != 1 {
			t.Errorf("GM store calls = (scenes:%d, maps:%d), want (1, 1)", campStore.listScenesCalls, campStore.listMapsCalls)
		}
		rows := store.usageRows()
		if len(rows) != 1 || rows[0].TenantID != tenantID || rows[0].Component != storage.ComponentSTT || rows[0].Provider != "elevenlabs" || rows[0].STTAudioSeconds < 0.9 {
			t.Fatalf("unexpected STT usage rows: %+v", rows)
		}
	})

	t.Run("Campaign Guest with wiki.read only NEVER receives scenes, maps, gm_private nodes, private agents, or unlinked NPCs", func(t *testing.T) {
		campStore.resetCallCounts()
		ctx := auth.WithTenant(t.Context(), tenantID)
		ctx = auth.WithGuest(ctx, auth.GuestScope{
			CampaignID: campID,
			Rights:     auth.NewRightSet(auth.RightWikiRead),
		})
		_, err := srv.TranscribeAudio(ctx, connect.NewRequest(&managementv1.TranscribeAudioRequest{
			Audio:      pcm,
			CampaignId: campID.String(),
			Format:     "pcm_s16le_16",
		}))
		if err != nil {
			t.Fatalf("TranscribeAudio guest: %v", err)
		}
		for _, secret := range []string{
			"SecretTraitorPlot", "Malakor", "ShadowLord", "MalakorNode", "UnlinkedAssassin", "SilentBlade",
			"Taverne Zum Anker", "Geheime Kultkammer", "Schmiedegasse", "Fallengrube",
		} {
			if slices.Contains(rec.lastCfg.Terms, secret) {
				t.Errorf("SECURITY VIOLATION: guest keyterms leaked GM-private/unlinked/scene/map %q in %v", secret, rec.lastCfg.Terms)
			}
		}
		for _, pub := range []string{"Flo", "Florentin", "Glyphoxa", "Kaelen", "Waterdeep"} {
			if !slices.Contains(rec.lastCfg.Terms, pub) {
				t.Errorf("guest keyterms missing public term %q in %v", pub, rec.lastCfg.Terms)
			}
		}
		if campStore.listScenesCalls != 0 || campStore.listMapsCalls != 0 {
			t.Errorf("guest without maps.read store calls = (scenes:%d, maps:%d), want (0, 0)", campStore.listScenesCalls, campStore.listMapsCalls)
		}
	})

	t.Run("Campaign Guest with maps.read receives only public maps and zero scenes or gm_private maps", func(t *testing.T) {
		campStore.resetCallCounts()
		ctx := auth.WithTenant(t.Context(), tenantID)
		ctx = auth.WithGuest(ctx, auth.GuestScope{
			CampaignID: campID,
			Rights:     auth.NewRightSet(auth.RightMapsRead, auth.RightWikiSecrets),
		})
		_, err := srv.TranscribeAudio(ctx, connect.NewRequest(&managementv1.TranscribeAudioRequest{
			Audio:      pcm,
			CampaignId: campID.String(),
			Format:     "pcm_s16le_16",
		}))
		if err != nil {
			t.Fatalf("TranscribeAudio maps.read guest: %v", err)
		}
		if !slices.Contains(rec.lastCfg.Terms, "Schmiedegasse") {
			t.Errorf("maps.read guest missing public map %q in %v", "Schmiedegasse", rec.lastCfg.Terms)
		}
		for _, hidden := range []string{
			"Taverne Zum Anker", "Geheime Kultkammer", // Scenes are GM-only
			"Fallengrube",                                      // gm_private Map
			"Waterdeep", "SecretTraitorPlot", "Flo", "Malakor", // no wiki.read
		} {
			if slices.Contains(rec.lastCfg.Terms, hidden) {
				t.Errorf("SECURITY VIOLATION: maps.read guest leaked %q in %v", hidden, rec.lastCfg.Terms)
			}
		}
		if campStore.listScenesCalls != 0 || campStore.listMapsCalls != 1 {
			t.Errorf("maps.read guest store calls = (scenes:%d, maps:%d), want (0, 1)", campStore.listScenesCalls, campStore.listMapsCalls)
		}
	})

	t.Run("Campaign Guest without wiki.read or maps.read receives no KG nodes, maps, scenes, or non-Butler NPC agents", func(t *testing.T) {
		campStore.resetCallCounts()
		ctx := auth.WithTenant(t.Context(), tenantID)
		ctx = auth.WithGuest(ctx, auth.GuestScope{
			CampaignID: campID,
			Rights:     auth.NewRightSet(),
		})
		_, err := srv.TranscribeAudio(ctx, connect.NewRequest(&managementv1.TranscribeAudioRequest{
			Audio:      pcm,
			CampaignId: campID.String(),
		}))
		if err != nil {
			t.Fatalf("TranscribeAudio no-rights guest: %v", err)
		}
		for _, hidden := range []string{
			"Waterdeep", "SecretTraitorPlot", "Flo", "Florentin", "Malakor", "UnlinkedAssassin",
			"Taverne Zum Anker", "Geheime Kultkammer", "Schmiedegasse", "Fallengrube",
		} {
			if slices.Contains(rec.lastCfg.Terms, hidden) {
				t.Errorf("no-rights guest received hidden term %q in %v", hidden, rec.lastCfg.Terms)
			}
		}
		for _, allowed := range []string{"Glyphoxa", "Kaelen"} {
			if !slices.Contains(rec.lastCfg.Terms, allowed) {
				t.Errorf("no-rights guest missing allowed term %q in %v", allowed, rec.lastCfg.Terms)
			}
		}
		if campStore.listScenesCalls != 0 || campStore.listMapsCalls != 0 {
			t.Errorf("no-rights guest store calls = (scenes:%d, maps:%d), want (0, 0)", campStore.listScenesCalls, campStore.listMapsCalls)
		}
	})

	t.Run("Campaign Guest targeting foreign campaign fails closed", func(t *testing.T) {
		ctx := auth.WithTenant(t.Context(), tenantID)
		ctx = auth.WithGuest(ctx, auth.GuestScope{CampaignID: campID})
		_, err := srv.TranscribeAudio(ctx, connect.NewRequest(&managementv1.TranscribeAudioRequest{
			Audio:      pcm,
			CampaignId: otherCampID.String(),
		}))
		if connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Fatalf("foreign campaign err = %v, want PermissionDenied", err)
		}
	})
}

func TestTranscribeAudio_TTSKeyFallbackAndCustomProvider(t *testing.T) {
	t.Parallel()
	cipher, err := crypto.New(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	tenantID := uuid.New()
	pcm := makePCM16Silence(1600)

	// Only ComponentTTS saved for elevenlabs: TranscribeAudio reuses it.
	store := &fakeVoiceStore{
		configs: map[storage.Component]storage.ProviderConfig{
			storage.ComponentTTS: savedConfig(t, cipher, storage.ComponentTTS, "elevenlabs", "shared-eleven-key"),
		},
	}
	rec := &recordingSTT{text: "fallback works"}
	reg := speech.NewRegistry()
	reg.RegisterSTT("elevenlabs", func(cfg speech.STTConfig) (stt.Recognizer, error) {
		rec.lastCfg = cfg
		return rec, nil
	})
	srv := NewVoiceServer(store, cipher, nil)
	srv.SetSpeechRegistry(reg)

	ctx := auth.WithTenant(t.Context(), tenantID)
	res, err := srv.TranscribeAudio(ctx, connect.NewRequest(&managementv1.TranscribeAudioRequest{
		Audio:    pcm,
		Language: "en-US",
	}))
	if err != nil {
		t.Fatalf("TranscribeAudio TTS-key fallback: %v", err)
	}
	if rec.lastCfg.APIKey != "shared-eleven-key" || res.Msg.GetLanguage() != "en" {
		t.Fatalf("got key=%q lang=%q, want shared-eleven-key / en", rec.lastCfg.APIKey, res.Msg.GetLanguage())
	}

	// Seeded "env" ComponentSTT row + saved ElevenLabs ComponentTTS BYOK key:
	// must reuse the saved TTS key and NEVER consult Platform Key entitlement.
	store.configs[storage.ComponentSTT] = storage.ProviderConfig{
		Component:        storage.ComponentSTT,
		Provider:         "elevenlabs",
		CredentialsLast4: "env",
	}
	ent := &scriptedEnt{allowed: false}
	srv.SetKeyEntitlement(ent)
	res, err = srv.TranscribeAudio(ctx, connect.NewRequest(&managementv1.TranscribeAudioRequest{
		Audio:    pcm,
		Language: "de-DE",
	}))
	if err != nil {
		t.Fatalf("TranscribeAudio env-STT + BYOK-TTS fallback: %v", err)
	}
	if rec.lastCfg.APIKey != "shared-eleven-key" || res.Msg.GetLanguage() != "de" {
		t.Fatalf("got key=%q lang=%q, want shared-eleven-key / de", rec.lastCfg.APIKey, res.Msg.GetLanguage())
	}
	if len(ent.consultedFor()) != 0 {
		t.Errorf("entitlement consulted despite saved ElevenLabs TTS BYOK key: %v", ent.consultedFor())
	}

	// Pluggable custom provider registered in speech.Registry works with zero RPC changes.
	store.configs[storage.ComponentSTT] = savedConfig(t, cipher, storage.ComponentSTT, "groq", "groq-key")
	groqRec := &recordingSTT{text: "from groq"}
	reg.RegisterSTT("groq", func(cfg speech.STTConfig) (stt.Recognizer, error) {
		groqRec.lastCfg = cfg
		return groqRec, nil
	})
	res, err = srv.TranscribeAudio(ctx, connect.NewRequest(&managementv1.TranscribeAudioRequest{Audio: pcm}))
	if err != nil {
		t.Fatalf("TranscribeAudio custom provider: %v", err)
	}
	if res.Msg.GetProvider() != "groq" || res.Msg.GetText() != "from groq" || groqRec.lastCfg.APIKey != "groq-key" {
		t.Fatalf("unexpected custom provider result: %+v, cfg=%+v", res.Msg, groqRec.lastCfg)
	}
}

func TestReadAloud_VoiceResolutionChunkingAndGuestVisibility(t *testing.T) {
	t.Parallel()
	cipher, err := crypto.New(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	tenantID := uuid.New()
	campID := uuid.New()
	butlerID := uuid.New()
	publicAgentID := uuid.New()
	unlinkedAgentID := uuid.New()
	secretAgentID := uuid.New()

	butlerVoiceJSON, _ := json.Marshal(tts.Voice{ProviderID: "elevenlabs", VoiceID: "butler-voice-123"})
	publicVoiceJSON, _ := json.Marshal(tts.Voice{ProviderID: "elevenlabs", VoiceID: "public-voice-456"})
	unlinkedVoiceJSON, _ := json.Marshal(tts.Voice{ProviderID: "elevenlabs", VoiceID: "unlinked-voice-789"})
	secretVoiceJSON, _ := json.Marshal(tts.Voice{ProviderID: "elevenlabs", VoiceID: "secret-voice-999"})

	campStore := &fakeVoiceCampaignStore{
		campaigns: map[uuid.UUID]storage.Campaign{
			campID: {ID: campID, TenantID: tenantID, Name: "Testibus", Language: "en"},
		},
		agents: map[uuid.UUID][]storage.Agent{
			campID: {
				{ID: butlerID, CampaignID: campID, Name: "Glyphoxa", Role: storage.AgentRoleButler, Voice: butlerVoiceJSON},
				{ID: publicAgentID, CampaignID: campID, Name: "Flo", Role: storage.AgentRoleCharacter, Voice: publicVoiceJSON},
				{ID: unlinkedAgentID, CampaignID: campID, Name: "Unlinked", Role: storage.AgentRoleCharacter, Voice: unlinkedVoiceJSON},
				{ID: secretAgentID, CampaignID: campID, Name: "Malakor", Role: storage.AgentRoleCharacter, Voice: secretVoiceJSON},
			},
		},
		nodes: map[uuid.UUID][]storage.KGNode{
			campID: {
				{ID: uuid.New(), CampaignID: campID, Name: "Flo", GMPrivate: false, AgentID: uuid.NullUUID{UUID: publicAgentID, Valid: true}},
				{ID: uuid.New(), CampaignID: campID, Name: "Malakor", GMPrivate: true, AgentID: uuid.NullUUID{UUID: secretAgentID, Valid: true}},
			},
		},
	}

	store := &fakeVoiceStore{
		configs: map[storage.Component]storage.ProviderConfig{
			storage.ComponentTTS: savedConfig(t, cipher, storage.ComponentTTS, "elevenlabs", "tts-key"),
		},
	}
	synth := &recordingTTS{pcmChunk: make([]byte, 4800), rate: 24000} // 100 ms per chunk
	reg := speech.NewRegistry()
	reg.RegisterTTS("elevenlabs", func(cfg speech.TTSConfig) (tts.Synthesizer, error) {
		synth.lastCfg = cfg
		return synth, nil
	})

	srv := NewVoiceServer(store, cipher, nil)
	srv.SetSpeechRegistry(reg)
	srv.SetCampaignStore(campStore)

	t.Run("defaults to Campaign Butler voice, strips markdown, chunks long text, meters usage", func(t *testing.T) {
		longText := "# Recap\n\n" + strings.Repeat("The **heroes** crossed the bridge. ", 40) // ~1400 runes -> 2 chunks
		ctx := auth.WithTenant(t.Context(), tenantID)
		res, err := srv.ReadAloud(ctx, connect.NewRequest(&managementv1.ReadAloudRequest{
			Text:       longText,
			CampaignId: campID.String(),
		}))
		if err != nil {
			t.Fatalf("ReadAloud: %v", err)
		}
		if res.Msg.GetContentType() != "audio/wav" || res.Msg.GetProvider() != "elevenlabs" {
			t.Fatalf("unexpected metadata: %+v", res.Msg)
		}
		if !strings.HasPrefix(string(res.Msg.GetAudio()), "RIFF") {
			t.Fatal("audio payload is not a WAV container")
		}
		if len(synth.requests) < 2 {
			t.Fatalf("expected multi-chunk synthesis, got %d requests", len(synth.requests))
		}
		if synth.requests[0].Voice.VoiceID != "butler-voice-123" {
			t.Errorf("voice_id = %q, want butler-voice-123", synth.requests[0].Voice.VoiceID)
		}
		if strings.Contains(synth.requests[0].Sentence, "**") || strings.Contains(synth.requests[0].Sentence, "#") {
			t.Errorf("markdown was not stripped: %q", synth.requests[0].Sentence)
		}
		if res.Msg.GetDurationMs() != int32(len(synth.requests)*100) {
			t.Errorf("duration_ms = %d, want %d", res.Msg.GetDurationMs(), len(synth.requests)*100)
		}
		rows := store.usageRows()
		if len(rows) == 0 || rows[0].Component != storage.ComponentTTS || rows[0].TTSCharacters == 0 {
			t.Fatalf("expected TTS usage ledger row, got %+v", rows)
		}
	})

	t.Run("campaign-less ReadAloud falls back to default voice and respects language", func(t *testing.T) {
		ctx := auth.WithTenant(t.Context(), tenantID)
		res, err := srv.ReadAloud(ctx, connect.NewRequest(&managementv1.ReadAloudRequest{
			Text:     "Willkommen bei Glyphoxa.",
			Language: "de-DE",
		}))
		if err != nil {
			t.Fatalf("campaign-less ReadAloud: %v", err)
		}
		if res.Msg.GetContentType() != "audio/wav" || !strings.HasPrefix(string(res.Msg.GetAudio()), "RIFF") {
			t.Fatalf("unexpected campaign-less audio response: content_type=%q", res.Msg.GetContentType())
		}
		last := synth.requests[len(synth.requests)-1]
		if last.Voice.VoiceID != defaultReadAloudVoiceID || last.Voice.Language != "de" {
			t.Errorf("campaign-less voice = (%q, %q), want (%q, %q)", last.Voice.VoiceID, last.Voice.Language, defaultReadAloudVoiceID, "de")
		}
	})

	t.Run("Campaign Guest without agent_id defaults to Campaign Butler voice", func(t *testing.T) {
		guestNoWikiCtx := auth.WithGuest(auth.WithTenant(t.Context(), tenantID), auth.GuestScope{
			CampaignID: campID,
			Rights:     auth.NewRightSet(),
		})
		if _, err := srv.ReadAloud(guestNoWikiCtx, connect.NewRequest(&managementv1.ReadAloudRequest{
			Text:       "Here is how the wiki works.",
			CampaignId: campID.String(),
		})); err != nil {
			t.Fatalf("guest default butler ReadAloud: %v", err)
		}
		last := synth.requests[len(synth.requests)-1]
		if last.Voice.VoiceID != "butler-voice-123" {
			t.Errorf("guest default voice_id = %q, want butler-voice-123", last.Voice.VoiceID)
		}
	})

	t.Run("Campaign Guest agent visibility allowlist (private, unlinked, no wiki.read vs public wiki.read)", func(t *testing.T) {
		guestWikiCtx := auth.WithGuest(auth.WithTenant(t.Context(), tenantID), auth.GuestScope{
			CampaignID: campID,
			Rights:     auth.NewRightSet(auth.RightWikiRead),
		})
		guestNoWikiCtx := auth.WithGuest(auth.WithTenant(t.Context(), tenantID), auth.GuestScope{
			CampaignID: campID,
			Rights:     auth.NewRightSet(),
		})

		// Private-linked NPC refused even with wiki.read.
		if _, err := srv.ReadAloud(guestWikiCtx, connect.NewRequest(&managementv1.ReadAloudRequest{
			Text: "Hello", CampaignId: campID.String(), AgentId: secretAgentID.String(),
		})); connect.CodeOf(err) != connect.CodeNotFound {
			t.Fatalf("guest private agent err = %v, want CodeNotFound", err)
		}

		// Unlinked Character NPC refused even with wiki.read.
		if _, err := srv.ReadAloud(guestWikiCtx, connect.NewRequest(&managementv1.ReadAloudRequest{
			Text: "Hello", CampaignId: campID.String(), AgentId: unlinkedAgentID.String(),
		})); connect.CodeOf(err) != connect.CodeNotFound {
			t.Fatalf("guest unlinked agent err = %v, want CodeNotFound", err)
		}

		// Public-linked NPC refused when guest lacks wiki.read.
		if _, err := srv.ReadAloud(guestNoWikiCtx, connect.NewRequest(&managementv1.ReadAloudRequest{
			Text: "Hello", CampaignId: campID.String(), AgentId: publicAgentID.String(),
		})); connect.CodeOf(err) != connect.CodeNotFound {
			t.Fatalf("no-wiki.read guest public agent err = %v, want CodeNotFound", err)
		}

		// Public-linked NPC allowed when guest holds wiki.read.
		if _, err := srv.ReadAloud(guestWikiCtx, connect.NewRequest(&managementv1.ReadAloudRequest{
			Text: "Hello", CampaignId: campID.String(), AgentId: publicAgentID.String(),
		})); err != nil {
			t.Fatalf("wiki.read guest public agent err = %v, want nil", err)
		}
		if last := synth.requests[len(synth.requests)-1]; last.Voice.VoiceID != "public-voice-456" {
			t.Errorf("voice_id = %q, want public-voice-456", last.Voice.VoiceID)
		}

		// Butler allowed even without wiki.read.
		if _, err := srv.ReadAloud(guestNoWikiCtx, connect.NewRequest(&managementv1.ReadAloudRequest{
			Text: "Hello", CampaignId: campID.String(), AgentId: butlerID.String(),
		})); err != nil {
			t.Fatalf("no-wiki.read guest butler err = %v, want nil", err)
		}
	})

	t.Run("unknown TTS provider returns InvalidArgument before key or entitlement checks", func(t *testing.T) {
		noKeySrv := NewVoiceServer(&fakeVoiceStore{}, cipher, nil)
		noKeySrv.SetKeyEntitlement(&scriptedEnt{allowed: false})
		_, err := noKeySrv.ReadAloud(auth.WithTenant(t.Context(), tenantID), connect.NewRequest(&managementv1.ReadAloudRequest{
			Text:     "Hello",
			VoiceId:  "v1",
			Provider: "nonexistent-provider",
		}))
		if connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Fatalf("unknown provider err = %v, want CodeInvalidArgument", err)
		}
	})

	t.Run("rejects text over 4000 runes and empty markdown-only text", func(t *testing.T) {
		ctx := auth.WithTenant(t.Context(), tenantID)
		if _, err := srv.ReadAloud(ctx, connect.NewRequest(&managementv1.ReadAloudRequest{
			Text: strings.Repeat("a", maxReadAloudRunes+1),
		})); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Fatalf("oversized text err = %v, want InvalidArgument", err)
		}
		if _, err := srv.ReadAloud(ctx, connect.NewRequest(&managementv1.ReadAloudRequest{
			Text: "```code only```",
		})); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Fatalf("empty stripped text err = %v, want InvalidArgument", err)
		}
	})

	t.Run("allowance exhaustion refuses before synthesis", func(t *testing.T) {
		spent := 10.0
		capUSD := 5.0
		exhausted := billing.NewOffSession(store, fakeAllowanceChecker{
			state: spend.AllowanceState{IncludedUSD: &capUSD, MonthUSD: spent},
		}, nil)
		srvGated := NewVoiceServer(store, cipher, nil)
		srvGated.SetSpeechRegistry(reg)
		srvGated.SetOffSessionMetering(exhausted)

		ctx := auth.WithTenant(t.Context(), tenantID)
		if _, err := srvGated.ReadAloud(ctx, connect.NewRequest(&managementv1.ReadAloudRequest{
			Text:    "Hello world",
			VoiceId: "v1",
		})); connect.CodeOf(err) != connect.CodeResourceExhausted {
			t.Fatalf("exhausted ReadAloud err = %v, want ResourceExhausted", err)
		}
		if _, err := srvGated.TranscribeAudio(ctx, connect.NewRequest(&managementv1.TranscribeAudioRequest{
			Audio: makePCM16Silence(1600),
		})); connect.CodeOf(err) != connect.CodeResourceExhausted {
			t.Fatalf("exhausted TranscribeAudio err = %v, want ResourceExhausted", err)
		}
	})
}

type fakeAllowanceChecker struct {
	state spend.AllowanceState
	err   error
}

func (f fakeAllowanceChecker) AllowanceState(context.Context, uuid.UUID) (spend.AllowanceState, error) {
	return f.state, f.err
}

var _ = errors.New
