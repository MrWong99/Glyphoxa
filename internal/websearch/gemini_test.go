package websearch

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/observe"
	"github.com/MrWong99/Glyphoxa/internal/recap"
	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/spend"
)

func TestGeminiProvider_RequestShapeAndGroundedAnswer(t *testing.T) {
	var gotPath, gotKey, gotCT string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotKey = r.Header.Get("x-goog-api-key")
		gotCT = r.Header.Get("Content-Type")
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)

		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"id": "int_123",
			"status": "completed",
			"steps": [
				{
					"type": "google_search_call",
					"arguments": {"queries": ["D&D 5e grappling rules"]}
				},
				{
					"type": "model_output",
					"content": [
						{
							"type": "text",
							"text": "In D&D 5e, grappling uses an Athletics check contested by Athletics or Acrobatics.",
							"annotations": [
								{
									"type": "url_citation",
									"url": "https://www.dndbeyond.com/sources/basic-rules/combat",
									"title": "D&D Beyond"
								},
								{
									"type": "url_citation",
									"url": "https://www.dndbeyond.com/sources/basic-rules/combat",
									"title": "D&D Beyond Duplicate"
								},
								{
									"type": "url_citation",
									"url": "https://roll20.net/compendium/dnd5e/Combat",
									"title": "Roll20"
								}
							]
						}
					]
				}
			],
			"usage": {
				"total_input_tokens": 1200,
				"total_output_tokens": 40,
				"total_thought_tokens": 15,
				"grounding_tool_count": [
					{"type": "google_search", "count": 1}
				]
			}
		}`)
	}))
	defer srv.Close()

	p := NewGemini(WithGeminiBaseURL(srv.URL))
	if p.Name() != observe.ProviderGemini {
		t.Fatalf("Name() = %q, want gemini", p.Name())
	}

	resp, err := p.Search(context.Background(), "test-gemini-key", Request{Query: "grappling rules 5e"})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if gotPath != "/v1/interactions" {
		t.Errorf("path = %q, want /v1/interactions", gotPath)
	}
	if gotKey != "test-gemini-key" {
		t.Errorf("x-goog-api-key = %q", gotKey)
	}
	if !strings.HasPrefix(gotCT, "application/json") {
		t.Errorf("Content-Type = %q", gotCT)
	}
	if gotBody["model"] != GeminiWebSearchModel {
		t.Errorf("model = %v, want %q", gotBody["model"], GeminiWebSearchModel)
	}
	if gotBody["store"] != false {
		t.Errorf("store = %v, want false", gotBody["store"])
	}
	tools, _ := gotBody["tools"].([]any)
	if len(tools) != 1 {
		t.Fatalf("tools = %v, want 1 google_search tool", gotBody["tools"])
	}
	if resp.Status != StatusAnswer || resp.Unverified {
		t.Fatalf("status=%v unverified=%v, want grounded StatusAnswer", resp.Status, resp.Unverified)
	}
	if !strings.Contains(resp.Answer, "Athletics") {
		t.Errorf("Answer = %q", resp.Answer)
	}
	if len(resp.Results) != 2 {
		t.Fatalf("Results = %+v, want 2 deduped sources", resp.Results)
	}
	if resp.Results[0].Title != "D&D Beyond" || resp.Results[1].Title != "Roll20" {
		t.Errorf("Results = %+v", resp.Results)
	}
	if resp.Usage.Searches != 1 || resp.Usage.LLMModel != GeminiWebSearchModel || resp.Usage.InputTokens != 1200 || resp.Usage.OutputTokens != 55 {
		t.Errorf("Usage = %+v, want searches=1 model=%s in=1200 out=55", resp.Usage, GeminiWebSearchModel)
	}
}

func TestGeminiProvider_RefusesEmptyKey(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "should-never-be-read")
	p := NewGemini()
	_, err := p.Search(context.Background(), "   ", Request{Query: "test"})
	if !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("err = %v, want ErrNotConfigured", err)
	}
}

func TestGeminiProvider_UnverifiedWhenNoSearchRan(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"status": "completed",
			"steps": [
				{
					"type": "model_output",
					"content": [{"type": "text", "text": "Water freezes at 0 degrees Celsius."}]
				}
			],
			"usage": {"total_input_tokens": 50, "total_output_tokens": 12}
		}`)
	}))
	defer srv.Close()

	resp, err := NewGemini(WithGeminiBaseURL(srv.URL)).Search(context.Background(), "k", Request{Query: "freezing point"})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if resp.Status != StatusAnswer || !resp.Unverified || resp.Usage.Searches != 0 {
		t.Errorf("got status=%v unverified=%v searches=%d, want unverified answer with 0 searches", resp.Status, resp.Unverified, resp.Usage.Searches)
	}
}

