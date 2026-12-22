package rpc

import (
	"cmp"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/billing"
	"github.com/MrWong99/Glyphoxa/internal/observe"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/sttterms"
	"github.com/MrWong99/Glyphoxa/pkg/voice/audio"
	"github.com/MrWong99/Glyphoxa/pkg/voice/speech"
	"github.com/MrWong99/Glyphoxa/pkg/voice/stt"
	stteleven "github.com/MrWong99/Glyphoxa/pkg/voice/stt/elevenlabs"
	"github.com/MrWong99/Glyphoxa/pkg/voice/tts"
	ttseleven "github.com/MrWong99/Glyphoxa/pkg/voice/tts/elevenlabs"
)

const (
	// maxTranscribeAudioBytes is the hard audio payload cap for TranscribeAudio
	// (2 MiB ≈ 65s of 16 kHz mono signed 16-bit PCM). Pinned against the proto
	// Field Cap in fieldcap_pairs_test.go (ADR-0069, ADR-0077).
	maxTranscribeAudioBytes = 2 << 20

	// maxReadAloudRunes is the hard prose cap for ReadAloud (4000 runes).
	// Pinned against the proto Field Cap in fieldcap_pairs_test.go (ADR-0077).
	maxReadAloudRunes = 4000

	// dictationSampleRate / dictationFrameMs match the orchestrator's canonical
	// 16 kHz / 32 ms (512-sample) audio.Frame geometry expected by STT adapters.
	dictationSampleRate   = 16000
	dictationFrameMs      = 32
	dictationFrameSamples = dictationSampleRate * dictationFrameMs / 1000 // 512

	// transcribeTimeout bounds a single batch STT request.
	transcribeTimeout = 30 * time.Second

	// readAloudTimeout bounds the entire ReadAloud synthesis (across chunks).
	readAloudTimeout = 60 * time.Second

	// readAloudChunkRunes bounds each individual TTS synthesis chunk so long
	// prose (up to 4000 runes) synthesizes reliably without hitting per-request
	// timeouts or provider sentence-length ceilings.
	readAloudChunkRunes = 800

	// maxReadAloudPCMBytes is a defensive ceiling on accumulated PCM bytes per
	// ReadAloud request (24 MiB ≈ 8.7 minutes of 24 kHz mono PCM16) so a
	// misbehaving TTS adapter cannot exhaust web-pod memory.
	maxReadAloudPCMBytes = 24 << 20

	// defaultReadAloudVoiceID is the fallback ElevenLabs voice ("George") used
	// when neither an explicit voice_id nor a configured Campaign Butler voice
	// is available (matches wirenpc's Planning Call fallback).
	defaultReadAloudVoiceID = "JBFqnCBsd6RMkjVDRZzb"
)

// VoiceCampaignStore is the narrow Campaign/roster/KG/Scene/Map read surface
// used by [VoiceServer.TranscribeAudio] (Campaign Keyterms, ADR-0077, ADR-0078)
// and [VoiceServer.ReadAloud] (Butler/Agent voice resolution). [*storage.Store]
// satisfies it automatically.
type VoiceCampaignStore interface {
	GetCampaignInTenant(ctx context.Context, tenantID, id uuid.UUID) (storage.Campaign, error)
	ListAgents(ctx context.Context, campaignID uuid.UUID) ([]storage.Agent, error)
	GetAgent(ctx context.Context, id uuid.UUID) (storage.Agent, error)
	GetButler(ctx context.Context, campaignID uuid.UUID) (storage.Agent, error)
	ListCharacters(ctx context.Context, campaignID uuid.UUID) ([]storage.Character, error)
	ListNodes(ctx context.Context, campaignID uuid.UUID) ([]storage.KGNode, error)
	ListScenes(ctx context.Context, campaignID uuid.UUID) ([]storage.Scene, error)
	ListMaps(ctx context.Context, campaignID uuid.UUID) ([]storage.CampaignMap, error)
}

var _ VoiceCampaignStore = (*storage.Store)(nil)

// SetSpeechRegistry swaps the pluggable STT/TTS provider registry (ADR-0077).
// Called once at boot or in tests; nil is ignored.
func (s *VoiceServer) SetSpeechRegistry(r *speech.Registry) {
	if r != nil {
		s.speech = r
	}
}

// SetCampaignStore wires the Campaign/Agent/Character/KGNode reader used for
// Campaign Keyterms and Butler/Agent voice lookup. Called once at boot or in
// tests; [*storage.Store] is wired automatically by [NewVoiceServer].
func (s *VoiceServer) SetCampaignStore(cs VoiceCampaignStore) {
	s.campaigns = cs
}

func (s *VoiceServer) hasTTSProvider(provider string) bool {
	if s.newSynth != nil {
		return true
	}
	reg := s.speech
	if reg == nil {
		reg = speech.DefaultRegistry()
	}
	return reg.HasTTS(provider)
}

func (s *VoiceServer) buildSynthesizer(cfg speech.TTSConfig) (tts.Synthesizer, error) {
	if s.newSynth != nil {
		return s.newSynth(cfg.APIKey), nil
	}
	reg := s.speech
	if reg == nil {
		reg = speech.DefaultRegistry()
	}
	return reg.NewTTS(cfg)
}

