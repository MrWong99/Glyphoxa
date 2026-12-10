package anthropic_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MrWong99/Glyphoxa/pkg/voice/llm/anthropic"
	"github.com/MrWong99/Glyphoxa/pkg/voice/providererr"
)

// The fixtures under testdata/websearch are live claude-haiku-5-5 responses
// captured on 2026-12-10, trimmed: result lists cut to four entries, the
// encrypted blobs, thinking text and quoted page text replaced by placeholders.

// webSearchFixture reads one recorded response body.
func webSearchFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "websearch", name))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	return b
}

// webSearchServer serves body with status for every request and records the
// last request's header and decoded JSON body.
type webSearchServer struct {
	*httptest.Server
	header http.Header
	body   map[string]any
	path   string
}

func newWebSearchServer(t *testing.T, status int, body []byte) *webSearchServer {
	t.Helper()
	s := &webSearchServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.header = r.Header.Clone()
		s.path = r.URL.Path
		raw, _ := io.ReadAll(r.Body)
		s.body = nil
		if err := json.Unmarshal(raw, &s.body); err != nil {
			t.Errorf("request body is not JSON: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(body)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *webSearchServer) search(t *testing.T, req anthropic.WebSearchRequest) (anthropic.WebSearchResponse, error) {
	t.Helper()
	return anthropic.New("sk-ant-api03-test-key", anthropic.WithBaseURL(s.URL)).WebSearch(context.Background(), req)
}

func TestWebSearch_RequestBody(t *testing.T) {
	srv := newWebSearchServer(t, http.StatusOK, webSearchFixture(t, "forced_answer.json"))
	if _, err := srv.search(t, anthropic.WebSearchRequest{Query: "  how does grappling work  ", System: "SYSTEM PROMPT"}); err != nil {
		t.Fatalf("WebSearch: %v", err)
	}

	if srv.path != "/v1/messages" {
		t.Errorf("path = %q, want /v1/messages", srv.path)
	}
	b := srv.body
	if b["model"] != "claude-haiku-5-5" || anthropic.WebSearchModel != "claude-haiku-5-5" {
		t.Errorf("model = %v, want claude-haiku-5-5", b["model"])
	}
	if b["stream"] != false {
		t.Errorf("stream = %v, want an explicit false", b["stream"])
	}
	if b["max_tokens"] != float64(2048) {
		t.Errorf("max_tokens = %v, want the 2048 default", b["max_tokens"])
	}
	if b["system"] != "SYSTEM PROMPT" {
		t.Errorf("system = %v", b["system"])
	}
	// Thinking is disabled for the sub-request whatever the client's per-model
	// policy says (measured: adaptive thinking after the result list is what
	// made the search slow and ran it into max_tokens), and no effort is sent.
	if th, _ := b["thinking"].(map[string]any); th["type"] != "disabled" {
		t.Errorf("thinking = %v, want {type: disabled}", b["thinking"])
	}
	if _, ok := b["output_config"]; ok {
		t.Errorf("output_config must not be sent, got %v", b["output_config"])
	}

	tools, _ := b["tools"].([]any)
	if len(tools) != 1 {
		t.Fatalf("tools = %v, want exactly one", b["tools"])
	}
	tool := tools[0].(map[string]any)
	if tool["type"] != "web_search_20250305" || tool["name"] != "web_search" {
		t.Errorf("tool = %v", tool)
	}
	if tool["max_uses"] != float64(1) {
		t.Errorf("max_uses = %v, want 1", tool["max_uses"])
	}
	if callers, _ := tool["allowed_callers"].([]any); len(callers) != 1 || callers[0] != "direct" {
		t.Errorf("allowed_callers = %v, want [direct]", tool["allowed_callers"])
	}
	if _, ok := tool["user_location"]; ok {
		t.Error("user_location must never be sent")
	}
	raw, _ := json.Marshal(b)
	if strings.Contains(string(raw), "web_fetch") || strings.Contains(string(raw), "user_location") {
		t.Errorf("request mentions web_fetch or user_location: %s", raw)
	}

	msgs, _ := b["messages"].([]any)
	if len(msgs) != 1 {
		t.Fatalf("messages = %v, want one user message", b["messages"])
	}
	msg := msgs[0].(map[string]any)
	content := msg["content"].([]any)[0].(map[string]any)
	if msg["role"] != "user" || content["text"] != "Look this up on the web, then answer: how does grappling work" {
		t.Errorf("user message = %v", msg)
	}

	if _, ok := b["tool_choice"]; ok {
		t.Errorf("tool_choice must be absent without ForceTool, got %v", b["tool_choice"])
	}

	// ForceTool pins the server tool; MaxUses and MaxTokens pass through.
	if _, err := srv.search(t, anthropic.WebSearchRequest{Query: "q q", ForceTool: true, MaxUses: 2, MaxTokens: 512}); err != nil {
		t.Fatalf("WebSearch: %v", err)
	}
	if tc, _ := srv.body["tool_choice"].(map[string]any); tc["type"] != "tool" || tc["name"] != "web_search" {
		t.Errorf("tool_choice = %v, want {type: tool, name: web_search}", srv.body["tool_choice"])
	}
	if srv.body["max_tokens"] != float64(512) {
		t.Errorf("max_tokens = %v, want 512", srv.body["max_tokens"])
	}
	if got := srv.body["tools"].([]any)[0].(map[string]any)["max_uses"]; got != float64(2) {
		t.Errorf("max_uses = %v, want 2", got)
	}
	if _, ok := srv.body["system"]; ok {
		t.Error("an empty system prompt must be omitted")
	}
}

func TestWebSearch_AuthAndVersionHeaders(t *testing.T) {
	body := webSearchFixture(t, "forced_answer.json")
	for _, tc := range []struct {
		name, key, wantAPIKey, wantAuth string
	}{
		{"api key", "sk-ant-api03-test-key", "sk-ant-api03-test-key", ""},
		{"oauth token", "sk-ant-oat01-test-token", "", "Bearer sk-ant-oat01-test-token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newWebSearchServer(t, http.StatusOK, body)
			_, err := anthropic.New(tc.key, anthropic.WithBaseURL(srv.URL)).WebSearch(context.Background(), anthropic.WebSearchRequest{Query: "q q"})
			if err != nil {
				t.Fatalf("WebSearch: %v", err)
			}
			if got := srv.header.Get("x-api-key"); got != tc.wantAPIKey {
				t.Errorf("x-api-key = %q, want %q", got, tc.wantAPIKey)
			}
			if got := srv.header.Get("Authorization"); got != tc.wantAuth {
				t.Errorf("Authorization = %q, want %q", got, tc.wantAuth)
			}
			if got := srv.header.Get("anthropic-version"); got != "2023-06-01" {
				t.Errorf("anthropic-version = %q", got)
			}
			if got := srv.header.Get("accept"); got != "application/json" {
				t.Errorf("accept = %q, want application/json (not an event stream)", got)
			}
		})
	}
}

func TestWebSearch_MissingKeyAndEmptyQuery(t *testing.T) {
	t.Setenv(anthropic.APIKeyEnv, "")
	if _, err := anthropic.New("").WebSearch(context.Background(), anthropic.WebSearchRequest{Query: "q q"}); err == nil || !strings.Contains(err.Error(), "missing API key") {
		t.Errorf("err = %v, want a missing-key error", err)
	}
	if _, err := anthropic.New("sk-ant-api03-test-key").WebSearch(context.Background(), anthropic.WebSearchRequest{Query: "  "}); err == nil {
		t.Error("an empty query must be refused before any request")
	}
}

func TestWebSearch_ParsesTextCitationsAndUsage(t *testing.T) {
	srv := newWebSearchServer(t, http.StatusOK, webSearchFixture(t, "citations_thinking.json"))
	got, err := srv.search(t, anthropic.WebSearchRequest{Query: "grappling"})
	if err != nil {
		t.Fatalf("WebSearch: %v", err)
	}
	// Five text blocks (three sentences and two separators) concatenate as sent.
	want := "In 2024, grappling is an Unarmed Strike option replacing one attack. " +
		"The target picks a Strength or Dexterity save against 8 plus your Strength modifier plus proficiency bonus. " +
		"On failure it's grappled, giving it disadvantage on attacks against anyone but you."
	if strings.Join(strings.Fields(got.Text), " ") != want {
		t.Errorf("Text = %q", got.Text)
	}
	if strings.Contains(got.Text, "THINKING") {
		t.Error("thinking block text leaked into the answer")
	}
	if got.StopReason != "end_turn" || got.Succeeded != 1 || got.ErrorCode != "" || got.Searches != 1 {
		t.Errorf("stop=%q succeeded=%d code=%q searches=%d", got.StopReason, got.Succeeded, got.ErrorCode, got.Searches)
	}
	if got.InputTokens != 15137 || got.OutputTokens != 1541 {
		t.Errorf("tokens = %d in / %d out, want 15137 / 1541", got.InputTokens, got.OutputTokens)
	}
	wantCited := []string{
		"https://arcaneeye.com/mechanic-overview/grapple-5e/",
		"https://dd2024.fr/rules/lutte",
		"https://loreify.ai/guides/rules/grappled-5e",
	}
	if len(got.Cited) != len(wantCited) {
		t.Fatalf("Cited = %+v, want %d", got.Cited, len(wantCited))
	}
	for i, u := range wantCited {
		if got.Cited[i].URL != u || got.Cited[i].Title == "" {
			t.Errorf("Cited[%d] = %+v, want url %q with a title", i, got.Cited[i], u)
		}
	}
	if len(got.Results) != 4 || got.Results[0].URL != "https://arcaneeye.com/mechanic-overview/grapple-5e/" ||
		got.Results[0].Title == "" || got.Results[0].PageAge == "" {
		t.Errorf("Results = %+v", got.Results)
	}
}

func TestWebSearch_CitationsDedupedByURL(t *testing.T) {
	body := `{"stop_reason":"end_turn","content":[
	 {"type":"web_search_tool_result","content":[{"type":"web_search_result","title":"A","url":"https://a.example/1"}]},
	 {"type":"text","text":"One. ","citations":[{"type":"web_search_result_location","url":"https://a.example/1","title":"A"}]},
	 {"type":"text","text":"Two.","citations":[{"url":"https://a.example/1","title":"A"},{"url":"","title":"no url"},{"url":"https://b.example/2","title":"B"}]}
	],"usage":{"input_tokens":10,"output_tokens":5,"server_tool_use":{"web_search_requests":1}}}`
	got, err := newWebSearchServer(t, http.StatusOK, []byte(body)).search(t, anthropic.WebSearchRequest{Query: "q q"})
	if err != nil {
		t.Fatalf("WebSearch: %v", err)
	}
	if len(got.Cited) != 2 || got.Cited[0].URL != "https://a.example/1" || got.Cited[1].URL != "https://b.example/2" {
		t.Errorf("Cited = %+v, want a then b, once each", got.Cited)
	}
	if got.Text != "One. Two." {
		t.Errorf("Text = %q", got.Text)
	}
}

// TestWebSearch_TextOnlyAfterLastResultBlock pins the answer rule on a live
// response that opens with a text block ("I'll search for this once.") in front
// of the server_tool_use: read out as part of the answer it would be spoken.
func TestWebSearch_TextOnlyAfterLastResultBlock(t *testing.T) {
	srv := newWebSearchServer(t, http.StatusOK, webSearchFixture(t, "preamble.json"))
	got, err := srv.search(t, anthropic.WebSearchRequest{Query: "grappling"})
	if err != nil {
		t.Fatalf("WebSearch: %v", err)
	}
	if strings.Contains(got.Text, "I'll search") {
		t.Errorf("the pre-search preamble is in the answer: %q", got.Text)
	}
	if !strings.HasPrefix(got.Text, "In 2024, grappling is an Unarmed Strike option") || !strings.HasSuffix(got.Text, "You need one free hand.") {
		t.Errorf("Text = %q", got.Text)
	}
	if got.Succeeded != 1 || got.Searches != 1 || len(got.Cited) != 1 {
		t.Errorf("succeeded=%d searches=%d cited=%d", got.Succeeded, got.Searches, len(got.Cited))
	}
}

// TestWebSearch_MaxUsesExceededAfterSuccessKeepsAnswer pins that an error object
// AFTER a good result list does not hide the answer: with max_uses 1 a second
// search attempt errors and the model still answers from the first.
func TestWebSearch_MaxUsesExceededAfterSuccessKeepsAnswer(t *testing.T) {
	body := `{"stop_reason":"end_turn","content":[
	 {"type":"text","text":"Searching."},
	 {"type":"server_tool_use","id":"s1","name":"web_search","input":{"query":"a"}},
	 {"type":"web_search_tool_result","tool_use_id":"s1","content":[{"type":"web_search_result","title":"A","url":"https://a.example/1","encrypted_content":"ENC","page_age":null}]},
	 {"type":"text","text":"Let me check once more."},
	 {"type":"server_tool_use","id":"s2","name":"web_search","input":{"query":"b"}},
	 {"type":"web_search_tool_result","tool_use_id":"s2","content":{"type":"web_search_tool_result_error","error_code":"max_uses_exceeded"}},
	 {"type":"text","text":"The answer from the first search."}
	],"usage":{"input_tokens":100,"output_tokens":20,"server_tool_use":{"web_search_requests":1}}}`
	got, err := newWebSearchServer(t, http.StatusOK, []byte(body)).search(t, anthropic.WebSearchRequest{Query: "q q"})
	if err != nil {
		t.Fatalf("WebSearch: %v", err)
	}
	if got.Text != "The answer from the first search." {
		t.Errorf("Text = %q, want only the text after the LAST result block", got.Text)
	}
	if got.Succeeded != 1 || got.ErrorCode != "max_uses_exceeded" || got.Searches != 1 {
		t.Errorf("succeeded=%d code=%q searches=%d", got.Succeeded, got.ErrorCode, got.Searches)
	}
	if len(got.Results) != 1 {
		t.Errorf("Results = %+v", got.Results)
	}
}

func TestWebSearch_ToolErrorObjectContent(t *testing.T) {
	for _, code := range []string{"max_uses_exceeded", "too_many_requests", "unavailable"} {
		body := `{"stop_reason":"end_turn","content":[
		 {"type":"server_tool_use","id":"s1","name":"web_search","input":{"query":"a"}},
		 {"type":"web_search_tool_result","tool_use_id":"s1","content":{"type":"web_search_tool_result_error","error_code":"` + code + `"}},
		 {"type":"text","text":"I could not search."}
		],"usage":{"input_tokens":50,"output_tokens":9,"server_tool_use":{"web_search_requests":0}}}`
		got, err := newWebSearchServer(t, http.StatusOK, []byte(body)).search(t, anthropic.WebSearchRequest{Query: "q q"})
		if err != nil {
			t.Fatalf("%s: a tool error arrives as HTTP 200 and must not be a Go error: %v", code, err)
		}
		if got.ErrorCode != code || got.Succeeded != 0 || got.Searches != 0 || len(got.Results) != 0 {
			t.Errorf("%s: code=%q succeeded=%d searches=%d results=%d", code, got.ErrorCode, got.Succeeded, got.Searches, len(got.Results))
		}
		if got.Text != "I could not search." {
			t.Errorf("%s: Text = %q", code, got.Text)
		}
	}
}

func TestWebSearch_EmptyResultList(t *testing.T) {
	body := `{"stop_reason":"end_turn","content":[
	 {"type":"server_tool_use","id":"s1","name":"web_search","input":{"query":"a"}},
	 {"type":"web_search_tool_result","tool_use_id":"s1","content":[]},
	 {"type":"text","text":"Nothing came up."}
	],"usage":{"input_tokens":50,"output_tokens":9,"server_tool_use":{"web_search_requests":1}}}`
	got, err := newWebSearchServer(t, http.StatusOK, []byte(body)).search(t, anthropic.WebSearchRequest{Query: "q q"})
	if err != nil {
		t.Fatalf("WebSearch: %v", err)
	}
	if got.Succeeded != 1 || len(got.Results) != 0 || got.Searches != 1 || got.Text != "Nothing came up." {
		t.Errorf("got %+v", got)
	}
}

// TestWebSearch_MaxTokensWithNoText pins the live shape of a run that spent its
// whole budget before writing: a good result list, stop_reason max_tokens, and
// no text block at all.
func TestWebSearch_MaxTokensWithNoText(t *testing.T) {
	srv := newWebSearchServer(t, http.StatusOK, webSearchFixture(t, "max_tokens_no_text.json"))
	got, err := srv.search(t, anthropic.WebSearchRequest{Query: "grappling"})
	if err != nil {
		t.Fatalf("WebSearch: %v", err)
	}
	if got.Text != "" || got.StopReason != "max_tokens" || got.Succeeded != 1 || got.Searches != 1 {
		t.Errorf("got text=%q stop=%q succeeded=%d searches=%d", got.Text, got.StopReason, got.Succeeded, got.Searches)
	}
}

// TestWebSearch_ZeroSearchesReturnsTextUnflaggedForCaller pins that the adapter
// reports a model that answered from memory as it is (text, no result block,
// zero searches) and leaves the judgement to its caller.
func TestWebSearch_ZeroSearchesReturnsTextUnflaggedForCaller(t *testing.T) {
	body := `{"stop_reason":"end_turn","content":[
	 {"type":"thinking","thinking":"I know this.","signature":"SIG"},
	 {"type":"text","text":"Paris is the capital "},
	 {"type":"text","text":"of France."}
	],"usage":{"input_tokens":40,"output_tokens":12}}`
	got, err := newWebSearchServer(t, http.StatusOK, []byte(body)).search(t, anthropic.WebSearchRequest{Query: "capital of France"})
	if err != nil {
		t.Fatalf("WebSearch: %v", err)
	}
	if got.Text != "Paris is the capital of France." {
		t.Errorf("Text = %q, want every text block when there is no result block", got.Text)
	}
	if got.Searches != 0 || got.Succeeded != 0 || got.ErrorCode != "" || len(got.Results) != 0 {
		t.Errorf("got %+v, want no search reported", got)
	}
	if got.InputTokens != 40 || got.OutputTokens != 12 {
		t.Errorf("tokens = %d / %d", got.InputTokens, got.OutputTokens)
	}
}

func TestWebSearch_StopReasonsPassThrough(t *testing.T) {
	for _, stop := range []string{"pause_turn", "refusal"} {
		body := `{"stop_reason":"` + stop + `","content":[],"usage":{"input_tokens":7,"output_tokens":0}}`
		got, err := newWebSearchServer(t, http.StatusOK, []byte(body)).search(t, anthropic.WebSearchRequest{Query: "q q"})
		if err != nil {
			t.Fatalf("%s: %v", stop, err)
		}
		if got.StopReason != stop || got.Text != "" || got.InputTokens != 7 {
			t.Errorf("%s: got %+v", stop, got)
		}
	}
}

func TestWebSearch_Non2xxIsHTTPError(t *testing.T) {
	body := `{"type":"error","error":{"type":"invalid_request_error","message":"Web search is not enabled for this organization."}}`
	_, err := newWebSearchServer(t, http.StatusBadRequest, []byte(body)).search(t, anthropic.WebSearchRequest{Query: "q q"})
	var herr *providererr.HTTPError
	if !errors.As(err, &herr) {
		t.Fatalf("err = %v, want a *providererr.HTTPError", err)
	}
	if herr.StatusCode != http.StatusBadRequest || herr.Op != "anthropic.WebSearch" {
		t.Errorf("HTTPError = %+v", herr)
	}
	if !strings.Contains(herr.Body, "Web search is not enabled") {
		t.Errorf("the vendor message should be kept for classification and logs: %q", herr.Body)
	}
}

func TestWebSearch_BodyOverCapRejected(t *testing.T) {
	big := `{"stop_reason":"end_turn","content":[{"type":"text","text":"` + strings.Repeat("a", 4<<20) + `"}]}`
	_, err := newWebSearchServer(t, http.StatusOK, []byte(big)).search(t, anthropic.WebSearchRequest{Query: "q q"})
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Errorf("err = %v, want the size-cap error", err)
	}
	if !errors.Is(err, anthropic.ErrWebSearchResponseUnreadable) {
		t.Errorf("err = %v, want it to wrap ErrWebSearchResponseUnreadable: the API answered 200 and billed", err)
	}
}

