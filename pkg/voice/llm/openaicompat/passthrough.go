package openaicompat

import (
	"bytes"
	"encoding/json"
	"sync"
)

// This file implements provider-opaque tool-call extra_content continuity
// across multi-round tool loops.
//
// On Google's OpenAI-compatible endpoint
// (generativelanguage.googleapis.com/v1beta/openai/chat/completions), Gemini
// thinking models attach an opaque `extra_content` object (carrying e.g.
// `google.thought_signature` or `vertex.thought_signature`) to streamed
// `delta.tool_calls[i]` items and strictly require that exact `extra_content`
// object to be echoed back verbatim on the matching `messages[k].tool_calls[i]`
// item in subsequent rounds — otherwise the endpoint rejects round 1 with HTTP
// 400.
//
// Like Anthropic's thinking blocks (see pkg/voice/llm/anthropic/passthrough.go),
// `extra_content` is opaque provider state with no place in the provider-neutral
// [llm.Message] vocabulary. The adapter retains it keyed by tool_call id for
// tool turns in flight and reattaches it verbatim when replaying those calls;
// providers that never emit `extra_content` (Groq, OpenAI, Ollama) store
// nothing and keep their outgoing wire JSON byte-identical.

// maxToolExtras bounds the in-memory store: the number of tool_call ids whose
// `extra_content` payloads are remembered before the oldest entry is evicted.
const maxToolExtras = 256

// toolExtraStore remembers opaque `extra_content` JSON payloads emitted on
// streamed tool calls, keyed by tool_call id, oldest evicted first (FIFO).
// Safe for concurrent use across goroutines.
type toolExtraStore struct {
	mu     sync.Mutex
	extras map[string]json.RawMessage
	order  []string // insertion order of keys, for FIFO eviction
}

func newToolExtraStore() *toolExtraStore {
	return &toolExtraStore{extras: make(map[string]json.RawMessage)}
}

// put records raw as the `extra_content` JSON payload for toolCallID.
// Empty, null, or non-JSON payloads are ignored.
func (s *toolExtraStore) put(toolCallID string, raw json.RawMessage) {
	if s == nil || toolCallID == "" {
		return
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || !json.Valid(trimmed) {
		return
	}
	cp := append(json.RawMessage(nil), trimmed...)

	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.extras[toolCallID]; !ok {
		s.order = append(s.order, toolCallID)
		for len(s.order) > maxToolExtras {
			delete(s.extras, s.order[0])
			s.order = s.order[1:]
		}
	}
	s.extras[toolCallID] = cp
}

// get returns a copy of the stored `extra_content` JSON payload for toolCallID,
// or nil if none is present.
func (s *toolExtraStore) get(toolCallID string) json.RawMessage {
	if s == nil || toolCallID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	raw, ok := s.extras[toolCallID]
	if !ok {
		return nil
	}
	return append(json.RawMessage(nil), raw...)
}
