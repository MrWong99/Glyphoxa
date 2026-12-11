package session_test

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/wirenpc"
	"github.com/MrWong99/Glyphoxa/pkg/voice/agent"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

// fixedLocation is the Party Marker recaller standing in for worldmap.Locator.
type fixedLocation string

func (f fixedLocation) Location(context.Context, string) string { return string(f) }

// promptFixture starts a session whose runner captures the run ctx and the
// voice config, so a test can consult the Location recaller the Repliers get.
type promptFixture struct {
	*sceneFixture
	runCtx context.Context
	loc    agent.LocationRecaller
}

func scenePromptManager(t *testing.T, marker agent.LocationRecaller) *promptFixture {
	t.Helper()
	store := newFakeStore()
	f := &sceneFixture{
		butler: storage.Agent{ID: uuid.New(), Role: storage.AgentRoleButler, Name: "Glyphoxa"},
		bart:   storage.Agent{ID: uuid.New(), Role: storage.AgentRoleCharacter, Name: "Bart"},
		greta:  storage.Agent{ID: uuid.New(), Role: storage.AgentRoleCharacter, Name: "Greta"},
		oz:     storage.Agent{ID: uuid.New(), Role: storage.AgentRoleCharacter, Name: "Oz"},
		scenes: &fakeScenes{scenes: map[uuid.UUID]storage.Scene{}},
		bus:    voiceevent.NewBus(),
	}
	store.agents = []storage.Agent{f.butler, f.bart, f.greta, f.oz}
	f.store = store
	p := &promptFixture{sceneFixture: f}
	var once sync.Once
	ready := make(chan struct{})
	runner := func(ctx context.Context, cfg wirenpc.Config) error {
		once.Do(func() {
			p.runCtx, p.loc = ctx, cfg.Location
			close(ready)
		})
		<-ctx.Done()
		return ctx.Err()
	}
	f.mgr = session.NewManager(store, runner,
		wirenpc.Config{Token: "test-token", Bus: f.bus}, nil, slog.New(slog.DiscardHandler), true,
		session.Deps{Scenes: f.scenes, Location: marker})
	f.tenantID, f.campaignID = startMuteSession(t, f.mgr)
	<-ready
	return p
}

func (p *promptFixture) clause(a storage.Agent) string {
	if p.loc == nil {
		return ""
	}
	return p.loc.Location(p.runCtx, a.ID.String())
}

// TestSceneClause_NoSceneIsTheMarkerClauseUnchanged: without a Scene the slot
// is exactly what the Party Marker recaller returns.
func TestSceneClause_NoSceneIsTheMarkerClauseUnchanged(t *testing.T) {
	p := scenePromptManager(t, fixedLocation("You are in Saltmarsh."))
	if got := p.clause(p.bart); got != "You are in Saltmarsh." {
		t.Fatalf("clause = %q", got)
	}
	empty := scenePromptManager(t, nil)
	if got := empty.clause(empty.bart); got != "" {
		t.Fatalf("no marker, no Scene: clause = %q, want empty", got)
	}
}

// TestSceneClause_MembersLearnTheSceneAndWhoIsWithThem: a member hears the
// Scene's name, its note with whitespace collapsed, the other NPCs present,
// that everyone else is elsewhere, and then the marker clause.
func TestSceneClause_MembersLearnTheSceneAndWhoIsWithThem(t *testing.T) {
	p := scenePromptManager(t, fixedLocation("You are in Saltmarsh."))
	pub := p.scene("The pub", "Loud and\n  smoky", p.bart, p.greta)
	if _, err := p.mgr.SetScene(context.Background(), p.tenantID, pub.ID.String()); err != nil {
		t.Fatalf("SetScene: %v", err)
	}

	got := p.clause(p.bart)
	want := `You are in the scene "The pub". Loud and smoky. Also here: Greta. ` +
		"Every other NPC is elsewhere and cannot hear or answer.\nYou are in Saltmarsh."
	if got != want {
		t.Fatalf("member clause =\n%q\nwant\n%q", got, want)
	}

	alone := p.scene("The cellar", "", p.oz)
	if _, err := p.mgr.SetScene(context.Background(), p.tenantID, alone.ID.String()); err != nil {
		t.Fatalf("SetScene: %v", err)
	}
	if got := p.clause(p.oz); !strings.Contains(got, `You are in the scene "The cellar". No other NPC is here.`) {
		t.Fatalf("lone member clause = %q", got)
	}
}

// TestSceneClause_TheButlerHearsWhoIsPresent: the Butler is never in a Scene
// but is told its name, note and line-up.
func TestSceneClause_TheButlerHearsWhoIsPresent(t *testing.T) {
	p := scenePromptManager(t, nil)
	pub := p.scene("The pub", "Loud.", p.bart, p.greta)
	if _, err := p.mgr.SetScene(context.Background(), p.tenantID, pub.ID.String()); err != nil {
		t.Fatalf("SetScene: %v", err)
	}
	want := `The scene is "The pub". Loud. The NPCs here: Bart and Greta. ` +
		"Every other NPC is elsewhere and cannot hear or answer."
	if got := p.clause(p.butler); got != want {
		t.Fatalf("butler clause =\n%q\nwant\n%q", got, want)
	}
}

// TestSceneClause_FitsTheLocationBound: the longest Scene the caps allow,
// plus a marker clause, stays inside the slot's hard bound, so nothing is cut.
func TestSceneClause_FitsTheLocationBound(t *testing.T) {
	p := scenePromptManager(t, fixedLocation(strings.Repeat("m", 400)))
	sc := storage.Scene{ID: uuid.New(), CampaignID: p.campaignID,
		Name: strings.Repeat("n", storage.MaxSceneNameRunes), Note: strings.Repeat("x", storage.MaxSceneNoteRunes)}
	agents := []storage.Agent{p.bart}
	for range storage.MaxSceneAgents {
		agents = append(agents, storage.Agent{ID: uuid.New(), Role: storage.AgentRoleCharacter, Name: strings.Repeat("a", 200)})
	}
	for _, a := range agents {
		sc.AgentIDs = append(sc.AgentIDs, a.ID)
	}
	p.scenes.put(sc)
	// The roster the switch reads must know the long-named NPCs too.
	p.setAgents(append([]storage.Agent{p.butler}, agents...))
	if _, err := p.mgr.SetScene(context.Background(), p.tenantID, sc.ID.String()); err != nil {
		t.Fatalf("SetScene: %v", err)
	}
	got := p.clause(p.bart)
	if n := len([]rune(got)); n > agent.MaxLocationChars {
		t.Fatalf("clause is %d runes, over the %d bound", n, agent.MaxLocationChars)
	}
	if !strings.HasSuffix(got, "Every other NPC is elsewhere and cannot hear or answer.\n"+strings.Repeat("m", 160)+"…") {
		t.Fatalf("clause tail = %q", got[len(got)-300:])
	}
}
