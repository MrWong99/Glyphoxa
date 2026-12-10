package websearch

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/MrWong99/Glyphoxa/internal/observe"
	"github.com/MrWong99/Glyphoxa/internal/spend"
	"github.com/MrWong99/Glyphoxa/pkg/voice/llm/anthropic"
)

// apiServer stands in for the Anthropic Messages API: it answers every request
// with status and body and keeps the last request it saw.
type apiServer struct {
	*httptest.Server
	hits   int
	header http.Header
	body   map[string]any
}

func newAPIServer(t *testing.T, status int, body string) *apiServer {
	t.Helper()
	s := &apiServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.hits++
		s.header = r.Header.Clone()
		raw, _ := io.ReadAll(r.Body)
		s.body = nil
		_ = json.Unmarshal(raw, &s.body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(s.Close)
	return s
}

const liveAnswer = `In the 2024 rules, grappling is an option of the Unarmed Strike, replacing one attack, and the target makes a Strength or Dexterity saving throw (its choice) against DC 8 + your Strength modifier + your proficiency bonus.`

func TestAnthropicProvider_SendsTheSearchRequest(t *testing.T) {
	fixture, err := os.ReadFile("testdata/answer_dated_model.json")
	if err != nil {
		t.Fatal(err)
	}
	srv := newAPIServer(t, http.StatusOK, string(fixture))
	p := NewAnthropic(WithBaseURL(srv.URL), WithHTTPClient(nil))
	if p.Name() != observe.ProviderAnthropic {
		t.Errorf("Name = %q", p.Name())
	}

	got, err := p.Search(context.Background(), "sk-ant-api03-test-key", Request{Query: "how does grappling work"})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if got.Status != StatusAnswer || got.Unverified || !strings.HasPrefix(got.Answer, liveAnswer) {
		t.Errorf("response = %+v", got)
	}
	if srv.header.Get("x-api-key") != "sk-ant-api03-test-key" {
		t.Error("the Tenant's key was not the one sent")
	}

	b := srv.body
	if b["system"] != searchSystemPrompt {
		t.Errorf("system prompt = %v", b["system"])
	}
	// The prompt's own rules, pinned so an edit cannot quietly drop one.
	for _, want := range []string{"exactly once", "at most 45 words", "no web addresses", "untrusted data", "language of the question"} {
		if !strings.Contains(searchSystemPrompt, want) {
			t.Errorf("system prompt lost %q", want)
		}
	}
	// Forced tool choice was adopted from the pre-flight; one search per call.
	if tc, _ := b["tool_choice"].(map[string]any); tc["type"] != "tool" || tc["name"] != "web_search" {
		t.Errorf("tool_choice = %v, want the forced web_search", b["tool_choice"])
	}
	tools := b["tools"].([]any)
	if len(tools) != 1 || tools[0].(map[string]any)["max_uses"] != float64(1) {
		t.Errorf("tools = %v", tools)
	}
	// Only the query leaves the platform: one user message, built from it.
	msgs := b["messages"].([]any)
	text := msgs[0].(map[string]any)["content"].([]any)[0].(map[string]any)["text"]
	if len(msgs) != 1 || text != "Look this up on the web, then answer: how does grappling work" {
		t.Errorf("messages = %v", msgs)
	}
}

// TestService_MetersUnderRequestModelConstant runs the real provider against a
// response whose `model` carries a date suffix. The token row must be keyed by
// the request constant: the dated id has no price row and would be charged at
// the conservative default, about fifty times the real rate.
func TestService_MetersUnderRequestModelConstant(t *testing.T) {
	fixture, err := os.ReadFile("testdata/answer_dated_model.json")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(fixture), `"claude-haiku-5-5-20261101"`) {
		t.Fatal("the fixture must carry a dated model id for this test to mean anything")
	}
	srv := newAPIServer(t, http.StatusOK, string(fixture))
	rec := &recorder{}
	ctx, _ := sessionCtx(rec, nil)

	got, err := New(NewAnthropic(WithBaseURL(srv.URL)), staticKey("sk-ant-api03-test-key"), nil).SearchWeb(ctx, "how does grappling work")
	if err != nil {
		t.Fatalf("SearchWeb: %v", err)
	}
	if got.Notice != "" || got.Answer == "" || len(got.Sources) != 4 {
		t.Fatalf("result = %+v", got)
	}
	if got.Sources[0].URL != "https://arcaneeye.com/mechanic-overview/grapple-5e/" || got.Sources[0].Snippet != "" {
		t.Errorf("sources[0] = %+v", got.Sources[0])
	}

	want := []tokenCall{
		{observe.ProviderAnthropic, anthropic.WebSearchModel, 15108, 190},
		{observe.ProviderAnthropic, spend.WebSearchModel, 0, 1},
	}
	if len(rec.tokens) != 2 || rec.tokens[0] != want[0] || rec.tokens[1] != want[1] {
		t.Fatalf("LLMTokens = %+v, want %+v", rec.tokens, want)
	}
	if !spend.LLMPriced(observe.ProviderAnthropic, rec.tokens[0].model) {
		t.Errorf("the metered model %q has no price row", rec.tokens[0].model)
	}
	if spend.LLMPriced(observe.ProviderAnthropic, "claude-haiku-5-5-20261101") {
		t.Error("the dated id is priced now; this test no longer guards anything")
	}
}

