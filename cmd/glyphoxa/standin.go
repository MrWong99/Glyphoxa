package main

import (
	"context"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/journal"
	"github.com/MrWong99/Glyphoxa/internal/presence"
	"github.com/MrWong99/Glyphoxa/internal/recall"
	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/standin"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/storage/crypto"
	"github.com/MrWong99/Glyphoxa/internal/wirenpc"
)

// standInStore adapts *storage.Store to the two Stand-in read surfaces
// (ADR-0066): the Manager's [session.StandInStore] and the facts recaller's
// [standin.FactsStore]. Every method is the Store's own except the entry reads,
// which go through the prompt-facing view — so "does this Character have an
// entry a Stand-in may read" and "what does the Stand-in read" are one query,
// and a gm_private entry is absent from both.
type standInStore struct{ *storage.Store }

func (s standInStore) CharacterNode(ctx context.Context, campaignID, characterID uuid.UUID) (storage.KGNode, bool, error) {
	return s.PromptKG().CharacterNode(ctx, campaignID, characterID)
}

func (s standInStore) CharacterEntryReadable(ctx context.Context, campaignID, characterID uuid.UUID) (bool, error) {
	_, ok, err := s.CharacterNode(ctx, campaignID, characterID)
	return ok, err
}

var (
	_ session.StandInStore = standInStore{}
	_ standin.FactsStore   = standInStore{}
)

// standInNotifier posts a Stand-in notice (ADR-0066) into the session's channel
// through the Tenant's standing Discord client, with mentions disabled: the
// notice carries a Character name a player typed.
type standInNotifier struct{ clients *presence.Clients }

// newStandInNotifier returns a TRUE nil interface when there are no standing
// clients (web-only Mode). The Manager reads nil as "cannot announce" and
// refuses the activation; a typed-nil pointer would pass that check and panic
// on the first notice instead.
func newStandInNotifier(clients *presence.Clients) session.StandInNotifier {
	if clients == nil {
		return nil
	}
	return standInNotifier{clients: clients}
}

func (n standInNotifier) NotifyChannel(ctx context.Context, tenantID uuid.UUID, channelID, text string) error {
	channel, err := snowflake.Parse(channelID)
	if err != nil {
		return fmt.Errorf("stand-in notice: channel id %q: %w", channelID, err)
	}
	client, err := n.clients.ClientForTenant(ctx, tenantID)
	if err != nil {
		return fmt.Errorf("stand-in notice: discord client: %w", err)
	}
	if _, err := client.Rest.CreateMessage(channel, standInNoticeMessage(text), rest.WithCtx(ctx)); err != nil {
		return fmt.Errorf("stand-in notice: post: %w", err)
	}
	return nil
}

// standInNoticeMessage is the channel message of a Stand-in notice. The text
// carries a Character name a player typed, so it must ping nobody: a Character
// called "@everyone" is a name, not a mention.
func standInNoticeMessage(text string) discord.MessageCreate {
	return discord.MessageCreate{Content: text, AllowedMentions: wirenpc.NoMentions()}
}

// withMemoryRecall wires one recaller onto both memory seams of the Manager's
// deps: the Agents' campaign-wide recall, and the Stand-ins' — which recall only
// exchanges their own player took part in (ADR-0066). Both boot paths call it,
// so neither can wire the Agents' memory and leave a Stand-in with none.
func withMemoryRecall(deps *session.Deps, recaller *recall.Recaller) {
	deps.Memory = recaller
	deps.StandInMemory = recaller.ForSpeaker
}

// puppetTargets is the roster /say and /direct pick their target from: the
// Campaign's Agents plus its ACTIVE Stand-ins (ADR-0066), which are a target of
// both for as long as they are live. Never hand it to the mute commands — a
// Stand-in is switched off, not muted.
func puppetTargets(store *storage.Store) presence.AgentLister {
	return presence.WithStandIns(store, store)
}

// journalScheduler adapts the durable job enqueuer to the Manager's end-of-
// session hook (ADR-0066), beside [appearanceIndexer]. The Manager only
// ENQUEUES: the model call that writes each player's Journal Entry runs on the
// job runner of the web tier.
type journalScheduler struct{ enqueue jobEnqueuer }

func (j journalScheduler) JournalSession(ctx context.Context, sessionID uuid.UUID) error {
	payload, err := journal.Marshal(sessionID)
	if err != nil {
		return err
	}
	_, err = j.enqueue.store.EnqueueJobAt(ctx, journal.JobKind, payload, 0, time.Now())
	return err
}

// standInCampaigns resolves the Campaign of a live Stand-in for the facts
// recaller. The recaller is a construction-time dep of the Manager, and the
// answer lives in the Manager — so the lookup is bound after the Manager is
// built ([voiceDeps.newManager]). Unbound, it resolves nothing: the recaller
// then reads nothing, which is its answer for any id that is not a live
// Stand-in.
type standInCampaigns struct {
	mgr atomic.Pointer[session.Manager]
}

func (c *standInCampaigns) campaignOf(characterID uuid.UUID) (uuid.UUID, bool) {
	mgr := c.mgr.Load()
	if mgr == nil {
		return uuid.Nil, false
	}
	return mgr.StandInCampaign(characterID)
}

func (c *standInCampaigns) bound() bool { return c.mgr.Load() != nil }

// newManager builds the session Manager over deps and binds the Stand-in
// campaign lookup to it. deps is passed in, not read from vd, because each boot
// path adds its own Mode-specific seams (memory recall) to its copy first. Both
// boot paths construct their Manager here so neither can skip the binding.
func (vd voiceDeps) newManager(store *storage.Store, run session.LoopRunner, cfg wirenpc.Config, cipher *crypto.Cipher, log *slog.Logger, enabled bool, deps session.Deps) *session.Manager {
	mgr := session.NewManager(store, run, cfg, cipher, log, enabled, deps)
	vd.standInCampaigns.mgr.Store(mgr)
	return mgr
}
