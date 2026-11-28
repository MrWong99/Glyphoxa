package llmcall_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/MrWong99/Glyphoxa/internal/llmcall"
	"github.com/MrWong99/Glyphoxa/internal/observe"
	"github.com/MrWong99/Glyphoxa/pkg/voice/llm"
)

type oneEvent struct{ ev llm.StreamEvent }

func (p oneEvent) Complete(context.Context, llm.Request) (<-chan llm.StreamEvent, error) {
	ch := make(chan llm.StreamEvent, 1)
	ch <- p.ev
	close(ch)
	return ch, nil
}

// A stream error keeps the provider's class through the wrapped error, so a
// caller can tell a refusal from a transient fault; the message is unchanged.
func TestCall_StreamErrorKeepsItsClass(t *testing.T) {
	for _, tc := range []struct {
		class   llm.ErrClass
		refusal bool
	}{
		{llm.ErrClassRefusal, true},
		{llm.ErrClassNone, false},
		{llm.ErrClassToolSyntax, false},
	} {
		c := &llmcall.Caller{
			Ctx:       context.Background(),
			Provider:  oneEvent{llm.StreamEvent{Type: llm.EventError, Err: "boom", ErrClass: tc.class}},
			Rec:       observe.Discard{},
			ErrPrefix: "test",
		}
		_, err := c.Call("s", "u", 8)
		if err == nil || !strings.Contains(err.Error(), "test: llm stream error: boom") {
			t.Fatalf("class %q: err = %v, want the prefixed provider message", tc.class, err)
		}
		if got := llmcall.IsRefusal(err); got != tc.refusal {
			t.Errorf("class %q: IsRefusal = %v, want %v", tc.class, got, tc.refusal)
		}
	}
	if llmcall.IsRefusal(errors.New("refused")) {
		t.Error("IsRefusal is true for an error that carries no class")
	}
}