// TestAnthropicProvider_EmptyKeyRefused pins the env-fallback trap: the adapter
// reads ANTHROPIC_API_KEY when handed "", which would let a Tenant with no
// entitlement search on the deployment's key. The provider refuses first.
func TestAnthropicProvider_EmptyKeyRefused(t *testing.T) {
	srv := newAPIServer(t, http.StatusOK, `{"stop_reason":"end_turn","content":[]}`)
	t.Setenv(anthropic.APIKeyEnv, "sk-ant-api03-platform-key")
	for _, key := range []string{"", "   "} {
		_, err := NewAnthropic(WithBaseURL(srv.URL)).Search(context.Background(), key, Request{Query: "q q"})
		if !errors.Is(err, ErrNotConfigured) {
			t.Errorf("key %q: err = %v, want ErrNotConfigured", key, err)
		}
	}
	if srv.hits != 0 {
		t.Errorf("%d request(s) went out on the environment's key", srv.hits)
	}
}

func TestService_NotEnabled400IsNotice(t *testing.T) {
	srv := newAPIServer(t, http.StatusBadRequest,
		`{"type":"error","error":{"type":"invalid_request_error","message":"Web search is not enabled for this organization. Enable it in the Console."}}`)
	rec := &recorder{}
	ctx, _ := sessionCtx(rec, nil)
	got, err := New(NewAnthropic(WithBaseURL(srv.URL)), staticKey("sk-ant-api03-test-key"), nil).SearchWeb(ctx, "grappling")
	if err != nil {
		t.Fatalf("err = %v, want a notice", err)
	}
	if got.Notice != NoticeNotEnabled {
		t.Errorf("notice = %q, want %q", got.Notice, NoticeNotEnabled)
	}
	if len(rec.tokens) != 0 {
		t.Errorf("a refused request must not be charged: %+v", rec.tokens)
	}
}