func TestWebSearch_UndecodableBodyIsAnError(t *testing.T) {
	_, err := newWebSearchServer(t, http.StatusOK, []byte(`<html>gateway</html>`)).search(t, anthropic.WebSearchRequest{Query: "q q"})
	if err == nil || !strings.Contains(err.Error(), "decode") {
		t.Errorf("err = %v, want a decode error", err)
	}
	if !errors.Is(err, anthropic.ErrWebSearchResponseUnreadable) {
		t.Errorf("err = %v, want it to wrap ErrWebSearchResponseUnreadable: the API answered 200 and billed", err)
	}
}

// TestWebSearch_FailuresBeforeAResponseAreNotUnreadable pins the other side: a
// refused request (non-2xx) and a request that never got an answer were not
// billed, and must not read as a billed-but-unreadable response.
func TestWebSearch_FailuresBeforeAResponseAreNotUnreadable(t *testing.T) {
	_, err := newWebSearchServer(t, http.StatusInternalServerError, []byte(`{"error":{"message":"boom"}}`)).search(t, anthropic.WebSearchRequest{Query: "q q"})
	if err == nil || errors.Is(err, anthropic.ErrWebSearchResponseUnreadable) {
		t.Errorf("HTTP 500: err = %v", err)
	}
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close() // nothing listens: the request never gets a response
	_, err = anthropic.New("sk-ant-api03-test-key", anthropic.WithBaseURL(srv.URL)).WebSearch(context.Background(), anthropic.WebSearchRequest{Query: "q q"})
	if err == nil || errors.Is(err, anthropic.ErrWebSearchResponseUnreadable) {
		t.Errorf("connection refused: err = %v", err)
	}
}