func (s *VoiceServer) buildRecognizer(cfg speech.STTConfig) (stt.Recognizer, error) {
	reg := s.speech
	if reg == nil {
		reg = speech.DefaultRegistry()
	}
	return reg.NewSTT(cfg)
}

// TranscribeAudio transcribes a short browser-recorded dictation clip using the
// Tenant's resolved STT provider, optionally biased with Campaign Keyterms
// (ADR-0077). Works for both Tenant GMs and Campaign Guests; GM-private KG
// nodes and Agents linked to GM-private nodes are strictly excluded for guests.
func (s *VoiceServer) TranscribeAudio(
	ctx context.Context,
	req *connect.Request[managementv1.TranscribeAudioRequest],
) (*connect.Response[managementv1.TranscribeAudioResponse], error) {
	tenantID, err := s.tenant(ctx)
	if err != nil {
		return nil, err
	}

	rawAudio := req.Msg.GetAudio()
	if len(rawAudio) == 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("audio is required"))
	}
	if len(rawAudio) > maxTranscribeAudioBytes {
		return nil, connect.NewError(connect.CodeInvalidArgument,
			fmt.Errorf("audio exceeds maximum size of %d bytes", maxTranscribeAudioBytes))
	}

	pcm, err := decodeDictationPCM(rawAudio, req.Msg.GetFormat())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	frames, err := pcm16ToFrames(pcm)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	samples := len(pcm) / 2
	duration := time.Duration(samples) * time.Second / dictationSampleRate
	durationMs := int32(int64(samples) * 1000 / dictationSampleRate)

	guest, isGuest := auth.Guest(ctx)
	lang := sttterms.LanguageCode(req.Msg.GetLanguage())
	var terms []string

	if rawCampaignID := strings.TrimSpace(req.Msg.GetCampaignId()); rawCampaignID != "" {
		camp, cerr := s.resolveScopedCampaign(ctx, tenantID, rawCampaignID, isGuest, guest)
		if cerr != nil {
			return nil, cerr
		}
		if campLang := sttterms.LanguageCode(camp.Language); campLang != "" {
			lang = campLang
		}
		terms, cerr = s.collectCampaignKeyterms(ctx, camp, isGuest, guest)
		if cerr != nil {
			return nil, cerr
		}
	}

	meterCtx := ctx
	if isGuest {
		meterCtx = billing.AsGuest(ctx)
	}
	call, err := s.metering.Begin(meterCtx, tenantID, nil)
	if err != nil {
		if ce, ok := paidRefusal(err); ok {
			return nil, ce
		}
		return nil, internalErr(s.log, "TranscribeAudio: allowance check failed", err, "tenant_id", tenantID)
	}
	defer call.Close(ctx)

	provider, key, err := s.resolveSTTProviderAndKey(ctx, tenantID)
	if err != nil {
		return nil, err
	}

	rec, err := s.buildRecognizer(speech.STTConfig{
		Provider: provider,
		APIKey:   key,
		Language: lang,
		Terms:    terms,
		Logger:   s.log,
	})
	if err != nil {
		if errors.Is(err, speech.ErrUnknownProvider) {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("unsupported STT provider %q", provider))
		}
		return nil, internalErr(s.log, "TranscribeAudio: build recognizer failed", err, "provider", provider)
	}

	sttCtx, cancel := context.WithTimeout(ctx, transcribeTimeout)
	defer cancel()

	tr, err := rec.Transcribe(sttCtx, frames)
	if err != nil {
		if errors.Is(sttCtx.Err(), context.DeadlineExceeded) {
			return nil, connect.NewError(connect.CodeUnavailable, errors.New("transcription timed out"))
		}
		if errors.Is(ctx.Err(), context.Canceled) {
			return nil, connect.NewError(connect.CodeCanceled, ctx.Err())
		}
		s.log.Warn("TranscribeAudio: provider call failed", "provider", provider, "err", err)
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("speech transcription is unavailable"))
	}

	call.Recorder().STTAudioSeconds(observe.Provider(provider), duration)

	return connect.NewResponse(&managementv1.TranscribeAudioResponse{
		Text:       strings.TrimSpace(tr.Text),
		Language:   lang,
		Provider:   provider,
		DurationMs: durationMs,
	}), nil
}

