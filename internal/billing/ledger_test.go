package billing

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/observe"
	"github.com/MrWong99/Glyphoxa/internal/spend"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// fixedNow pins the ledger's clock so day bucketing is deterministic.
func fixedNow(t time.Time) func() time.Time { return func() time.Time { return t } }

func TestLedgerAccumulatesAndBuckets(t *testing.T) {
	tenant := uuid.New()
	at := time.Date(2026, 7, 17, 21, 30, 0, 0, time.UTC)
	l := NewLedger(tenant, fixedNow(at))

	// Two LLM calls on the same (provider, model) fold into ONE bucket; a second
	// model and the TTS/STT components get buckets of their own.
	l.LLMTokens(observe.ProviderGroq, "openai/gpt-oss-120b", 1000, 500)
	l.LLMTokens(observe.ProviderGroq, "openai/gpt-oss-120b", 200, 100)
	l.LLMTokens(observe.ProviderGroq, "qwen/qwen3-32b", 10, 10)
	l.TTSCharacters(observe.ProviderElevenLabs, "eleven_v4_turbo", 400)
	l.STTAudioSeconds(observe.ProviderElevenLabs, 90*time.Second)

	var got []storage.UsageRow
	err := l.Flush(context.Background(), func(_ context.Context, rows []storage.UsageRow) error {
		got = rows
		return nil
	})
	if err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if len(got) != 4 {
		t.Fatalf("rows = %d, want 4 buckets", len(got))
	}

	byKey := map[string]storage.UsageRow{}
	for _, r := range got {
		if r.TenantID != tenant {
			t.Errorf("row tenant = %s, want %s", r.TenantID, tenant)
		}
		wantDay := time.Date(2026, 7, 17, 0, 0, 0, 0, time.UTC)
		if !r.Day.Equal(wantDay) {
			t.Errorf("row day = %v, want %v", r.Day, wantDay)
		}
		byKey[string(r.Component)+"/"+r.Provider+"/"+r.Model] = r
	}

	llm := byKey["llm/groq/openai/gpt-oss-120b"]
	if llm.LLMInputTokens != 1200 || llm.LLMOutputTokens != 600 {
		t.Errorf("llm tokens = %d/%d, want 1200/600", llm.LLMInputTokens, llm.LLMOutputTokens)
	}
	wantUSD := spend.EstimateLLMUSD(observe.ProviderGroq, "openai/gpt-oss-120b", 1000, 500) +
		spend.EstimateLLMUSD(observe.ProviderGroq, "openai/gpt-oss-120b", 200, 100)
	if diff := llm.EstimatedUSD - wantUSD; diff > 1e-12 || diff < -1e-12 {
		t.Errorf("llm estimated USD = %v, want %v", llm.EstimatedUSD, wantUSD)
	}

	// TTS rows carry the synthesis model (#702) and are priced at its rate.
	tts := byKey["tts/elevenlabs/eleven_v4_turbo"]
	if tts.TTSCharacters != 400 {
		t.Errorf("tts chars = %d, want 400", tts.TTSCharacters)
	}
	if want := spend.EstimateTTSUSD(observe.ProviderElevenLabs, "eleven_v4_turbo", 400); tts.EstimatedUSD != want {
		t.Errorf("tts estimated USD = %v, want the eleven_v4_turbo rate %v", tts.EstimatedUSD, want)
	}
	stt := byKey["stt/elevenlabs/"]
	if stt.STTAudioSeconds != 90 {
		t.Errorf("stt seconds = %v, want 90", stt.STTAudioSeconds)
	}
	if stt.EstimatedUSD <= 0 || tts.EstimatedUSD <= 0 {
		t.Errorf("estimates must be positive: tts=%v stt=%v", tts.EstimatedUSD, stt.EstimatedUSD)
	}
}

func TestLedgerFlushDrainsBuffer(t *testing.T) {
	l := NewLedger(uuid.New(), fixedNow(time.Date(2026, 7, 17, 12, 0, 0, 0, time.UTC)))
	l.TTSCharacters(observe.ProviderElevenLabs, "eleven_v4_turbo", 100)

	calls := 0
	flush := func(_ context.Context, rows []storage.UsageRow) error {
		calls++
		return nil
	}
	if err := l.Flush(context.Background(), flush); err != nil {
		t.Fatalf("first Flush: %v", err)
	}
	// Empty buffer: no second call.
	if err := l.Flush(context.Background(), flush); err != nil {
		t.Fatalf("second Flush: %v", err)
	}
	if calls != 1 {
		t.Fatalf("flush calls = %d, want 1 (empty buffer must not flush)", calls)
	}
}