func TestWebSearch_ContextDeadline(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		<-release
	}))
	defer srv.Close()
	defer close(release)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := anthropic.New("sk-ant-api03-test-key", anthropic.WithBaseURL(srv.URL)).WebSearch(ctx, anthropic.WebSearchRequest{Query: "q q"})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want context.DeadlineExceeded", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("the call outlived its deadline by far: %v", d)
	}
}

// TestWithHTTPClient_IsUsed pins the option the web-search provider relies on to
// share one transport across its per-search clients.
func TestWithHTTPClient_IsUsed(t *testing.T) {
	srv := newWebSearchServer(t, http.StatusOK, webSearchFixture(t, "forced_answer.json"))
	used := 0
	hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		used++
		return http.DefaultTransport.RoundTrip(r)
	})}
	c := anthropic.New("sk-ant-api03-test-key", anthropic.WithBaseURL(srv.URL), anthropic.WithHTTPClient(hc), anthropic.WithHTTPClient(nil))
	if _, err := c.WebSearch(context.Background(), anthropic.WebSearchRequest{Query: "q q"}); err != nil {
		t.Fatalf("WebSearch: %v", err)
	}
	if used != 1 {
		t.Errorf("the supplied client carried %d requests, want 1 (a nil option must not undo it)", used)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
