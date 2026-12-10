package anthropic

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// Web search (ADR-0071): one self-contained, NON-streaming Messages request that
// declares Anthropic's server-side web_search tool, lets the API run the search
// and returns the model's short answer plus the result list. It is deliberately
// separate from [Client.Complete]: the streaming adapter carries client tools
// only (no tool `type`, no server_tool_use decoding), and a sub-request needs
// neither a replay of encrypted result blocks nor a pause_turn resume.
const (
	// WebSearchModel is the model every web-search sub-request runs and the
	// model its token usage is metered under. Callers price on this constant,
	// never on the response's `model` string: the API may answer with a dated
	// snapshot id that has no price row.
	WebSearchModel = HaikuVoiceModel

	// webSearchToolType is the basic web search tool version: direct calls, no
	// dynamic filtering. The 2026 versions run searches through code execution,
	// which is slower and returns a more complex response.
	webSearchToolType = "web_search_20250305"

	// webSearchToolName is the server tool's fixed name.
	webSearchToolName = "web_search"

	// webSearchDefaultMaxTokens caps the sub-request's completion when
	// [WebSearchRequest.MaxTokens] is zero.
	webSearchDefaultMaxTokens = 2048

	// webSearchMaxBody rejects a larger response. A normal one is a few tens of
	// kilobytes: ten results, each with an encrypted_content blob.
	webSearchMaxBody = 4 << 20

	// webSearchUserPrefix opens the one user message. It asks for the search in
	// the user turn as well as in the system prompt, because the model answers
	// stable-knowledge questions from memory otherwise.
	webSearchUserPrefix = "Look this up on the web, then answer: "
)

// ErrWebSearchResponseUnreadable reports that the API answered a web-search
// request with HTTP 200 and the response could not be used: the body could not
// be read to its end, exceeded [webSearchMaxBody], or did not decode. It is
// distinct from every failure BEFORE a 200 status because of what it means for
// the bill: the search ran and was charged, so the caller must account for it
// even though it has no answer and no usage block to go by.
var ErrWebSearchResponseUnreadable = errors.New("anthropic: web search response unreadable after HTTP 200")

// webSearchThinking is what the sub-request sends as `thinking`, whatever the
// client's own policy ([DefaultThinking]) says for the model: disabled.
//
// Measured live on claude-haiku-5-5 (2026-12-10, ADR-0071): with adaptive
// thinking at effort low the model spends 400 to 2,100 thinking tokens AFTER the
// roughly 15k-token result list, which put p95 above 10 s and ran three of ten
// forced-tool runs into max_tokens with no answer at all. With thinking disabled
// and the tool forced, ten of ten runs ended in 2.2 to 2.9 s with exactly one
// search and one text block. The narration that disabled thinking causes on a
// voice turn (see [ThinkingDisabled]) does not reach anyone here: a forced tool
// call has no preamble, and the parser drops any text in front of the result.
var webSearchThinking = &wireThinking{Type: string(ThinkingDisabled)}

// WebSearchRequest is one web-search sub-request.
type WebSearchRequest struct {
	// Query is the search phrase; it is the only caller content sent.
	Query string
	// System is the sub-request's system prompt.
	System string
	// MaxUses caps the searches the API may run for this request. 0 means 1.
	MaxUses int
	// MaxTokens caps the completion. 0 means [webSearchDefaultMaxTokens].
	MaxTokens int
	// ForceTool sends tool_choice {"type":"tool","name":"web_search"}, so the
	// model searches before it writes anything. Verified live for this model
	// together with disabled thinking; without it the model may answer from
	// memory and run no search.
	ForceTool bool
}

// WebSearchSource is one page of a web-search response: a result-list entry or a
// citation.
type WebSearchSource struct {
	Title   string
	URL     string
	PageAge string
}

