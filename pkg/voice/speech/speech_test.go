package speech_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/MrWong99/Glyphoxa/pkg/voice/audio"
	"github.com/MrWong99/Glyphoxa/pkg/voice/speech"
	"github.com/MrWong99/Glyphoxa/pkg/voice/stt"
	"github.com/MrWong99/Glyphoxa/pkg/voice/tts"
)

type stubRecognizer struct{ cfg speech.STTConfig }

func (s *stubRecognizer) Transcribe(context.Context, []audio.Frame) (stt.Transcript, error) {
	return stt.Transcript{Text: s.cfg.Provider}, nil
}

type stubSynthesizer struct{ cfg speech.TTSConfig }

func (s *stubSynthesizer) Synthesize(context.Context, tts.SynthesizeRequest) (<-chan tts.AudioChunk, error) {
	ch := make(chan tts.AudioChunk)
	close(ch)
	return ch, nil
}

func (s *stubSynthesizer) AudioMarkupPrompt(tts.Voice) string { return "" }

func TestDefaultRegistry_BuiltInElevenLabs(t *testing.T) {
	t.Parallel()
	reg := speech.DefaultRegistry()

	if got := reg.STTProviders(); !slices.Equal(got, []string{"elevenlabs"}) {
		t.Fatalf("STTProviders = %v, want [elevenlabs]", got)
	}
	if got := reg.TTSProviders(); !slices.Equal(got, []string{"elevenlabs"}) {
		t.Fatalf("TTSProviders = %v, want [elevenlabs]", got)
	}

	// Empty provider resolves to default ("elevenlabs").
	rec, err := reg.NewSTT(speech.STTConfig{APIKey: "test-key", Language: "de", Terms: []string{"Flo"}})
	if err != nil || rec == nil {
		t.Fatalf("NewSTT default = (%v, %v), want non-nil recognizer", rec, err)
	}
	synth, err := reg.NewTTS(speech.TTSConfig{APIKey: "test-key"})
	if err != nil || synth == nil {
		t.Fatalf("NewTTS default = (%v, %v), want non-nil synthesizer", synth, err)
	}
}

func TestRegistry_CustomProvidersAndUnknownErrors(t *testing.T) {
	t.Parallel()
	reg := speech.DefaultRegistry()

	var gotSTT speech.STTConfig
	reg.RegisterSTT("groq", func(cfg speech.STTConfig) (stt.Recognizer, error) {
		gotSTT = cfg
		return &stubRecognizer{cfg: cfg}, nil
	})
	var gotTTS speech.TTSConfig
	reg.RegisterTTS("VoiceStudio", func(cfg speech.TTSConfig) (tts.Synthesizer, error) {
		gotTTS = cfg
		return &stubSynthesizer{cfg: cfg}, nil
	})

	if got := reg.STTProviders(); !slices.Equal(got, []string{"elevenlabs", "groq"}) {
		t.Fatalf("STTProviders = %v, want [elevenlabs groq]", got)
	}
	if got := reg.TTSProviders(); !slices.Equal(got, []string{"elevenlabs", "voicestudio"}) {
		t.Fatalf("TTSProviders = %v, want [elevenlabs voicestudio]", got)
	}

	rec, err := reg.NewSTT(speech.STTConfig{
		Provider: " GROQ ",
		APIKey:   "gsk_test",
		BaseURL:  "https://api.groq.com/openai/v1",
		Model:    "whisper-large-v3-turbo",
		Language: "en",
		Terms:    []string{"Bart"},
	})
	if err != nil {
		t.Fatalf("NewSTT(groq): %v", err)
	}
	tr, err := rec.Transcribe(t.Context(), nil)
	if err != nil || tr.Text != "groq" {
		t.Fatalf("Transcribe = (%+v, %v), want text=groq", tr, err)
	}
	if gotSTT.Provider != "groq" || gotSTT.Model != "whisper-large-v3-turbo" || gotSTT.BaseURL != "https://api.groq.com/openai/v1" {
		t.Fatalf("captured STTConfig = %+v", gotSTT)
	}

	synth, err := reg.NewTTS(speech.TTSConfig{
		Provider: "voicestudio",
		BaseURL:  "http://voice-studio.local:8080",
		Model:    "xtts-v2",
	})
	if err != nil || synth == nil {
		t.Fatalf("NewTTS(voicestudio) = (%v, %v)", synth, err)
	}
	if gotTTS.Provider != "voicestudio" || gotTTS.BaseURL != "http://voice-studio.local:8080" || gotTTS.Model != "xtts-v2" {
		t.Fatalf("captured TTSConfig = %+v", gotTTS)
	}

	if _, err := reg.NewSTT(speech.STTConfig{Provider: "missing"}); !errors.Is(err, speech.ErrUnknownProvider) {
		t.Fatalf("unknown STT err = %v, want ErrUnknownProvider", err)
	}
	if _, err := reg.NewTTS(speech.TTSConfig{Provider: "missing"}); !errors.Is(err, speech.ErrUnknownProvider) {
		t.Fatalf("unknown TTS err = %v, want ErrUnknownProvider", err)
	}
}