// ReadAloud synthesizes prose text (up to 4000 runes, with basic Markdown
// stripped) into browser-playable WAV audio using a Campaign Agent/Butler voice
// or an explicit voice_id (ADR-0077).
func (s *VoiceServer) ReadAloud(
	ctx context.Context,
	req *connect.Request[managementv1.ReadAloudRequest],
) (*connect.Response[managementv1.ReadAloudResponse], error) {
	tenantID, err := s.tenant(ctx)
	if err != nil {
		return nil, err
	}

	rawText := req.Msg.GetText()
	if runes := utf8.RuneCountInString(rawText); runes > maxReadAloudRunes {
		return nil, connect.NewError(connect.CodeInvalidArgument,
			fmt.Errorf("text is too long: %d characters, at most %d", runes, maxReadAloudRunes))
	}
	cleaned := stripMarkdownForSpeech(rawText)
	if cleaned == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("text is required"))
	}

	guest, isGuest := auth.Guest(ctx)
	voice, cerr := s.resolveReadAloudVoice(ctx, tenantID, isGuest, guest, req.Msg)
	if cerr != nil {
		return nil, cerr
	}

	provider := strings.ToLower(strings.TrimSpace(voice.ProviderID))
	if provider == "" {
		provider = speech.DefaultTTSProvider
		voice.ProviderID = provider
	}
	if !s.hasTTSProvider(provider) {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("unsupported TTS provider %q", provider))
	}

	meterCtx := ctx
	if isGuest {
		meterCtx = billing.AsGuest(ctx)
	}
	call, err := s.metering.Begin(meterCtx, tenantID, nil)
	if err != nil {
		if ce, ok := paidRefusal(err); ok {
			return nil, ce
		}
		return nil, internalErr(s.log, "ReadAloud: allowance check failed", err, "tenant_id", tenantID)
	}
	defer call.Close(ctx)

	key, err := s.resolveComponentKey(ctx, tenantID, storage.ComponentTTS)
	if err != nil {
		return nil, err
	}

	synth, err := s.buildSynthesizer(speech.TTSConfig{
		Provider: provider,
		APIKey:   key,
	})
	if err != nil {
		if errors.Is(err, speech.ErrUnknownProvider) {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("unsupported TTS provider %q", provider))
		}
		return nil, internalErr(s.log, "ReadAloud: build synthesizer failed", err, "provider", provider)
	}

	synCtx, cancel := context.WithTimeout(ctx, readAloudTimeout)
	defer cancel()

	chunks := splitSpeechChunks(cleaned, readAloudChunkRunes)
	var (
		pcm        []byte
		sampleRate = 24000
		channels   = 1
		rateSet    bool
	)
	model := ttsModelLabel(provider, voice)

	for _, chunkText := range chunks {
		ch, err := synth.Synthesize(synCtx, tts.SynthesizeRequest{
			Sentence: chunkText,
			Voice:    voice,
		})
		if err != nil {
			if errors.Is(synCtx.Err(), context.DeadlineExceeded) {
				return nil, connect.NewError(connect.CodeUnavailable, errors.New("read aloud timed out"))
			}
			if errors.Is(ctx.Err(), context.Canceled) {
				return nil, connect.NewError(connect.CodeCanceled, ctx.Err())
			}
			s.log.Warn("ReadAloud: synthesis failed to start", "provider", provider, "err", err)
			return nil, connect.NewError(connect.CodeUnavailable, errors.New("read aloud is unavailable"))
		}
		// Meter every chunk accepted by the provider (billed on submission).
		call.Recorder().TTSCharacters(observe.Provider(provider), model, utf8.RuneCountInString(chunkText))

		for audioChunk := range ch {
			if audioChunk.Err != nil {
				s.log.Warn("ReadAloud: synthesis failed mid-stream", "provider", provider, "err", audioChunk.Err)
				return nil, connect.NewError(connect.CodeUnavailable, errors.New("read aloud is unavailable"))
			}
			if !rateSet && audioChunk.SampleRate > 0 {
				sampleRate = audioChunk.SampleRate
				channels = cmp.Or(audioChunk.Channels, 1)
				rateSet = true
			}
			if len(pcm)+len(audioChunk.PCM) > maxReadAloudPCMBytes {
				s.log.Warn("ReadAloud: synthesized PCM exceeded defensive memory cap",
					"provider", provider, "bytes", len(pcm)+len(audioChunk.PCM))
				return nil, connect.NewError(connect.CodeUnavailable, errors.New("read aloud output exceeded size limit"))
			}
			pcm = append(pcm, audioChunk.PCM...)
		}
		if err := synCtx.Err(); err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return nil, connect.NewError(connect.CodeUnavailable, errors.New("read aloud timed out"))
			}
			return nil, connect.NewError(connect.CodeCanceled, err)
		}
	}

	channels = cmp.Or(channels, 1)
	if sampleRate <= 0 {
		sampleRate = 24000
	}
	bytesPerSample := 2 * channels
	var durationMs int32
	if bytesPerSample > 0 && len(pcm) > 0 {
		totalSamples := int64(len(pcm) / bytesPerSample)
		durationMs = int32(totalSamples * 1000 / int64(sampleRate))
	}

	return connect.NewResponse(&managementv1.ReadAloudResponse{
		Audio:       encodeWAV(pcm, sampleRate, channels),
		ContentType: "audio/wav",
		Provider:    provider,
		DurationMs:  durationMs,
	}), nil
}