// WebSearchResponse is the decoded sub-request result.
type WebSearchResponse struct {
	// Text is the answer: the text blocks AFTER the last web_search_tool_result
	// block, concatenated (all text blocks when there is no result block). Text
	// in front of the search ("I'll search for that.") is not part of it.
	Text string
	// Cited are the sources the answer's text blocks cite, deduplicated by URL,
	// in order. Often empty: the model does not reliably attach citations.
	Cited []WebSearchSource
	// Results are the entries of every successful result list, in order.
	Results []WebSearchSource
	// Succeeded counts the web_search_tool_result blocks whose content is a
	// result list (as opposed to an error object).
	Succeeded int
	// ErrorCode is the error_code of the last result block that carried an
	// error object ("max_uses_exceeded", "too_many_requests", …); "" if none.
	// It is a failure only when Succeeded is 0: with max_uses 1 a second
	// attempt errors AFTER a good first one and the model still answers.
	ErrorCode string
	// Searches is usage.server_tool_use.web_search_requests: what is billed.
	Searches int
	// InputTokens is the prompt side as input-rate equivalents (the result
	// list counts as input); OutputTokens the completion.
	InputTokens  int
	OutputTokens int
	// StopReason is the API's stop_reason ("end_turn", "max_tokens",
	// "pause_turn", "refusal").
	StopReason string
}

// WithHTTPClient replaces the client's http.Client. The web-search provider
// builds one [Client] per search (the key is per Tenant), and [New] otherwise
// creates a fresh transport each time, whose idle connections would pile up;
// one shared client is passed in instead. A nil client is ignored.
func WithHTTPClient(h *http.Client) Option {
	return func(c *Client) {
		if h != nil {
			c.http = h
		}
	}
}

// webSearchTool is the server tool's entry in the tools array.
type webSearchTool struct {
	Type    string `json:"type"`
	Name    string `json:"name"`
	MaxUses int    `json:"max_uses"`
	// AllowedCallers pins direct calls. Every tool version accepts the field,
	// so a later version bump cannot silently route searches through code
	// execution.
	AllowedCallers []string `json:"allowed_callers"`
}

// webSearchBody is the sub-request body. It never carries user_location and
// never declares web_fetch: no URL is fetched anywhere in this feature.
type webSearchBody struct {
	Model      string          `json:"model"`
	MaxTokens  int             `json:"max_tokens"`
	System     string          `json:"system,omitempty"`
	Messages   []wireMessage   `json:"messages"`
	Tools      []webSearchTool `json:"tools"`
	ToolChoice *wireToolChoice `json:"tool_choice,omitempty"`
	Thinking   *wireThinking   `json:"thinking,omitempty"`
	Stream     bool            `json:"stream"`
}

// webSearchWire is the non-streaming Messages response, reduced to what the
// parser reads.
type webSearchWire struct {
	StopReason string           `json:"stop_reason"`
	Content    []webSearchBlock `json:"content"`
	Usage      *usageWire       `json:"usage"`
}

// webSearchBlock is one response content block. Content is the body of a
// web_search_tool_result: a LIST of results on success and an OBJECT on error,
// so it stays raw until its first byte says which.
type webSearchBlock struct {
	Type      string            `json:"type"`
	Text      string            `json:"text"`
	Citations []webSearchResult `json:"citations"`
	Content   json.RawMessage   `json:"content"`
}

// webSearchResult is a result-list entry, and (by its shared fields) a citation.
type webSearchResult struct {
	Type    string `json:"type"`
	Title   string `json:"title"`
	URL     string `json:"url"`
	PageAge string `json:"page_age"`
}

// webSearchError is the error object a failed search carries as its content.
type webSearchError struct {
	ErrorCode string `json:"error_code"`
}

