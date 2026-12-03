package auth_test

// The Campaign Scope (#692): a request may name the Campaign it acts on. The
// policy interceptor extracts it once; internal/rpc validates it once.

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/auth"
)

func TestCampaignScope_ContextRoundTrip(t *testing.T) {
	t.Parallel()

	// No holder: nothing requested, noting is a no-op.
	bare := context.Background()
	if _, ok := auth.RequestedCampaign(bare); ok {
		t.Fatal("RequestedCampaign on a bare ctx = ok, want ambient")
	}
	auth.NoteResolvedCampaign(bare, uuid.New()) // must not panic

	// Ambient holder: present, but nothing requested.
	ambient := auth.NewCampaignScope(uuid.Nil)
	if ambient.Explicit() {
		t.Fatal("ambient scope reports Explicit")
	}
	actx := auth.WithCampaignScope(bare, ambient)
	if _, ok := auth.RequestedCampaign(actx); ok {
		t.Fatal("RequestedCampaign on an ambient holder = ok, want ambient")
	}
	if _, ok := ambient.Resolved(); ok {
		t.Fatal("Resolved before any Note = ok")
	}
	walked := uuid.New()
	auth.NoteResolvedCampaign(actx, walked)
	if got, ok := ambient.Resolved(); !ok || got != walked {
		t.Fatalf("Resolved = %v, %v; want %v, true", got, ok, walked)
	}

	// Explicit holder: the requested id rides the ctx.
	want := uuid.New()
	explicit := auth.NewCampaignScope(want)
	if !explicit.Explicit() {
		t.Fatal("explicit scope reports !Explicit")
	}
	ectx := auth.WithCampaignScope(bare, explicit)
	if got, ok := auth.RequestedCampaign(ectx); !ok || got != want {
		t.Fatalf("RequestedCampaign = %v, %v; want %v, true", got, ok, want)
	}
	auth.NoteResolvedCampaign(ectx, want)
	if got, ok := explicit.Resolved(); !ok || got != want {
		t.Fatalf("Resolved = %v, %v; want %v, true", got, ok, want)
	}
}