// resolveScopedCampaign parses rawCampaignID, enforces the Campaign Guest pin
// (a guest can ONLY access their own Campaign), verifies Tenant ownership via
// GetCampaignInTenant, and records the campaign_id audit target.
func (s *VoiceServer) resolveScopedCampaign(
	ctx context.Context,
	tenantID uuid.UUID,
	rawCampaignID string,
	isGuest bool,
	guest auth.GuestScope,
) (storage.Campaign, *connect.Error) {
	campID, err := uuid.Parse(rawCampaignID)
	if err != nil || campID == uuid.Nil {
		return storage.Campaign{}, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid campaign_id"))
	}
	if isGuest && campID != guest.CampaignID {
		return storage.Campaign{}, connect.NewError(connect.CodePermissionDenied, errors.New("campaign is outside guest workspace"))
	}
	if s.campaigns == nil {
		return storage.Campaign{}, connect.NewError(connect.CodeUnavailable, errors.New("campaign store is unavailable"))
	}
	camp, err := s.campaigns.GetCampaignInTenant(ctx, tenantID, campID)
	if errors.Is(err, storage.ErrNotFound) {
		return storage.Campaign{}, connect.NewError(connect.CodeNotFound, errors.New("campaign not found"))
	}
	if err != nil {
		return storage.Campaign{}, internalErr(s.log, "resolveScopedCampaign: load campaign failed", err, "campaign_id", campID)
	}
	auth.NoteAuditTarget(ctx, "campaign_id", campID.String())
	return camp, nil
}

// collectCampaignKeyterms loads Campaign Agents, Characters, Scenes, Maps, and
// KG Nodes and builds prioritized recognition keyterms via the shared
// [sttterms.Collect] builder.
//
// SECURITY INVARIANT (ADR-0077, ADR-0078): When isGuest is true:
//   - GM-private KG Nodes and Agents linked to GM-private KG Nodes are ALWAYS
//     excluded, and public KG Nodes / linked NPC Agents are included only when
//     the guest holds [auth.RightWikiRead].
//   - Campaign Scenes are GM-only prep (ADR-0072) and are NEVER loaded or
//     included for guests.
//   - Campaign Maps are included ONLY when the guest holds [auth.RightMapsRead]
//     and strictly exclude gm_private Maps.
func (s *VoiceServer) collectCampaignKeyterms(
	ctx context.Context,
	camp storage.Campaign,
	isGuest bool,
	guest auth.GuestScope,
) ([]string, *connect.Error) {
	agents, err := s.campaigns.ListAgents(ctx, camp.ID)
	if err != nil {
		return nil, internalErr(s.log, "collectCampaignKeyterms: list agents failed", err, "campaign_id", camp.ID)
	}
	chars, err := s.campaigns.ListCharacters(ctx, camp.ID)
	if err != nil {
		return nil, internalErr(s.log, "collectCampaignKeyterms: list characters failed", err, "campaign_id", camp.ID)
	}
	nodes, err := s.campaigns.ListNodes(ctx, camp.ID)
	if err != nil {
		return nil, internalErr(s.log, "collectCampaignKeyterms: list nodes failed", err, "campaign_id", camp.ID)
	}

	var sceneNames []string
	if !isGuest {
		scenes, sErr := s.campaigns.ListScenes(ctx, camp.ID)
		if sErr != nil {
			return nil, internalErr(s.log, "collectCampaignKeyterms: list scenes failed", sErr, "campaign_id", camp.ID)
		}
		sceneNames = make([]string, 0, len(scenes))
		for _, sc := range scenes {
			sceneNames = append(sceneNames, sc.Name)
		}
	}

	var mapEntries []sttterms.MapEntry
	canReadMaps := !isGuest || guest.Rights.Has(auth.RightMapsRead)
	if canReadMaps {
		maps, mErr := s.campaigns.ListMaps(ctx, camp.ID)
		if mErr != nil {
			return nil, internalErr(s.log, "collectCampaignKeyterms: list maps failed", mErr, "campaign_id", camp.ID)
		}
		mapEntries = make([]sttterms.MapEntry, 0, len(maps))
		for _, m := range maps {
			if isGuest && m.GMPrivate {
				continue
			}
			mapEntries = append(mapEntries, sttterms.MapEntry{
				Name:      m.Name,
				GMPrivate: m.GMPrivate,
			})
		}
	}

	// Guest Agent visibility is an ALLOWLIST (ADR-0077): GetCampaignRoster is
	// GM-only, so a Campaign Guest only learns about non-Butler Character NPCs
	// through public (!GMPrivate) KG Nodes when holding wiki.read. Any unlinked
	// Character NPC Agent, any Agent linked to a gm_private KG Node, or any
	// non-Butler Agent when the guest lacks wiki.read is strictly excluded.
	publicAgents := make(map[uuid.UUID]struct{})
	privateAgents := make(map[uuid.UUID]struct{})
	nodeEntries := make([]sttterms.NodeEntry, 0, len(nodes))
	canReadWiki := !isGuest || guest.Rights.Has(auth.RightWikiRead)
	for _, n := range nodes {
		if n.AgentID.Valid {
			if n.GMPrivate {
				privateAgents[n.AgentID.UUID] = struct{}{}
			} else {
				publicAgents[n.AgentID.UUID] = struct{}{}
			}
		}
		if canReadWiki {
			nodeEntries = append(nodeEntries, sttterms.NodeEntry{
				Name:      n.Name,
				GMPrivate: n.GMPrivate,
			})
		}
	}

	agentEntries := make([]sttterms.AgentEntry, 0, len(agents))
	for _, a := range agents {
		isButler := a.Role == storage.AgentRoleButler
		hiddenFromGuest := false
		if isGuest && !isButler {
			_, isPublic := publicAgents[a.ID]
			_, isPrivate := privateAgents[a.ID]
			hiddenFromGuest = !canReadWiki || !isPublic || isPrivate
		}
		agentEntries = append(agentEntries, sttterms.AgentEntry{
			Name:      a.Name,
			Aliases:   a.Aliases,
			IsButler:  isButler,
			GMPrivate: hiddenFromGuest,
		})
	}

	charEntries := make([]sttterms.CharacterEntry, 0, len(chars))
	for _, c := range chars {
		voice, vErr := storage.VoiceFromJSON(c.StandInVoice)
		charEntries = append(charEntries, sttterms.CharacterEntry{
			Name:         c.Name,
			Aliases:      c.Aliases,
			StandInReady: c.StandInAllowed() && vErr == nil && voice.VoiceID != "",
		})
	}

	return sttterms.Collect(sttterms.Input{
		Agents:         agentEntries,
		Characters:     charEntries,
		Nodes:          nodeEntries,
		Scenes:         sceneNames,
		Maps:           mapEntries,
		Language:       camp.Language,
		IncludePrivate: !isGuest,
	}), nil
}

