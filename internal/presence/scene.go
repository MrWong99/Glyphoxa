package presence

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/disgoorg/disgo/discord"
	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// /scene (ADR-0072): the GM switches the running Voice Session to one of the
// Campaign's prepared Scenes, so only that Scene's Character NPCs answer, or
// ends the Scene with "none" so every NPC is present again. The web does the
// same through SessionService.SetScene.
//
// It is GM-only and answered ephemerally, like /where: who is in the room is
// the GM's to reveal. It Defers first, like /standin, because on a split
// deployment the switch relays to the hosting worker and waits for its
// confirmation.

// SceneControl is the live half /scene needs: the Tenant's active session and
// the Scene switch. *session.Manager and *session.IntentControl satisfy it.
type SceneControl interface {
	Active(ctx context.Context, tenantID uuid.UUID) (storage.VoiceSession, bool, error)
	SetScene(ctx context.Context, tenantID uuid.UUID, sceneID string) (session.SceneState, error)
}

var (
	_ SceneControl = (*session.Manager)(nil)
	_ SceneControl = (*session.IntentControl)(nil)
)

// SceneLister is the Campaign's Scene read; *storage.Store satisfies it.
type SceneLister interface {
	ListScenes(ctx context.Context, campaignID uuid.UUID) ([]storage.Scene, error)
	SceneByName(ctx context.Context, campaignID uuid.UUID, name string) (storage.Scene, error)
}

// SceneCommand builds the flat /scene scene:<name> command. pool is the
// claim-plane relay for a session another worker hosts (nil in -mode all),
// the same split /standin makes.
func SceneCommand(mgr SceneControl, scenes SceneLister, pool SceneControl) Command {
	return Command{
		Path:        "scene",
		Description: "Switch the scene, so only its NPCs answer.",
		GMOnly:      true,
		Options: []discord.ApplicationCommandOption{
			discord.ApplicationCommandOptionString{
				Name:         "scene",
				Description:  `The scene to switch to ("none" to end the scene).`,
				Required:     true,
				Autocomplete: true,
			},
		},
		Autocomplete: func(ctx context.Context, ac *Autocomplete) ([]discord.AutocompleteChoice, error) {
			vs, _, active := sceneSession(ctx, mgr, pool, ac.TenantID())
			if !active {
				return nil, nil
			}
			list, err := scenes.ListScenes(ctx, vs.CampaignID)
			if err != nil {
				return nil, err
			}
			_, focused := ac.Focused()
			prefix := strings.ToLower(strings.TrimSpace(focused))
			// "none" first, so ending the Scene is discoverable.
			choices := []discord.AutocompleteChoice{
				discord.AutocompleteChoiceString{Name: "none (end the scene, every NPC is present)", Value: clearKeyword},
			}
			for _, s := range list {
				if prefix != "" && !strings.HasPrefix(strings.ToLower(s.Name), prefix) {
					continue
				}
				choices = append(choices, discord.AutocompleteChoiceString{Name: s.Name, Value: s.Name})
				if len(choices) >= maxAutocompleteChoices {
					break
				}
			}
			return choices, nil
		},
		Handle: func(ctx context.Context, ic *Interaction) error {
			if err := ic.Defer(true); err != nil {
				return fmt.Errorf("presence: defer scene: %w", err)
			}
			vs, ctl, active := sceneSession(ctx, mgr, pool, ic.TenantID())
			if !active {
				return ic.ReplyEphemeral(noSessionReply)
			}
			name := strings.TrimSpace(mustString(ic, "scene"))
			sceneID := ""
			if !strings.EqualFold(name, clearKeyword) {
				sc, err := scenes.SceneByName(ctx, vs.CampaignID, name)
				switch {
				case errors.Is(err, storage.ErrNotFound):
					return ic.ReplyEphemeral(fmt.Sprintf("No scene called %q in this campaign.", name))
				case err != nil:
					return fmt.Errorf("presence: resolve scene: %w", err)
				}
				sceneID = sc.ID.String()
			}
			st, err := ctl.SetScene(ctx, ic.TenantID(), sceneID)
			if errors.Is(err, session.ErrSceneNotFound) {
				return ic.ReplyEphemeral("That scene is no longer in this campaign.")
			}
			if ctl == pool {
				return replyControlOutcome(ic, err, sceneConfirmation(st))
			}
			if err != nil {
				return replyLocalControlError(ic, "scene", err)
			}
			return ic.ReplyEphemeral(sceneConfirmation(st))
		},
	}
}

// sceneSession picks the control that holds the Tenant's session: the local
// Manager when this worker hosts it, else the pool relay.
func sceneSession(ctx context.Context, local, pool SceneControl, tenantID uuid.UUID) (storage.VoiceSession, SceneControl, bool) {
	if vs, active, err := local.Active(ctx, tenantID); err == nil && active {
		return vs, local, true
	}
	if pool == nil {
		return storage.VoiceSession{}, nil, false
	}
	if vs, active, err := pool.Active(ctx, tenantID); err == nil && active {
		return vs, pool, true
	}
	return storage.VoiceSession{}, nil, false
}

// The bounds that keep the confirmation inside one Discord message (2000
// characters): a Scene holds up to 50 NPCs with names of any length, so the
// reply lists the first few, clipped, and counts the rest. The prompt clause
// uses the same two numbers (ADR-0072).
const (
	sceneConfirmNames     = 12
	sceneConfirmNameRunes = 40
)

// sceneConfirmation names who is present after the switch. A relayed switch
// can come back without the Scene's name or with members it could not name
// (the split web tier's naming read failed); the reply then says only what is
// known, and never that nobody is present.
func sceneConfirmation(st session.SceneState) string {
	if st.Active == nil {
		return "The scene has ended. Every NPC is present again."
	}
	sceneName := strings.TrimSpace(st.Active.Name)
	if sceneName == "" {
		return "The scene has been switched."
	}
	sceneName = clipRunes(sceneName, storage.MaxSceneNameRunes)
	names := make([]string, 0, len(st.Active.Members))
	for _, m := range st.Active.Members {
		n := strings.TrimSpace(m.Name)
		if n == "" {
			return fmt.Sprintf("The scene is now %s.", sceneName)
		}
		names = append(names, clipRunes(n, sceneConfirmNameRunes))
	}
	if len(names) == 0 {
		return fmt.Sprintf("The scene is now %s. No NPC is present.", sceneName)
	}
	if more := len(names) - sceneConfirmNames; more > 0 {
		return fmt.Sprintf("The scene is now %s. Present: %s and %d more.",
			sceneName, strings.Join(names[:sceneConfirmNames], ", "), more)
	}
	return fmt.Sprintf("The scene is now %s. Present: %s.", sceneName, joinNames(names))
}

// clipRunes cuts s to at most limit runes, the last one an ellipsis when it
// was cut.
func clipRunes(s string, limit int) string {
	r := []rune(s)
	if len(r) <= limit {
		return s
	}
	return string(r[:limit-1]) + "…"
}

// joinNames lists names as "A", "A and B" or "A, B and C".
func joinNames(names []string) string {
	switch len(names) {
	case 0:
		return ""
	case 1:
		return names[0]
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}
