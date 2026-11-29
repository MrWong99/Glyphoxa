package presence

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// chanSink receives the (asynchronous) slash-command audit events.
type chanSink chan storage.AuditEvent

func (c chanSink) Record(_ context.Context, e storage.AuditEvent) { c <- e }

func nextEvent(t *testing.T, c chanSink) storage.AuditEvent {
	t.Helper()
	select {
	case e := <-c:
		return e
	case <-time.After(2 * time.Second):
		t.Fatal("no audit event recorded")
		return storage.AuditEvent{}
	}
}

// Every dispatched slash command is recorded with who ran it, in which Guild
// and Tenant, and how it ended — refusals and failures included.
func TestDispatchRecordsAuditEvents(t *testing.T) {
	sink := make(chanSink, 4)
	reg := testRegistry(testGuild, operatorID)
	reg.SetAudit(sink)
	reg.Register(Command{Path: "glyphoxa ok", Handle: func(_ context.Context, ic *Interaction) error {
		return ic.ReplyEphemeral("done")
	}})
	reg.Register(Command{Path: "glyphoxa boom", Handle: func(context.Context, *Interaction) error {
		return errors.New("kaput")
	}})
	reg.Register(Command{Path: "glyphoxa gm", GMOnly: true, Handle: func(context.Context, *Interaction) error {
		t.Error("a GM-only command ran for a non-GM")
		return nil
	}})

	reg.dispatch(context.Background(), "glyphoxa ok", &Interaction{guildID: testGuild, userID: operatorID, resp: &fakeResponder{}})
	e := nextEvent(t, sink)
	if e.Source != storage.AuditSourceDiscord || e.Action != "/glyphoxa ok" || e.Outcome != storage.AuditOutcomeOK ||
		e.ActorDiscordID != operatorID || e.TenantID == nil || *e.TenantID != tenantA || e.Targets["guild_id"] != testGuild {
		t.Errorf("ok event = %+v", e)
	}

	reg.dispatch(context.Background(), "glyphoxa boom", &Interaction{guildID: testGuild, userID: operatorID, resp: &fakeResponder{}})
	if e := nextEvent(t, sink); e.Outcome != "error" {
		t.Errorf("failing handler outcome = %q, want error", e.Outcome)
	}

	reg.dispatch(context.Background(), "glyphoxa gm", &Interaction{guildID: testGuild, userID: "222222222222", resp: &fakeResponder{}})
	if e := nextEvent(t, sink); e.Outcome != "denied" || e.ActorDiscordID != "222222222222" || e.TenantID != nil {
		t.Errorf("refused event = %+v, want denied for the non-GM with no Tenant", e)
	}
}
