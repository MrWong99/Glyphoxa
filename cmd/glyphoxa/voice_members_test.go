package main

import (
	"context"
	"strings"
	"testing"

	"github.com/disgoorg/snowflake/v2"
	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/presence"
)

func TestNewVoiceMemberLister(t *testing.T) {
	t.Parallel()

	tenantID := uuid.New()
	ctx := auth.WithTenant(context.Background(), tenantID)

	t.Run("no live session and empty default channel returns empty without error", func(t *testing.T) {
		t.Parallel()
		listCalled := false
		lister := newVoiceMemberLister(
			func(uuid.UUID) (string, bool) { return "", false },
			func(context.Context, uuid.UUID) (string, error) { return "", nil },
			func(context.Context, uuid.UUID, snowflake.ID) ([]presence.Member, error) {
				listCalled = true
				return nil, nil
			},
		)

		members, err := lister(ctx)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(members) != 0 {
			t.Fatalf("members = %v, want empty", members)
		}
		if listCalled {
			t.Fatal("listMembers must not be called when default voice channel is empty")
		}
	})

	t.Run("no live session and malformed non-empty channel returns parse error", func(t *testing.T) {
		t.Parallel()
		lister := newVoiceMemberLister(
			func(uuid.UUID) (string, bool) { return "", false },
			func(context.Context, uuid.UUID) (string, error) { return "not-a-snowflake", nil },
			func(context.Context, uuid.UUID, snowflake.ID) ([]presence.Member, error) {
				t.Fatal("listMembers must not be called on malformed channel id")
				return nil, nil
			},
		)

		_, err := lister(ctx)
		if err == nil || !strings.Contains(err.Error(), `parse voice channel id "not-a-snowflake"`) {
			t.Fatalf("err = %v, want parse voice channel id error", err)
		}
	})

	t.Run("no live session and valid default channel lists members", func(t *testing.T) {
		t.Parallel()
		const wantChan snowflake.ID = 123456789012345678
		want := []presence.Member{{ID: 42, DisplayName: "Aravel"}}
		var gotChan snowflake.ID
		lister := newVoiceMemberLister(
			func(uuid.UUID) (string, bool) { return "", false },
			func(context.Context, uuid.UUID) (string, error) { return wantChan.String(), nil },
			func(_ context.Context, gotTenant uuid.UUID, ch snowflake.ID) ([]presence.Member, error) {
				if gotTenant != tenantID {
					t.Errorf("tenantID = %v, want %v", gotTenant, tenantID)
				}
				gotChan = ch
				return want, nil
			},
		)

		got, err := lister(ctx)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if gotChan != wantChan {
			t.Fatalf("channel = %v, want %v", gotChan, wantChan)
		}
		if len(got) != 1 || got[0].ID != 42 {
			t.Fatalf("members = %v, want %v", got, want)
		}
	})

	t.Run("live session channel overrides empty default channel", func(t *testing.T) {
		t.Parallel()
		const liveChan snowflake.ID = 987654321098765432
		var gotChan snowflake.ID
		lister := newVoiceMemberLister(
			func(uuid.UUID) (string, bool) { return liveChan.String(), true },
			func(context.Context, uuid.UUID) (string, error) {
				t.Fatal("getDefaultChannel must not be called when a session is live")
				return "", nil
			},
			func(_ context.Context, _ uuid.UUID, ch snowflake.ID) ([]presence.Member, error) {
				gotChan = ch
				return nil, nil
			},
		)

		if _, err := lister(ctx); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if gotChan != liveChan {
			t.Fatalf("channel = %v, want %v", gotChan, liveChan)
		}
	})

	t.Run("missing tenant returns error", func(t *testing.T) {
		t.Parallel()
		lister := newVoiceMemberLister(
			func(uuid.UUID) (string, bool) { return "", false },
			func(context.Context, uuid.UUID) (string, error) { return "", nil },
			func(context.Context, uuid.UUID, snowflake.ID) ([]presence.Member, error) { return nil, nil },
		)

		if _, err := lister(context.Background()); err == nil {
			t.Fatal("expected error when tenant is missing from context")
		}
	})
}
