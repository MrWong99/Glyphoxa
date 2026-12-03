package auth_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// The Stack enforces the Field Caps (ADR-0069) inside the policy interceptor:
// an over-cap request never reaches its handler, and the refusal is audited
// like any other handler outcome.
func TestStack_FieldCapRefusalIsAudited(t *testing.T) {
	t.Parallel()
	u := storage.User{ID: uuid.New(), DiscordUserID: "777", Name: "Ilse Brandt", Role: "operator"}
	sink := &recordingSink{}
	renamer := &fakeRenamer{}
	client := auditedAuthClient(t, u, &fakeWorkspaces{ws: storage.Workspace{TenantID: uuid.New()}}, renamer, sink)

	_, err := client.RenameTenant(context.Background(), signedIn(&managementv1.RenameTenantRequest{Name: strings.Repeat("n", 257)}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("RenameTenant over cap = %v, want invalid_argument", err)
	}
	var ce *connect.Error
	if !errors.As(err, &ce) || ce.Meta().Get("Glyphoxa-Error-Reason") != "field_too_long" {
		t.Fatalf("err = %v, want reason field_too_long", err)
	}
	if renamer.gotName != "" {
		t.Fatal("handler ran for an over-cap request")
	}
	got := sink.all()
	if len(got) != 1 || got[0].Outcome != connect.CodeInvalidArgument.String() {
		t.Fatalf("events = %+v, want one invalid_argument", got)
	}
}

// The edge cap on a Tenant name sits above the handler's own 200-character
// cap (ADR-0069: an edge cap is never below a handler's), so a name the
// handler accepts passes the Stack untouched.
func TestStack_TenantNameAtHandlerCapReachesHandler(t *testing.T) {
	t.Parallel()
	u := storage.User{ID: uuid.New(), DiscordUserID: "778", Name: "Ilse Brandt", Role: "operator"}
	renamer := &fakeRenamer{}
	client := auditedAuthClient(t, u, &fakeWorkspaces{ws: storage.Workspace{TenantID: uuid.New()}}, renamer, &recordingSink{})

	name := strings.Repeat("n", 200)
	if _, err := client.RenameTenant(context.Background(), signedIn(&managementv1.RenameTenantRequest{Name: name})); err != nil {
		t.Fatalf("RenameTenant(200 runes) = %v, want accepted", err)
	}
	if renamer.gotName != name {
		t.Fatalf("handler got %d runes, want the 200-rune name", len(renamer.gotName))
	}
}