func TestLedgerFlushErrorRetainsRows(t *testing.T) {
	l := NewLedger(uuid.New(), fixedNow(time.Date(2026, 7, 17, 12, 0, 0, 0, time.UTC)))
	l.TTSCharacters(observe.ProviderElevenLabs, "eleven_v4_turbo", 100)

	boom := errors.New("db down")
	if err := l.Flush(context.Background(), func(context.Context, []storage.UsageRow) error { return boom }); !errors.Is(err, boom) {
		t.Fatalf("Flush err = %v, want %v", err, boom)
	}

	// More usage lands after the failed flush; the retry must carry BOTH the
	// merged-back snapshot and the new usage.
	l.TTSCharacters(observe.ProviderElevenLabs, "eleven_v4_turbo", 50)

	var got []storage.UsageRow
	if err := l.Flush(context.Background(), func(_ context.Context, rows []storage.UsageRow) error {
		got = rows
		return nil
	}); err != nil {
		t.Fatalf("retry Flush: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("rows = %d, want 1", len(got))
	}
	if got[0].TTSCharacters != 150 {
		t.Fatalf("tts chars after retry = %d, want 150 (100 merged back + 50 new)", got[0].TTSCharacters)
	}
}

// TestLedgerSoundGeneration pins the #312 attribution row: sound generation
// lands under the tts Component (the key it rode, ADR-0004 amendment) with the
// SFX/Music model id as the discriminator, the vendor's character-cost as the
// quantity, and the ADR-0046 sound price map's duration estimate.
func TestLedgerSoundGeneration(t *testing.T) {
	tenant := uuid.New()
	at := time.Date(2026, 8, 18, 12, 0, 0, 0, time.UTC)
	l := NewLedger(tenant, fixedNow(at))

	l.SoundGeneration(observe.ProviderElevenLabs, "eleven_text_to_sound_v2", 30*time.Second, 100)
	l.SoundGeneration(observe.ProviderElevenLabs, "music_v1", time.Minute, 0)

	var rows []storage.UsageRow
	if err := l.Flush(context.Background(), func(_ context.Context, r []storage.UsageRow) error {
		rows = r
		return nil
	}); err != nil {
		t.Fatalf("flush: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want 2 (one per model id)", len(rows))
	}
	byModel := map[string]storage.UsageRow{}
	for _, r := range rows {
		if r.Component != storage.ComponentTTS {
			t.Errorf("component = %s, want tts (the key it rode)", r.Component)
		}
		if r.Provider != string(observe.ProviderElevenLabs) {
			t.Errorf("provider = %s, want elevenlabs", r.Provider)
		}
		byModel[r.Model] = r
	}
	sfx, ok := byModel["eleven_text_to_sound_v2"]
	if !ok {
		t.Fatalf("no SFX row: %+v", rows)
	}
	if sfx.TTSCharacters != 100 {
		t.Errorf("SFX quantity = %d, want the vendor-reported 100 credits", sfx.TTSCharacters)
	}
	if want := spend.EstimateSoundUSD(observe.ProviderElevenLabs, "eleven_text_to_sound_v2", 30*time.Second); sfx.EstimatedUSD != want {
		t.Errorf("SFX estimate = %v, want %v", sfx.EstimatedUSD, want)
	}
	music, ok := byModel["music_v1"]
	if !ok {
		t.Fatalf("no Music row: %+v", rows)
	}
	if want := spend.EstimateSoundUSD(observe.ProviderElevenLabs, "music_v1", time.Minute); music.EstimatedUSD != want {
		t.Errorf("Music estimate = %v, want %v", music.EstimatedUSD, want)
	}
}

// TestFlushMergesBackAFailureThatProvablyDidNotCommit: an ordinary flush error
// means the rows were not written, so they stay buffered and the next flush
// sends them: nothing is lost.
func TestFlushMergesBackAFailureThatProvablyDidNotCommit(t *testing.T) {
	l := NewLedger(uuid.New(), nil)
	l.TTSCharacters(observe.ProviderElevenLabs, "eleven_v4_turbo", 100)

	if err := l.Flush(context.Background(), func(context.Context, []storage.UsageRow) error {
		return errors.New("connection refused")
	}); err == nil {
		t.Fatal("want the flush error")
	}

	var sent int64
	if err := l.Flush(context.Background(), func(_ context.Context, rows []storage.UsageRow) error {
		for _, r := range rows {
			sent += r.TTSCharacters
		}
		return nil
	}); err != nil {
		t.Fatalf("retry flush: %v", err)
	}
	if sent != 100 {
		t.Errorf("retried characters = %d, want 100 (a failed batch is retried)", sent)
	}
}

// TestFlushDropsABatchWhoseCommitOutcomeIsUnknown: the write is additive, so a
// batch whose COMMIT may have landed must never be sent again. A periodic flush
// that timed out mid-commit and retried would otherwise count the same usage
// twice against the Tenant's allowance.
func TestFlushDropsABatchWhoseCommitOutcomeIsUnknown(t *testing.T) {
	l := NewLedger(uuid.New(), nil)
	l.TTSCharacters(observe.ProviderElevenLabs, "eleven_v4_turbo", 100)

	err := l.Flush(context.Background(), func(context.Context, []storage.UsageRow) error {
		return fmt.Errorf("storage: commit tx: %w: %w", storage.ErrCommitOutcomeUnknown, context.DeadlineExceeded)
	})
	if !errors.Is(err, storage.ErrCommitOutcomeUnknown) {
		t.Fatalf("err = %v, want it to wrap ErrCommitOutcomeUnknown", err)
	}
	if !strings.Contains(err.Error(), "tts chars 100") {
		t.Errorf("err = %q, want the dropped amounts in it for the operator's log", err)
	}

	l.TTSCharacters(observe.ProviderElevenLabs, "eleven_v4_turbo", 7) // usage after the ambiguous flush
	var sent int64
	if err := l.Flush(context.Background(), func(_ context.Context, rows []storage.UsageRow) error {
		for _, r := range rows {
			sent += r.TTSCharacters
		}
		return nil
	}); err != nil {
		t.Fatalf("next flush: %v", err)
	}
	if sent != 7 {
		t.Errorf("next flush sent %d characters, want 7 (the possibly-committed 100 must not be re-sent)", sent)
	}
}

// TestLedger_WebSearchRowUnderLLMComponent pins how a Butler web search lands in
// the Usage Ledger (ADR-0071, ADR-0046 amendment): two rows under component llm,
// provider anthropic. The model row carries the sub-request's tokens; the
// "web_search" row carries the search COUNT in llm_output_tokens, priced at the
// unit fee, with no input tokens.
func TestLedger_WebSearchRowUnderLLMComponent(t *testing.T) {
	tenant := uuid.New()
	l := NewLedger(tenant, fixedNow(time.Date(2026, 12, 10, 20, 0, 0, 0, time.UTC)))

	// Three searches in one session: tokens under the model, the fee under web_search.
	for range 3 {
		l.LLMTokens(observe.ProviderAnthropic, "claude-haiku-5-5", 15_000, 200)
		l.LLMTokens(observe.ProviderAnthropic, spend.WebSearchModel, 0, 1)
	}

	var got []storage.UsageRow
	if err := l.Flush(context.Background(), func(_ context.Context, rows []storage.UsageRow) error {
		got = rows
		return nil
	}); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("rows = %d, want 2 (model tokens + search fee)", len(got))
	}
	byModel := map[string]storage.UsageRow{}
	for _, r := range got {
		if r.Component != storage.ComponentLLM || r.Provider != string(observe.ProviderAnthropic) {
			t.Errorf("row %q is under %s/%s, want llm/anthropic", r.Model, r.Component, r.Provider)
		}
		byModel[r.Model] = r
	}

	fee := byModel["web_search"]
	if fee.LLMInputTokens != 0 || fee.LLMOutputTokens != 3 {
		t.Errorf("web_search row tokens = %d/%d, want 0 in and the search count 3 out", fee.LLMInputTokens, fee.LLMOutputTokens)
	}
	if diff := fee.EstimatedUSD - 0.03; diff > 1e-9 || diff < -1e-9 {
		t.Errorf("web_search row = $%v, want $0.03 for three searches", fee.EstimatedUSD)
	}

	tokens := byModel["claude-haiku-5-5"]
	if tokens.LLMInputTokens != 45_000 || tokens.LLMOutputTokens != 600 {
		t.Errorf("model row tokens = %d/%d, want 45000/600", tokens.LLMInputTokens, tokens.LLMOutputTokens)
	}
	if want := 3 * (0.0015 + 0.0001); tokens.EstimatedUSD-want > 1e-9 || want-tokens.EstimatedUSD > 1e-9 {
		t.Errorf("model row = $%v, want $%v", tokens.EstimatedUSD, want)
	}
}