// resolveSTTProviderAndKey resolves the Tenant's STT provider ID and decrypted
// API key using the same BYOK/Platform-Key hybrid policy as live voice
// sessions: ComponentSTT first, falling back to a saved ElevenLabs ComponentTTS
// row when no ComponentSTT row exists, else the Platform Key behind keyEnt.
func (s *VoiceServer) resolveSTTProviderAndKey(ctx context.Context, tenantID uuid.UUID) (provider string, key string, err error) {
	cfg, err := s.store.GetProviderConfigByComponent(ctx, tenantID, storage.ComponentSTT)
	switch {
	case err == nil:
		provider = cmp.Or(strings.ToLower(strings.TrimSpace(cfg.Provider)), speech.DefaultSTTProvider)
		if isSaved(cfg.CredentialsLast4) {
			key, err = s.resolveKey(ctx, tenantID, storage.ComponentSTT, &cfg)
			return provider, key, err
		}
		// Unsaved / "env" placeholder row for a non-ElevenLabs provider goes
		// straight to the gated Platform Key path for that provider.
		if provider != stteleven.ProviderID {
			key, err = s.resolveKey(ctx, tenantID, storage.ComponentSTT, &cfg)
			return provider, key, err
		}
		// Unsaved / "env" ElevenLabs STT row: fall through so a BYOK Tenant
		// with a saved ElevenLabs TTS key reuses it before consulting Platform Keys.
	case !errors.Is(err, storage.ErrNotFound):
		return "", "", internalErr(s.log, "resolveSTTProviderAndKey: store read failed", err, "component", storage.ComponentSTT)
	}

	// No saved ComponentSTT key: if the Tenant saved an ElevenLabs TTS key,
	// reuse it (ElevenLabs shares one key across STT and TTS, ADR-0004).
	ttsCfg, ttsErr := s.store.GetProviderConfigByComponent(ctx, tenantID, storage.ComponentTTS)
	if ttsErr == nil && strings.EqualFold(strings.TrimSpace(ttsCfg.Provider), stteleven.ProviderID) && isSaved(ttsCfg.CredentialsLast4) {
		key, err = s.resolveKey(ctx, tenantID, storage.ComponentSTT, &ttsCfg)
		return stteleven.ProviderID, key, err
	}
	if ttsErr != nil && !errors.Is(ttsErr, storage.ErrNotFound) {
		return "", "", internalErr(s.log, "resolveSTTProviderAndKey: tts fallback read failed", ttsErr)
	}

	// Platform Key / env fallback (gated behind s.keyEnt).
	key, err = s.resolveKey(ctx, tenantID, storage.ComponentSTT, nil)
	return speech.DefaultSTTProvider, key, err
}