func TestGeminiProvider_ErrorClassification(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   error
	}{
		{"401 unauthorized", http.StatusUnauthorized, `{"error":{"message":"invalid key"}}`, ErrUnauthorized},
		{"403 forbidden", http.StatusForbidden, `{"error":{"message":"forbidden"}}`, ErrUnauthorized},
		{"400 grounding disabled", http.StatusBadRequest, `{"error":{"message":"google_search grounding is disabled"}}`, ErrNotEnabled},
		{"200 corrupt JSON billed", http.StatusOK, `{not-json`, ErrBilledResponseUnreadable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()

			_, err := NewGemini(WithGeminiBaseURL(srv.URL)).Search(context.Background(), "k", Request{Query: "test"})
			if !errors.Is(err, tc.want) {
				t.Errorf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestService_NewMulti_PrefersFirstAvailableBackend(t *testing.T) {
	geminiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"status": "completed",
			"steps": [
				{"type": "google_search_call", "arguments": {"queries": ["halberd weight"]}},
				{"type": "model_output", "content": [{"type": "text", "text": "A halberd weighs about six pounds.", "annotations": [{"type": "url_citation", "url": "https://example.org/halberd", "title": "Arms"}]}]}
			],
			"usage": {"total_input_tokens": 100, "total_output_tokens": 20, "grounding_tool_count": [{"type": "google_search", "count": 1}]}
		}`)
	}))
	defer geminiSrv.Close()

	anthropicFake := &fakeProvider{resp: Response{Status: StatusAnswer, Answer: "from anthropic", Usage: Usage{Searches: 1}}}

	// Gemini has a key -> Gemini wins and meters under ProviderGemini.
	svc := NewMulti(nil,
		BackendEntry{Provider: NewGemini(WithGeminiBaseURL(geminiSrv.URL)), Keys: func(context.Context, uuid.UUID) (string, error) { return "g-key", nil }},
		BackendEntry{Provider: anthropicFake, Keys: func(context.Context, uuid.UUID) (string, error) { return "a-key", nil }},
	)
	if !svc.Available(context.Background(), uuid.New()) {
		t.Fatal("Available = false, want true")
	}

	rec := &recorder{}
	ctx := session.NewContext(context.Background(), session.Identity{SessionID: uuid.New(), TenantID: uuid.New()})
	ctx = recap.WithMetering(ctx, recap.Metering{Rec: rec})
	got, err := svc.SearchWeb(ctx, "halberd weight")
	if err != nil {
		t.Fatalf("SearchWeb: %v", err)
	}
	if !strings.Contains(got.Answer, "six pounds") {
		t.Errorf("Answer = %q", got.Answer)
	}
	if anthropicFake.callCount() != 0 {
		t.Errorf("fallback provider called %d times, want 0", anthropicFake.callCount())
	}
	if len(rec.tokens) != 2 || rec.tokens[0].provider != observe.ProviderGemini || rec.tokens[1].model != spend.WebSearchModel {
		t.Errorf("recorded tokens = %+v, want Gemini tokens + web_search fee", rec.tokens)
	}

	// Gemini has no key -> falls through to Anthropic cleanly.
	svcFallback := NewMulti(nil,
		BackendEntry{Provider: NewGemini(WithGeminiBaseURL(geminiSrv.URL)), Keys: func(context.Context, uuid.UUID) (string, error) { return "", ErrNotConfigured }},
		BackendEntry{Provider: anthropicFake, Keys: func(context.Context, uuid.UUID) (string, error) { return "a-key", nil }},
	)
	got2, err := svcFallback.SearchWeb(ctx, "halberd weight")
	if err != nil {
		t.Fatalf("SearchWeb fallback: %v", err)
	}
	if got2.Answer != "from anthropic" || anthropicFake.callCount() != 1 {
		t.Errorf("fallback got %+v, calls=%d", got2, anthropicFake.callCount())
	}
}