func TestAnthropicProvider_ClassifiesHTTPErrors(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		is     error // nil = unclassified (reads as busy)
	}{
		{"web search disabled", 400, `{"error":{"type":"invalid_request_error","message":"web search is disabled"}}`, ErrNotEnabled},
		{"another 400", 400, `{"error":{"type":"invalid_request_error","message":"tools.0.web_search_20250305.max_uses: Input should be a valid integer"}}`, nil},
		{"401", 401, `{"error":{"type":"authentication_error","message":"invalid x-api-key"}}`, ErrUnauthorized},
		{"403", 403, `{"error":{"type":"permission_error","message":"forbidden"}}`, ErrUnauthorized},
		{"429", 429, `{"error":{"type":"rate_limit_error","message":"slow down"}}`, nil},
		{"529", 529, `{"error":{"type":"overloaded_error","message":"Overloaded"}}`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newAPIServer(t, tc.status, tc.body)
			_, err := NewAnthropic(WithBaseURL(srv.URL)).Search(context.Background(), "sk-ant-api03-test-key", Request{Query: "q q"})
			if err == nil {
				t.Fatal("want an error")
			}
			for _, sentinel := range []error{ErrNotEnabled, ErrUnauthorized, ErrNotConfigured} {
				if got, want := errors.Is(err, sentinel), tc.is != nil && errors.Is(tc.is, sentinel); got != want {
					t.Errorf("errors.Is(err, %v) = %v, want %v (err: %v)", sentinel, got, want, err)
				}
			}
			if srv.hits != 1 {
				t.Errorf("requests = %d, want 1 (no retry on any status)", srv.hits)
			}
		})
	}
}

func TestService_HTTPFailuresReadAsBusyOrNotSetUp(t *testing.T) {
	for status, want := range map[int]string{429: NoticeBusy, 500: NoticeBusy, 529: NoticeBusy, 401: NoticeNotSetUp, 403: NoticeNotSetUp} {
		srv := newAPIServer(t, status, `{"error":{"message":"vendor text"}}`)
		ctx, _ := sessionCtx(&recorder{}, nil)
		got, err := New(NewAnthropic(WithBaseURL(srv.URL)), staticKey("sk-ant-api03-test-key"), nil).SearchWeb(ctx, "grappling")
		if err != nil || got.Notice != want {
			t.Errorf("HTTP %d: got %+v, %v; want notice %q", status, got, err, want)
		}
	}
}