// resolveReadAloudVoice determines which tts.Voice speaks a ReadAloud request,
// enforcing Campaign Scope and Campaign Guest visibility on any referenced
// Campaign or Agent.
func (s *VoiceServer) resolveReadAloudVoice(
	ctx context.Context,
	tenantID uuid.UUID,
	isGuest bool,
	guest auth.GuestScope,
	msg *managementv1.ReadAloudRequest,
) (tts.Voice, *connect.Error) {
	rawCamp := strings.TrimSpace(msg.GetCampaignId())
	rawAgent := strings.TrimSpace(msg.GetAgentId())
	explicitVoice := strings.TrimSpace(msg.GetVoiceId())
	explicitProvider := strings.ToLower(strings.TrimSpace(msg.GetProvider()))
	lang := sttterms.LanguageCode(msg.GetLanguage())

	var agentID uuid.UUID
	if rawAgent != "" {
		parsed, err := uuid.Parse(rawAgent)
		if err != nil || parsed == uuid.Nil {
			return tts.Voice{}, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid agent_id"))
		}
		agentID = parsed
		if rawCamp == "" {
			if isGuest {
				rawCamp = guest.CampaignID.String()
			} else {
				return tts.Voice{}, connect.NewError(connect.CodeInvalidArgument, errors.New("campaign_id is required when agent_id is set"))
			}
		}
	}

	var (
		camp    storage.Campaign
		hasCamp bool
	)
	if rawCamp != "" {
		c, cerr := s.resolveScopedCampaign(ctx, tenantID, rawCamp, isGuest, guest)
		if cerr != nil {
			return tts.Voice{}, cerr
		}
		camp = c
		hasCamp = true
		if campLang := sttterms.LanguageCode(camp.Language); campLang != "" && lang == "" {
			lang = campLang
		}
	}

	// 1. Explicit voice_id wins (Campaign Scope above was still verified).
	if explicitVoice != "" {
		v := browserVoice(explicitProvider, explicitVoice, lang, nil)
		return v, nil
	}

	// 2. Explicit agent_id in Campaign Scope.
	if agentID != uuid.Nil {
		ag, err := s.campaigns.GetAgent(ctx, agentID)
		if errors.Is(err, storage.ErrNotFound) || (err == nil && ag.CampaignID != camp.ID) {
			return tts.Voice{}, connect.NewError(connect.CodeNotFound, errors.New("agent not found"))
		}
		if err != nil {
			return tts.Voice{}, internalErr(s.log, "resolveReadAloudVoice: load agent failed", err, "agent_id", agentID)
		}
		if isGuest && ag.Role != storage.AgentRoleButler {
			// Allowlist (ADR-0077): a Campaign Guest may only reference a
			// non-Butler Agent when holding wiki.read AND the Agent is linked
			// to at least one public (!GMPrivate) KG Node and no gm_private Node.
			if !guest.Rights.Has(auth.RightWikiRead) {
				return tts.Voice{}, connect.NewError(connect.CodeNotFound, errors.New("agent not found"))
			}
			nodes, nErr := s.campaigns.ListNodes(ctx, camp.ID)
			if nErr != nil {
				return tts.Voice{}, internalErr(s.log, "resolveReadAloudVoice: check node visibility failed", nErr, "campaign_id", camp.ID)
			}
			var publicLinked, privateLinked bool
			for _, n := range nodes {
				if n.AgentID.Valid && n.AgentID.UUID == agentID {
					if n.GMPrivate {
						privateLinked = true
					} else {
						publicLinked = true
					}
				}
			}
			if !publicLinked || privateLinked {
				return tts.Voice{}, connect.NewError(connect.CodeNotFound, errors.New("agent not found"))
			}
		}
		auth.NoteAuditTarget(ctx, "agent_id", agentID.String())
		if v, ok := voiceFromAgentRow(ag, explicitProvider, lang); ok {
			return v, nil
		}
	}

	// 3. Campaign's Butler voice when campaign_id is set.
	if hasCamp {
		butler, err := s.campaigns.GetButler(ctx, camp.ID)
		if err == nil {
			if v, ok := voiceFromAgentRow(butler, explicitProvider, lang); ok {
				return v, nil
			}
		} else if !errors.Is(err, storage.ErrNotFound) {
			return tts.Voice{}, internalErr(s.log, "resolveReadAloudVoice: load butler failed", err, "campaign_id", camp.ID)
		}
	}

	// 4. Default voice fallback (ensures ReadAloud works even before a Butler
	// has a custom voice configured).
	return browserVoice(explicitProvider, defaultReadAloudVoiceID, cmp.Or(lang, "en"), nil), nil
}

func voiceFromAgentRow(ag storage.Agent, explicitProvider, lang string) (tts.Voice, bool) {
	v, err := storage.VoiceFromJSON(ag.Voice)
	if err != nil || strings.TrimSpace(v.VoiceID) == "" {
		return tts.Voice{}, false
	}
	provider := cmp.Or(explicitProvider, strings.ToLower(strings.TrimSpace(v.ProviderID)), speech.DefaultTTSProvider)
	return browserVoice(provider, v.VoiceID, cmp.Or(lang, v.Language), v.Settings), true
}

// browserVoice builds a tts.Voice tuned for browser WAV playback (24 kHz PCM
// instead of Discord's 48 kHz, halving payload size while preserving the
// voice's model and conversational settings).
func browserVoice(provider, voiceID, language string, existingSettings json.RawMessage) tts.Voice {
	provider = cmp.Or(strings.ToLower(strings.TrimSpace(provider)), speech.DefaultTTSProvider)
	v := tts.Voice{
		ProviderID: provider,
		VoiceID:    voiceID,
		Language:   language,
	}
	if provider != ttseleven.ProviderID {
		v.Settings = existingSettings
		return v
	}
	settings := ttseleven.DefaultSettings()
	if len(existingSettings) > 0 {
		_ = json.Unmarshal(existingSettings, &settings)
	}
	// Browser WAV playback uses 24 kHz PCM (half the bandwidth of 48 kHz Discord).
	settings.OutputFormat = ttseleven.DefaultOutputFormat
	if language != "" && settings.LanguageCode == "" {
		settings.LanguageCode = language
	}
	raw, err := json.Marshal(settings)
	if err == nil {
		v.Settings = raw
	}
	return v
}

