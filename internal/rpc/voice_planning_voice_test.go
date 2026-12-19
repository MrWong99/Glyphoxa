package rpc

import (
	"context"
	"errors"
	"reflect"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// These tests pin the Planning Voice Model catalog: ListModels with slot
// "planning_voice" (ADR-0074) — the Planning chat's catalog and key, with the
// provider's fast planning-voice default in front.

func planningVoiceModels(t *testing.T, srv *VoiceServer, provider string) []string {
	t.Helper()
	resp, err := srv.ListModels(tenantCtx(), connect.NewRequest(&managementv1.ListModelsRequest{Provider: provider, Slot: "planning_voice"}))
	if err != nil {
		t.Fatalf("ListModels(%s, planning_voice): %v", provider, err)
	}
	return resp.Msg.GetModels()
}

// The fast default is first, then the chat catalog in its own order (the chat
// default, the recommended models, the rest sorted) — no id twice.
func TestListModels_PlanningVoicePinsTheFastDefault(t *testing.T) {
	t.Parallel()
	cipher := voiceTestCipher(t)
	store := &fakeVoiceStore{configs: map[storage.Component]storage.ProviderConfig{
		storage.ComponentLLM: savedConfig(t, cipher, storage.ComponentLLM, "anthropic", "test-anthropic-own-key"),
	}}
	srv := NewVoiceServer(store, cipher, nil)
	srv.listAnthropicModels = func(context.Context, string) ([]string, error) { return liveAnthropic, nil }

	want := []string{
		"claude-haiku-5-5", "claude-sonnet-5-5", "claude-opus-5-5", "claude-fable-5-2",
		"claude-haiku-4-5", "claude-opus-4-8", "claude-sonnet-5",
	}
	if got := planningVoiceModels(t, srv, "anthropic"); !reflect.DeepEqual(got, want) {
		t.Errorf("planning voice models = %v\nwant                  %v", got, want)
	}

	// The chat catalog of the same answer keeps the chat default first: the
	// two selects differ in what they suggest, not in what they offer.
	if chat := chatModels(t, srv, "anthropic"); chat[0] != "claude-sonnet-5-5" || len(chat) != len(want) {
		t.Errorf("chat models = %v, want the same ids with claude-sonnet-5-5 first", chat)
	}
}

// The list is fetched with the key a Planning Call would run on: the chat key
// ladder's, so the Planning chat's chat-only key when the chat is on that
// provider — not the voice slot's key.
func TestListModels_PlanningVoiceUsesTheChatKeyLadder(t *testing.T) {
	t.Parallel()
	cipher := voiceTestCipher(t)
	store := &fakeVoiceStore{configs: map[storage.Component]storage.ProviderConfig{
		storage.ComponentChatLLM: savedConfig(t, cipher, storage.ComponentChatLLM, "anthropic", "test-anthropic-chat-only-key"),
		storage.ComponentLLM:     savedConfig(t, cipher, storage.ComponentLLM, "anthropic", "test-anthropic-voice-key"),
	}}
	srv := NewVoiceServer(store, cipher, nil)
	var seen atomic.Value
	srv.listAnthropicModels = func(_ context.Context, apiKey string) ([]string, error) {
		seen.Store(apiKey)
		return nil, nil
	}
	planningVoiceModels(t, srv, "anthropic")
	if got, _ := seen.Load().(string); got != "test-anthropic-chat-only-key" {
		t.Errorf("catalog key = %q, want the chat row's own key", got)
	}
}

// On the Platform Key the catalog offers only priced models: what the screen
// lists is what a planning-voice choice riding that key may store.
func TestListModels_PlanningVoicePlatformKeyOffersOnlyPriced(t *testing.T) {
	t.Parallel()
	srv := NewVoiceServer(&fakeVoiceStore{}, nil, nil)
	srv.lookupEnv = platformKeysSet
	srv.listAnthropicModels = func(context.Context, string) ([]string, error) {
		return append([]string{"claude-opus-4-1", "claude-haiku-4-5-20991231"}, liveAnthropic...), nil
	}

	want := []string{
		"claude-haiku-5-5", "claude-sonnet-5-5", "claude-opus-5-5",
		"claude-haiku-4-5", "claude-opus-4-8", "claude-sonnet-5",
	}
	if got := planningVoiceModels(t, srv, "anthropic"); !reflect.DeepEqual(got, want) {
		t.Errorf("planning voice models = %v\nwant only the priced ids %v", got, want)
	}
}

// A failed listing, and a Tenant with no key it may use, both degrade to the
// priced fallback behind the fast default: never an error, never an unpriced
// suggestion, and no provider call without a key.
func TestListModels_PlanningVoiceFallsBackToPricedList(t *testing.T) {
	t.Parallel()
	wantAnthropic := []string{"claude-haiku-5-5", "claude-sonnet-5-5", "claude-haiku-4-5"}

	t.Run("the live catalog fails", func(t *testing.T) {
		t.Parallel()
		srv := NewVoiceServer(&fakeVoiceStore{}, nil, nil)
		srv.lookupEnv = platformKeysSet
		srv.listAnthropicModels = func(context.Context, string) ([]string, error) {
			return nil, errors.New("anthropic unreachable")
		}
		srv.listModels = func(context.Context, string) ([]string, error) {
			return nil, errors.New("groq unreachable")
		}
		if got := planningVoiceModels(t, srv, "anthropic"); !reflect.DeepEqual(got, wantAnthropic) {
			t.Errorf("anthropic fallback = %v, want %v", got, wantAnthropic)
		}
		if got := planningVoiceModels(t, srv, "groq"); !reflect.DeepEqual(got, []string{"openai/gpt-oss-120b"}) {
			t.Errorf("groq fallback = %v, want the planning-voice default alone", got)
		}
	})
	t.Run("no key the tenant may use", func(t *testing.T) {
		t.Parallel()
		srv := NewVoiceServer(&fakeVoiceStore{}, nil, nil)
		srv.lookupEnv = platformKeysSet
		srv.SetKeyEntitlement(&scriptedEnt{allowed: false})
		srv.listAnthropicModels = func(context.Context, string) ([]string, error) {
			t.Error("the provider was called for a tenant with no key it may use")
			return nil, nil
		}
		if got := planningVoiceModels(t, srv, "anthropic"); !reflect.DeepEqual(got, wantAnthropic) {
			t.Errorf("planning voice models = %v, want the fallback %v", got, wantAnthropic)
		}
	})
}

// The slot adds no provider: a catalog exists only for the providers that
// have one, and a slot the server does not know is still refused.
func TestListModels_PlanningVoiceRejectsWhatItCannotList(t *testing.T) {
	t.Parallel()
	srv := NewVoiceServer(&fakeVoiceStore{}, nil, nil)
	for _, req := range []*managementv1.ListModelsRequest{
		{Provider: "gemini", Slot: "planning_voice"},
		{Provider: "anthropic", Slot: "planning_voice_llm"},
	} {
		if _, err := srv.ListModels(tenantCtx(), connect.NewRequest(req)); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("ListModels(%s, %s): err = %v, want InvalidArgument", req.GetProvider(), req.GetSlot(), err)
		}
	}
}