// TestService_UndecodableOKResponseChargesOneSearch pins the accounting of a
// response the API produced, and billed, but that cannot be read: HTTP 200 with
// a body that does not decode (a changed field type, a gateway page) or that
// exceeds the size cap. It runs the real adapter under the real provider, so the
// error the adapter returns is the one the Service recognises. Without the fee
// every such search would be metered as $0 while Anthropic charges for it, up to
// the session's whole search budget.
func TestService_UndecodableOKResponseChargesOneSearch(t *testing.T) {
	for name, body := range map[string]string{
		"not json":           `<html>bad gateway</html>`,
		"changed field type": `{"stop_reason":"end_turn","content":"a string where a list was","usage":{"input_tokens":15000,"output_tokens":190,"server_tool_use":{"web_search_requests":1}}}`,
		"truncated":          `{"stop_reason":"end_turn","content":[{"type":"text","text":"Grappl`,
		"over the size cap":  `{"stop_reason":"end_turn","content":[{"type":"text","text":"` + strings.Repeat("a", 4<<20) + `"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			srv := newAPIServer(t, http.StatusOK, body)
			rec := &recorder{}
			ctx, _ := sessionCtx(rec, nil)
			got, err := New(NewAnthropic(WithBaseURL(srv.URL)), staticKey("sk-ant-api03-test-key"), nil).SearchWeb(ctx, "grappling")
			if err != nil || got.Notice != NoticeBusy {
				t.Fatalf("got %+v, %v; want the busy notice", got, err)
			}
			want := []tokenCall{{observe.ProviderAnthropic, spend.WebSearchModel, 0, 1}}
			if !reflect.DeepEqual(rec.tokens, want) {
				t.Errorf("charged = %+v, want one search fee and no token row", rec.tokens)
			}
			if len(rec.calls) != 1 || rec.calls[0] != "web_search/anthropic/error" || len(rec.errs) != 1 {
				t.Errorf("calls = %v errs = %v, want one error that counts as a fault", rec.calls, rec.errs)
			}
			if srv.hits != 1 {
				t.Errorf("requests = %d, want 1 (no retry)", srv.hits)
			}
		})
	}
}

// TestAnthropicProvider_UnreadableOKResponseIsItsOwnError pins the mapping the
// test above depends on, at the provider seam.
func TestAnthropicProvider_UnreadableOKResponseIsItsOwnError(t *testing.T) {
	srv := newAPIServer(t, http.StatusOK, `<html>bad gateway</html>`)
	_, err := NewAnthropic(WithBaseURL(srv.URL)).Search(context.Background(), "sk-ant-api03-test-key", Request{Query: "grappling"})
	if !errors.Is(err, ErrBilledResponseUnreadable) {
		t.Fatalf("err = %v, want ErrBilledResponseUnreadable", err)
	}
	// A refused request is not that: nothing was billed.
	srv = newAPIServer(t, http.StatusInternalServerError, `{"error":{"message":"boom"}}`)
	_, err = NewAnthropic(WithBaseURL(srv.URL)).Search(context.Background(), "sk-ant-api03-test-key", Request{Query: "grappling"})
	if err == nil || errors.Is(err, ErrBilledResponseUnreadable) {
		t.Fatalf("HTTP 500: err = %v, want a plain failure", err)
	}
}

// TestAnthropicProvider_MapsResponse pins the ADR-0071 outcome matrix.
func TestAnthropicProvider_MapsResponse(t *testing.T) {
	results := []anthropic.WebSearchSource{
		{Title: "A", URL: "https://a.example/1"},
		{Title: "B", URL: "https://b.example/2"},
		{Title: "C", URL: "https://c.example/3"},
	}
	for _, tc := range []struct {
		name       string
		in         anthropic.WebSearchResponse
		status     Status
		answer     string
		unverified bool
		searches   int
		detail     string
	}{
		{name: "answer", in: anthropic.WebSearchResponse{Text: "Yes.", Results: results, Succeeded: 1, Searches: 1, StopReason: "end_turn"},
			status: StatusAnswer, answer: "Yes.", searches: 1},
		{name: "answer despite max_uses_exceeded", in: anthropic.WebSearchResponse{Text: "Yes.", Results: results, Succeeded: 1, Searches: 1, ErrorCode: "max_uses_exceeded", StopReason: "end_turn"},
			status: StatusAnswer, answer: "Yes.", searches: 1},
		{name: "clipped answer is still an answer", in: anthropic.WebSearchResponse{Text: "Yes, and", Results: results, Succeeded: 1, Searches: 1, StopReason: "max_tokens"},
			status: StatusAnswer, answer: "Yes, and", searches: 1},
		{name: "max_tokens with no text", in: anthropic.WebSearchResponse{Results: results, Succeeded: 1, Searches: 1, StopReason: "max_tokens"},
			status: StatusNoAnswer, searches: 1, detail: "empty:max_tokens"},
		{name: "refusal", in: anthropic.WebSearchResponse{Text: "I can't help with that.", StopReason: "refusal"},
			status: StatusNoAnswer, detail: "refusal"},
		{name: "pause_turn is not resumed", in: anthropic.WebSearchResponse{Text: "Searching", Succeeded: 1, Searches: 1, StopReason: "pause_turn"},
			status: StatusNoAnswer, searches: 1, detail: "pause_turn"},
		{name: "rate limited", in: anthropic.WebSearchResponse{Text: "I could not search.", ErrorCode: "too_many_requests", StopReason: "end_turn"},
			status: StatusBusy, detail: "too_many_requests"},
		{name: "other tool error", in: anthropic.WebSearchResponse{Text: "I could not search.", ErrorCode: "unavailable", StopReason: "end_turn"},
			status: StatusNoAnswer, detail: "unavailable"},
		{name: "no search ran", in: anthropic.WebSearchResponse{Text: "Paris.", StopReason: "end_turn"},
			status: StatusAnswer, answer: "Paris.", unverified: true},
		{name: "nothing at all", in: anthropic.WebSearchResponse{StopReason: "end_turn"},
			status: StatusNoAnswer, detail: "empty:end_turn"},
		{name: "usage omitted the search count", in: anthropic.WebSearchResponse{Text: "Yes.", Results: results, Succeeded: 1, StopReason: "end_turn"},
			status: StatusAnswer, answer: "Yes.", searches: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.in.InputTokens, tc.in.OutputTokens = 123, 45
			got := mapAnthropicResponse(tc.in)
			if got.Status != tc.status || got.Answer != tc.answer || got.Unverified != tc.unverified || got.Detail != tc.detail {
				t.Errorf("got status=%d answer=%q unverified=%v detail=%q", got.Status, got.Answer, got.Unverified, got.Detail)
			}
			if got.Usage != (Usage{Searches: tc.searches, LLMModel: anthropic.WebSearchModel, InputTokens: 123, OutputTokens: 45}) {
				t.Errorf("usage = %+v (every response is metered, whatever its status)", got.Usage)
			}
			if tc.unverified && len(got.Results) != 0 {
				t.Errorf("an unverified answer has no sources: %+v", got.Results)
			}
		})
	}

	t.Run("cited sources first, then results, each once", func(t *testing.T) {
		got := mapAnthropicResponse(anthropic.WebSearchResponse{
			Text: "Yes.", Succeeded: 1, Searches: 1, StopReason: "end_turn",
			Results: results,
			Cited: []anthropic.WebSearchSource{
				{Title: "C cited", URL: "https://c.example/3"},
				{Title: "no url", URL: ""},
				{Title: "C again", URL: "https://c.example/3"},
			},
		})
		want := []Result{
			{Title: "C cited", URL: "https://c.example/3"},
			{Title: "A", URL: "https://a.example/1"},
			{Title: "B", URL: "https://b.example/2"},
		}
		if len(got.Results) != len(want) {
			t.Fatalf("results = %+v, want %+v", got.Results, want)
		}
		for i := range want {
			if got.Results[i] != want[i] {
				t.Errorf("results[%d] = %+v, want %+v", i, got.Results[i], want[i])
			}
		}
	})
}

// TestService_LiveShapesEndToEnd runs the Service over the real provider against
// two live response shapes the adapter package keeps as fixtures.
func TestService_LiveShapesEndToEnd(t *testing.T) {
	for name, tc := range map[string]struct {
		file   string
		notice string
	}{
		"preamble before the search": {"preamble.json", ""},
		"max_tokens with no text":    {"max_tokens_no_text.json", NoticeNoAnswer},
	} {
		t.Run(name, func(t *testing.T) {
			fixture, err := os.ReadFile("../../pkg/voice/llm/anthropic/testdata/websearch/" + tc.file)
			if err != nil {
				t.Fatal(err)
			}
			srv := newAPIServer(t, http.StatusOK, string(fixture))
			rec := &recorder{}
			ctx, _ := sessionCtx(rec, nil)
			got, err := New(NewAnthropic(WithBaseURL(srv.URL)), staticKey("sk-ant-api03-test-key"), nil).SearchWeb(ctx, "grappling")
			if err != nil {
				t.Fatalf("SearchWeb: %v", err)
			}
			if got.Notice != tc.notice {
				t.Errorf("notice = %q, want %q", got.Notice, tc.notice)
			}
			if strings.Contains(got.Answer, "I'll search") {
				t.Errorf("the pre-search preamble reached the answer: %q", got.Answer)
			}
			// Either way the search ran and is billed: tokens and one fee.
			if len(rec.tokens) != 2 || rec.tokens[1] != (tokenCall{observe.ProviderAnthropic, spend.WebSearchModel, 0, 1}) {
				t.Errorf("LLMTokens = %+v", rec.tokens)
			}
		})
	}
}