func ttsModelLabel(provider string, voice tts.Voice) string {
	if provider == ttseleven.ProviderID {
		return ttseleven.ModelOf(voice)
	}
	return ""
}

// decodeDictationPCM validates raw dictation audio according to format
// ("pcm_s16le_16" default or "wav") and returns raw 16 kHz mono signed 16-bit
// little-endian PCM bytes.
func decodeDictationPCM(raw []byte, format string) ([]byte, error) {
	fmtNorm := strings.ToLower(strings.TrimSpace(format))
	switch fmtNorm {
	case "":
		if len(raw) >= 12 && string(raw[0:4]) == "RIFF" && string(raw[8:12]) == "WAVE" {
			return parseWAV16kMonoPCM16(raw)
		}
		return validateRawPCM16(raw)
	case stteleven.FileFormatPCMS16LE16:
		return validateRawPCM16(raw)
	case "wav", "audio/wav":
		return parseWAV16kMonoPCM16(raw)
	default:
		return nil, fmt.Errorf("unsupported audio format %q (expected %q or \"wav\")", format, stteleven.FileFormatPCMS16LE16)
	}
}

func validateRawPCM16(raw []byte) ([]byte, error) {
	if len(raw) == 0 {
		return nil, errors.New("audio payload is empty")
	}
	if len(raw)%2 != 0 {
		return nil, fmt.Errorf("pcm audio byte length %d must be even (16-bit samples)", len(raw))
	}
	return raw, nil
}

// parseWAV16kMonoPCM16 safely parses a RIFF/WAVE container, validates that it
// wraps 16 kHz mono 16-bit signed PCM, and returns the raw PCM data slice.
func parseWAV16kMonoPCM16(raw []byte) ([]byte, error) {
	if len(raw) < 44 {
		return nil, errors.New("invalid wav: header too short")
	}
	if string(raw[0:4]) != "RIFF" || string(raw[8:12]) != "WAVE" {
		return nil, errors.New("invalid wav: missing RIFF/WAVE header")
	}

	var (
		hasFmt  bool
		hasData bool
		pcm     []byte
	)
	offset := 12
	for offset+8 <= len(raw) {
		chunkID := string(raw[offset : offset+4])
		chunkSize := int(binary.LittleEndian.Uint32(raw[offset+4 : offset+8]))
		dataStart := offset + 8
		if chunkSize < 0 || chunkSize > len(raw)-dataStart {
			return nil, fmt.Errorf("invalid wav: chunk %q size %d exceeds payload", chunkID, chunkSize)
		}
		chunkData := raw[dataStart : dataStart+chunkSize]

		switch chunkID {
		case "fmt ":
			if chunkSize < 16 {
				return nil, errors.New("invalid wav: fmt chunk too short")
			}
			audioFormat := binary.LittleEndian.Uint16(chunkData[0:2])
			channels := binary.LittleEndian.Uint16(chunkData[2:4])
			sampleRate := binary.LittleEndian.Uint32(chunkData[4:8])
			bitsPerSample := binary.LittleEndian.Uint16(chunkData[14:16])
			if audioFormat != 1 {
				return nil, fmt.Errorf("unsupported wav audio format %d (expected PCM=1)", audioFormat)
			}
			if channels != 1 {
				return nil, fmt.Errorf("unsupported wav channel count %d (expected mono=1)", channels)
			}
			if sampleRate != dictationSampleRate {
				return nil, fmt.Errorf("unsupported wav sample rate %d Hz (expected %d Hz)", sampleRate, dictationSampleRate)
			}
			if bitsPerSample != 16 {
				return nil, fmt.Errorf("unsupported wav bit depth %d (expected 16-bit)", bitsPerSample)
			}
			hasFmt = true
		case "data":
			pcm = chunkData
			hasData = true
		}

		// RIFF chunks are word-aligned (pad byte when size is odd).
		advance := chunkSize
		if advance%2 == 1 {
			advance++
		}
		if advance > len(raw)-dataStart {
			break
		}
		offset = dataStart + advance
	}

	if !hasFmt {
		return nil, errors.New("invalid wav: missing fmt chunk")
	}
	if !hasData || len(pcm) == 0 {
		return nil, errors.New("invalid wav: empty or missing data chunk")
	}
	if len(pcm)%2 != 0 {
		return nil, errors.New("invalid wav: odd PCM byte length")
	}
	return pcm, nil
}

// pcm16ToFrames slices raw 16 kHz mono signed 16-bit LE PCM bytes into 32 ms
// [audio.Frame]s (512 samples / 1024 bytes each), zero-padding any trailing
// partial frame so the final syllable is never clipped.
func pcm16ToFrames(pcm []byte) ([]audio.Frame, error) {
	const frameBytes = dictationFrameSamples * 2
	nFrames := (len(pcm) + frameBytes - 1) / frameBytes
	frames := make([]audio.Frame, 0, nFrames)
	for off := 0; off < len(pcm); off += frameBytes {
		end := off + frameBytes
		var chunk []byte
		if end <= len(pcm) {
			chunk = pcm[off:end]
		} else {
			chunk = make([]byte, frameBytes)
			copy(chunk, pcm[off:])
		}
		f, err := audio.FromPCM16LE(chunk, dictationSampleRate, dictationFrameMs)
		if err != nil {
			return nil, err
		}
		frames = append(frames, f)
	}
	return frames, nil
}

