package presence

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

type fakeClipControl struct {
	active      bool
	tenantID    uuid.UUID
	res         session.ClipResult
	err         error
	lastSeconds int
	hits        int
}

func (f *fakeClipControl) Active(_ context.Context, tenantID uuid.UUID) (storage.VoiceSession, bool, error) {
	if !f.active || tenantID != f.tenantID {
		return storage.VoiceSession{}, false, nil
	}
	return storage.VoiceSession{ID: uuid.New()}, true, nil
}

func (f *fakeClipControl) ClipHighlight(_ context.Context, _ uuid.UUID, seconds int) (session.ClipResult, error) {
	f.hits++
	f.lastSeconds = seconds
	return f.res, f.err
}

func clipIC(tenantID uuid.UUID, resp *fakeResponder, seconds *int) *Interaction {
	opts := fakeOpts{s: map[string]string{}, i: map[string]int{}}
	if seconds != nil {
		opts.i["seconds"] = *seconds
	}
	return &Interaction{guildID: testGuild, userID: operatorID, tenantID: tenantID, opts: opts, resp: resp}
}

func TestClipCommand_SurfaceAndHappyPath(t *testing.T) {
	ctl := &fakeClipControl{active: true, tenantID: tenantA, res: session.ClipResult{Seconds: 45}}
	cmd := ClipCommand(ctl, nil)
	if cmd.Path != "clip" || !cmd.GMOnly {
		t.Fatalf("cmd = (%q, gmOnly=%v), want (clip, true)", cmd.Path, cmd.GMOnly)
	}
	if len(cmd.Options) != 1 || cmd.Options[0].OptionName() != "seconds" {
		t.Fatalf("options = %+v, want single optional seconds int", cmd.Options)
	}

	resp := &fakeResponder{}
	if err := cmd.Handle(context.Background(), clipIC(tenantA, resp, nil)); err != nil {
		t.Fatalf("Handle default: %v", err)
	}
	if ctl.hits != 1 || ctl.lastSeconds != 0 {
		t.Fatalf("hits=%d lastSeconds=%d, want 1/0", ctl.hits, ctl.lastSeconds)
	}
	r := sceneReply(t, resp)
	if !r.ephemeral || !strings.Contains(r.content, "45 seconds") {
		t.Fatalf("reply = %+v, want ephemeral mentioning 45 seconds", r)
	}

	// Explicit seconds argument.
	ctl.res = session.ClipResult{Seconds: 90}
	sec := 90
	resp2 := &fakeResponder{}
	if err := cmd.Handle(context.Background(), clipIC(tenantA, resp2, &sec)); err != nil {
		t.Fatalf("Handle explicit: %v", err)
	}
	if ctl.lastSeconds != 90 {
		t.Fatalf("lastSeconds = %d, want 90", ctl.lastSeconds)
	}
	if !strings.Contains(sceneReply(t, resp2).content, "90 seconds") {
		t.Fatalf("reply missing 90 seconds: %+v", sceneReply(t, resp2))
	}
}

func TestClipCommand_ErrorGuidanceAndPoolFallback(t *testing.T) {
	cases := []struct {
		name     string
		active   bool
		err      error
		wantText string
	}{
		{"no session", false, nil, noSessionReply},
		{"tape disabled", true, session.ErrTapeDisabled, "rollover tape is disabled"},
		{"no audio", true, session.ErrNoConsentedAudio, "No consented audio"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctl := &fakeClipControl{active: tc.active, tenantID: tenantA, err: tc.err}
			cmd := ClipCommand(ctl, nil)
			resp := &fakeResponder{}
			if err := cmd.Handle(context.Background(), clipIC(tenantA, resp, nil)); err != nil {
				t.Fatalf("Handle: %v", err)
			}
			r := sceneReply(t, resp)
			if !r.ephemeral || !strings.Contains(r.content, tc.wantText) {
				t.Errorf("reply = %+v, want ephemeral containing %q", r, tc.wantText)
			}
		})
	}

	// Pool fallback when local manager has no session.
	local := &fakeClipControl{active: false, tenantID: tenantA}
	pool := &fakeClipControl{active: true, tenantID: tenantA, res: session.ClipResult{Seconds: 60}}
	cmd := ClipCommand(local, pool)
	resp := &fakeResponder{}
	if err := cmd.Handle(context.Background(), clipIC(tenantA, resp, nil)); err != nil {
		t.Fatalf("Handle pool: %v", err)
	}
	if pool.hits != 1 || local.hits != 0 {
		t.Fatalf("pool hits=%d local hits=%d, want 1/0", pool.hits, local.hits)
	}
	if !strings.Contains(sceneReply(t, resp).content, "60 seconds") {
		t.Fatalf("pool reply = %+v, want 60 seconds", sceneReply(t, resp))
	}
}