// WebSearch runs one web search as a non-streaming Messages request on
// [WebSearchModel] and returns the model's answer with the result list.
//
// A tool-level failure (rate limit, max_uses) arrives as HTTP 200 with an error
// object and is reported in [WebSearchResponse.ErrorCode], not as an error. A
// non-2xx response is a [providererr.HTTPError]; a body over the size cap, a
// body that does not decode and a transport failure are plain errors. There is
// no retry: the caller is a live turn with seconds to spare.
func (c *Client) WebSearch(ctx context.Context, req WebSearchRequest) (WebSearchResponse, error) {
	if c.apiKey == "" {
		return WebSearchResponse{}, fmt.Errorf("anthropic.WebSearch: missing API key (set %s or pass it to New)", APIKeyEnv)
	}
	query := strings.TrimSpace(req.Query)
	if query == "" {
		return WebSearchResponse{}, errors.New("anthropic.WebSearch: empty query")
	}
	maxUses := req.MaxUses
	if maxUses <= 0 {
		maxUses = 1
	}
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = webSearchDefaultMaxTokens
	}

	body := webSearchBody{
		Model:     WebSearchModel,
		MaxTokens: maxTokens,
		System:    req.System,
		Messages: []wireMessage{{
			Role:    "user",
			Content: []contentBlock{{Type: "text", Text: webSearchUserPrefix + query}},
		}},
		Tools: []webSearchTool{{
			Type:           webSearchToolType,
			Name:           webSearchToolName,
			MaxUses:        maxUses,
			AllowedCallers: []string{"direct"},
		}},
		Thinking: webSearchThinking,
		Stream:   false,
	}
	if req.ForceTool {
		body.ToolChoice = &wireToolChoice{Type: "tool", Name: webSearchToolName}
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return WebSearchResponse{}, fmt.Errorf("anthropic.WebSearch: marshal body: %w", err)
	}

	u := strings.TrimRight(c.baseURL, "/") + "/v1/messages"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(payload))
	if err != nil {
		return WebSearchResponse{}, fmt.Errorf("anthropic.WebSearch: build request: %w", err)
	}
	setAuth(httpReq.Header, c.apiKey)
	httpReq.Header.Set("anthropic-version", apiVersion)
	httpReq.Header.Set("content-type", "application/json")
	httpReq.Header.Set("accept", "application/json")

	resp, err := c.http.Do(httpReq)
	if err != nil {
		return WebSearchResponse{}, fmt.Errorf("anthropic.WebSearch: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return WebSearchResponse{}, readErrorResponse(resp, "WebSearch")
	}

	// From here the API has answered 200: the search ran and is billed. Every
	// failure below wraps [ErrWebSearchResponseUnreadable] so the caller can
	// still charge for it. A read cut short by the caller's ctx wraps the ctx
	// error too, which a caller checks first.
	raw, err := io.ReadAll(io.LimitReader(resp.Body, webSearchMaxBody+1))
	if err != nil {
		return WebSearchResponse{}, fmt.Errorf("anthropic.WebSearch: read response: %w: %w", ErrWebSearchResponseUnreadable, err)
	}
	if len(raw) > webSearchMaxBody {
		return WebSearchResponse{}, fmt.Errorf("anthropic.WebSearch: response exceeds %d bytes: %w", webSearchMaxBody, ErrWebSearchResponseUnreadable)
	}
	var wire webSearchWire
	if err := json.Unmarshal(raw, &wire); err != nil {
		return WebSearchResponse{}, fmt.Errorf("anthropic.WebSearch: decode response: %w: %w", ErrWebSearchResponseUnreadable, err)
	}
	return parseWebSearch(wire), nil
}

// parseWebSearch reduces the decoded response to a [WebSearchResponse]. It
// ignores thinking, redacted_thinking and server_tool_use blocks, and any block
// type it does not know.
func parseWebSearch(wire webSearchWire) WebSearchResponse {
	out := WebSearchResponse{StopReason: wire.StopReason}
	if wire.Usage != nil {
		out.InputTokens = wire.Usage.promptTokens()
		out.OutputTokens = wire.Usage.OutputTokens
		if wire.Usage.ServerToolUse != nil {
			out.Searches = wire.Usage.ServerToolUse.WebSearchRequests
		}
	}

	lastResult := -1
	for i, b := range wire.Content {
		if b.Type != "web_search_tool_result" {
			continue
		}
		lastResult = i
		content := bytes.TrimSpace(b.Content)
		switch {
		case len(content) > 0 && content[0] == '[':
			var results []webSearchResult
			if err := json.Unmarshal(content, &results); err != nil {
				continue
			}
			out.Succeeded++
			for _, r := range results {
				out.Results = append(out.Results, WebSearchSource{Title: r.Title, URL: r.URL, PageAge: r.PageAge})
			}
		case len(content) > 0 && content[0] == '{':
			var e webSearchError
			if err := json.Unmarshal(content, &e); err == nil && e.ErrorCode != "" {
				out.ErrorCode = e.ErrorCode
			}
		}
	}

	var text strings.Builder
	cited := map[string]bool{}
	for i, b := range wire.Content {
		if b.Type != "text" || i < lastResult {
			continue
		}
		text.WriteString(b.Text)
		for _, cit := range b.Citations {
			if cit.URL == "" || cited[cit.URL] {
				continue
			}
			cited[cit.URL] = true
			out.Cited = append(out.Cited, WebSearchSource{Title: cit.Title, URL: cit.URL})
		}
	}
	out.Text = strings.TrimSpace(text.String())
	return out
}