var (
	mdCodeFenceRe  = regexp.MustCompile("(?s)```.*?```")
	mdInlineCodeRe = regexp.MustCompile("`([^`]*)`")
	mdImageRe      = regexp.MustCompile(`!\[([^\]]*)\]\([^)]*\)`)
	mdLinkRe       = regexp.MustCompile(`\[([^\]]+)\]\([^)]*\)`)
	mdHeadingRe    = regexp.MustCompile(`(?m)^\s{0,3}#{1,6}\s+`)
	mdBlockquoteRe = regexp.MustCompile(`(?m)^\s{0,3}>\s?`)
	mdBulletRe     = regexp.MustCompile(`(?m)^\s*[-*+]\s+`)
	mdOrderedRe    = regexp.MustCompile(`(?m)^\s*\d+\.\s+`)
	mdRuleRe       = regexp.MustCompile(`(?m)^\s*(?:[-*_]\s*){3,}$`)
	mdBoldStarRe   = regexp.MustCompile(`\*\*([^*]+)\*\*`)
	mdBoldUnderRe  = regexp.MustCompile(`__([^_]+)__`)
	mdStrikeRe     = regexp.MustCompile(`~~([^~]+)~~`)
	mdItalicStarRe = regexp.MustCompile(`\*([^*\n]+)\*`)
	mdItalicUndRe  = regexp.MustCompile(`(^|[^\p{L}\p{N}])_([^_\n]+)_([^\p{L}\p{N}]|$)`)
	mdBlankLinesRe = regexp.MustCompile(`\n{2,}`)
	mdSpacesRe     = regexp.MustCompile(`[ \t]{2,}`)
)

// stripMarkdownForSpeech removes common Markdown formatting so prose sounds
// natural when spoken aloud by TTS (ADR-0077).
func stripMarkdownForSpeech(in string) string {
	s := strings.ReplaceAll(in, "\r\n", "\n")
	s = mdCodeFenceRe.ReplaceAllString(s, " ")
	s = mdImageRe.ReplaceAllString(s, "$1")
	s = mdLinkRe.ReplaceAllString(s, "$1")
	s = mdInlineCodeRe.ReplaceAllString(s, "$1")
	s = mdRuleRe.ReplaceAllString(s, "\n")
	s = mdHeadingRe.ReplaceAllString(s, "")
	s = mdBlockquoteRe.ReplaceAllString(s, "")
	s = mdBulletRe.ReplaceAllString(s, "")
	s = mdOrderedRe.ReplaceAllString(s, "")
	s = mdBoldStarRe.ReplaceAllString(s, "$1")
	s = mdBoldUnderRe.ReplaceAllString(s, "$1")
	s = mdStrikeRe.ReplaceAllString(s, "$1")
	s = mdItalicStarRe.ReplaceAllString(s, "$1")
	s = mdItalicUndRe.ReplaceAllString(s, "$1$2$3")
	s = mdBlankLinesRe.ReplaceAllString(s, "\n")

	lines := strings.Split(s, "\n")
	var out []string
	for _, line := range lines {
		line = strings.TrimSpace(mdSpacesRe.ReplaceAllString(line, " "))
		if line != "" {
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n")
}

// splitSpeechChunks splits cleaned text into chunks of at most maxRunes runes,
// preferring newline, sentence-ending punctuation, and whitespace boundaries so
// spoken cadence stays natural across chunk boundaries.
func splitSpeechChunks(text string, maxRunes int) []string {
	if maxRunes <= 0 || utf8.RuneCountInString(text) <= maxRunes {
		return []string{text}
	}
	runes := []rune(text)
	var chunks []string
	for len(runes) > 0 {
		if len(runes) <= maxRunes {
			if part := strings.TrimSpace(string(runes)); part != "" {
				chunks = append(chunks, part)
			}
			break
		}
		cut := chooseSpeechSplit(runes[:maxRunes])
		if part := strings.TrimSpace(string(runes[:cut])); part != "" {
			chunks = append(chunks, part)
		}
		runes = runes[cut:]
		for len(runes) > 0 && unicode.IsSpace(runes[0]) {
			runes = runes[1:]
		}
	}
	return chunks
}

func chooseSpeechSplit(window []rune) int {
	minCut := len(window) / 3
	// 1. Prefer a paragraph / line break in the back two-thirds.
	for i := len(window) - 1; i >= minCut; i-- {
		if window[i] == '\n' {
			return i + 1
		}
	}
	// 2. Prefer sentence-ending punctuation followed by whitespace (or end).
	for i := len(window) - 1; i >= minCut; i-- {
		switch window[i] {
		case '.', '!', '?', ';':
			if i+1 == len(window) || unicode.IsSpace(window[i+1]) {
				return i + 1
			}
		}
	}
	// 3. Fall back to the last whitespace boundary.
	for i := len(window) - 1; i >= minCut; i-- {
		if unicode.IsSpace(window[i]) {
			return i + 1
		}
	}
	return len(window)
}
