package rpc_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1/managementv1connect"
	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/rpc"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// Per-feature fakes for the CampaignServer feature modules (#445). Each fake
// implements exactly ONE per-feature store slice (plus the shared 3-method
// active-campaign resolver via the embedded *fakeActive), so a test composes
// rpc.CampaignStores from only the slices its feature exercises. State fields
// and semantics are carried over from the former 39-method fakeCampaignStore.

// errAny is an opaque storage failure a fake returns to force the Internal path.
var errAny = errors.New("fake storage failure")

// fakeActive is the keyless, deterministic active-campaign resolver every
// feature fake embeds. forUser/forUserErr back the durable /glyphoxa use
// selection the profile-first resolution reads first (#222); campaign is the
// most-recent fallback; campaignsByID backs GetCampaign, the live-first path's
// per-id load (also the management pre-write validation and read-back).
type fakeActive struct {
	campaign   storage.Campaign
	campErr    error
	forUser    storage.Campaign
	forUserErr error

	campaignsByID  map[uuid.UUID]storage.Campaign
	getCampaignErr error

	// resolveTenant records the last tenant id threaded into a scoped resolver read
	// (#473), so a test asserts the ctx tenant reached storage.
	resolveTenant uuid.UUID
}

func newFakeActive() *fakeActive {
	return &fakeActive{campaignsByID: map[uuid.UUID]storage.Campaign{}}
}

// The resolver reads are tenant-scoped (#473). resolveTenant records the LAST
// tenant id the handler threaded down, so a test asserts the ctx tenant reached
// storage; foreignTenant, when set, makes the scoped reads enforce isolation —
// a campaign whose TenantID differs from the requested (non-nil) tenant reads back
// as ErrNotFound, exactly as the real WHERE tenant_id guard would.
func (f *fakeActive) scopedOut(c storage.Campaign, tenantID uuid.UUID) (storage.Campaign, error) {
	f.resolveTenant = tenantID
	if tenantID != uuid.Nil && c.TenantID != uuid.Nil && c.TenantID != tenantID {
		return storage.Campaign{}, storage.ErrNotFound
	}
	return c, nil
}

func (f *fakeActive) GetActiveCampaignInTenant(_ context.Context, tenantID uuid.UUID) (storage.Campaign, error) {
	f.resolveTenant = tenantID
	if f.campErr != nil {
		return storage.Campaign{}, f.campErr
	}
	return f.scopedOut(f.campaign, tenantID)
}

func (f *fakeActive) GetActiveCampaignForUserInTenant(_ context.Context, tenantID uuid.UUID, _ string) (storage.Campaign, error) {
	f.resolveTenant = tenantID
	if f.forUserErr != nil {
		return storage.Campaign{}, f.forUserErr
	}
	if f.forUser.ID == uuid.Nil {
		return storage.Campaign{}, storage.ErrNotFound
	}
	return f.scopedOut(f.forUser, tenantID)
}

func (f *fakeActive) GetCampaignInTenant(_ context.Context, tenantID, id uuid.UUID) (storage.Campaign, error) {
	f.resolveTenant = tenantID
	if f.getCampaignErr != nil {
		return storage.Campaign{}, f.getCampaignErr
	}
	c, ok := f.campaignsByID[id]
	if !ok {
		return storage.Campaign{}, storage.ErrNotFound
	}
	return f.scopedOut(c, tenantID)
}

// setActiveCall records one SetActiveCampaign invocation for assertions (#264).
type setActiveCall struct {
	discordUserID string
	campaignID    uuid.UUID
}

// fakeManagementStore fakes the campaign-management slice (#264): campaignList
// backs ListCampaigns; createdCampaigns records CreateCampaign inputs (created
// rows also land in campaignsByID so a read-back resolves); updatedCampaigns
// records UpdateCampaign inputs; setActiveCalls records SetActiveCampaign
// inputs; allCampaignList backs the archive-inclusive list (#269). The *Err
// hooks force each failure path.
type fakeManagementStore struct {
	*fakeActive

	campaignList      []storage.Campaign
	listCampaignErr   error
	listTenant        uuid.UUID
	createdCampaigns  []storage.NewCampaign
	createCampaignErr error
	updatedCampaigns  []storage.CampaignUpdate
	updateCampaignErr error
	setActiveCalls    []setActiveCall
	setActiveErr      error
	allCampaignList   []storage.Campaign
	listAllErr        error
}

func newFakeManagementStore() *fakeManagementStore {
	return &fakeManagementStore{fakeActive: newFakeActive()}
}

func (f *fakeManagementStore) ListCampaignsInTenant(_ context.Context, tenantID uuid.UUID) ([]storage.Campaign, error) {
	f.listTenant = tenantID
	return f.campaignList, f.listCampaignErr
}

func (f *fakeManagementStore) CreateCampaign(_ context.Context, c storage.NewCampaign) (uuid.UUID, error) {
	if f.createCampaignErr != nil {
		return uuid.Nil, f.createCampaignErr
	}
	f.createdCampaigns = append(f.createdCampaigns, c)
	id := uuid.New()
	// Land the row so CreateCampaign's read-back (GetCampaign) resolves it.
	f.campaignsByID[id] = storage.Campaign{
		ID:         id,
		TenantID:   c.TenantID,
		Name:       c.Name,
		System:     c.System,
		Language:   c.Language,
		RecapStyle: c.RecapStyle,
	}
	return id, nil
}

func (f *fakeManagementStore) UpdateCampaign(_ context.Context, c storage.CampaignUpdate) (storage.Campaign, error) {
	if f.updateCampaignErr != nil {
		return storage.Campaign{}, f.updateCampaignErr
	}
	f.updatedCampaigns = append(f.updatedCampaigns, c)
	existing, ok := f.campaignsByID[c.ID]
	if !ok {
		return storage.Campaign{}, storage.ErrNotFound
	}
	// Tenant scoping (#473): a foreign-tenant update is invisible → ErrNotFound.
	if c.TenantID != uuid.Nil && existing.TenantID != uuid.Nil && existing.TenantID != c.TenantID {
		return storage.Campaign{}, storage.ErrNotFound
	}
	existing.Name = c.Name
	existing.System = c.System
	existing.Language = c.Language
	if c.TapeArmed != nil { // optional: nil leaves it unchanged (COALESCE semantics)
		existing.TapeArmed = *c.TapeArmed
	}
	if c.HighlightBar != nil { // optional, same COALESCE semantics (#632 follow-up)
		existing.HighlightBar = *c.HighlightBar
	}
	if c.HighlightConfirmWindows != nil {
		existing.HighlightConfirmWindows = *c.HighlightConfirmWindows
	}
	if c.RecapStyle != nil {
		existing.RecapStyle = *c.RecapStyle
	}
	if c.SceneDiscordChannelID != nil {
		existing.SceneDiscordChannelID = *c.SceneDiscordChannelID
	}
	f.campaignsByID[c.ID] = existing
	return existing, nil
}

func (f *fakeManagementStore) SetActiveCampaign(_ context.Context, discordUserID string, campaignID uuid.UUID) error {
	if f.setActiveErr != nil {
		return f.setActiveErr
	}
	f.setActiveCalls = append(f.setActiveCalls, setActiveCall{discordUserID: discordUserID, campaignID: campaignID})
	return nil
}

func (f *fakeManagementStore) ListAllCampaignsInTenant(_ context.Context, tenantID uuid.UUID) ([]storage.Campaign, error) {
	f.listTenant = tenantID
	return f.allCampaignList, f.listAllErr
}

// fakeArchiveStore fakes the archive-lifecycle slice (#269) on top of the full
// management fake (the archive panel drives list + archive RPCs through one
// store): archiveCalls/unarchiveCalls/deleteCalls record the ids each handler
// passed; the *Result campaigns are returned on the happy path; the *Err hooks
// force each failure path (e.g. storage.ErrNotFound, storage.ErrNotArchived);
// deleteJobKind/deleteJobPayload capture the DeleteCampaignWithJob enqueue (#308).
type fakeArchiveStore struct {
	*fakeManagementStore

	archiveCalls      []uuid.UUID
	archiveTenant     uuid.UUID
	archiveResult     storage.Campaign
	archiveErr        error
	unarchiveCalls    []uuid.UUID
	unarchiveTenant   uuid.UUID
	unarchiveResult   storage.Campaign
	unarchiveErr      error
	deleteCalls       []uuid.UUID
	deleteTenant      uuid.UUID
	deleteCampaignErr error
	deleteJobKind     string
	deleteJobPayload  []byte

	// notOwned marks campaign ids the ownership check must refuse (a foreign
	// Tenant's campaign); ownershipChecks records every id checked, in order.
	notOwned        map[uuid.UUID]bool
	ownershipChecks []uuid.UUID
}

// GetCampaignInTenant is the archive module's ownership check. An id seeded in
// the embedded store's campaignsByID keeps that store's real tenant scoping; an
// unseeded id is treated as the caller's own campaign unless listed in
// notOwned — so the lifecycle tests need not seed a row they never read.
func (f *fakeArchiveStore) GetCampaignInTenant(ctx context.Context, tenantID, id uuid.UUID) (storage.Campaign, error) {
	f.ownershipChecks = append(f.ownershipChecks, id)
	if f.notOwned[id] {
		return storage.Campaign{}, storage.ErrNotFound
	}
	if _, seeded := f.campaignsByID[id]; seeded {
		return f.fakeManagementStore.GetCampaignInTenant(ctx, tenantID, id)
	}
	return storage.Campaign{ID: id, TenantID: tenantID}, nil
}

func newFakeArchiveStore() *fakeArchiveStore {
	return &fakeArchiveStore{fakeManagementStore: newFakeManagementStore()}
}

func (f *fakeArchiveStore) ArchiveCampaign(_ context.Context, tenantID, id uuid.UUID) (storage.Campaign, error) {
	f.archiveTenant = tenantID
	f.archiveCalls = append(f.archiveCalls, id)
	if f.archiveErr != nil {
		return storage.Campaign{}, f.archiveErr
	}
	return f.archiveResult, nil
}

func (f *fakeArchiveStore) UnarchiveCampaign(_ context.Context, tenantID, id uuid.UUID) (storage.Campaign, error) {
	f.unarchiveTenant = tenantID
	f.unarchiveCalls = append(f.unarchiveCalls, id)
	if f.unarchiveErr != nil {
		return storage.Campaign{}, f.unarchiveErr
	}
	return f.unarchiveResult, nil
}

func (f *fakeArchiveStore) DeleteCampaign(_ context.Context, tenantID, id uuid.UUID) error {
	f.deleteTenant = tenantID
	f.deleteCalls = append(f.deleteCalls, id)
	return f.deleteCampaignErr
}

func (f *fakeArchiveStore) DeleteCampaignWithJob(_ context.Context, tenantID, id uuid.UUID, jobKind string, jobPayload []byte) error {
	f.deleteTenant = tenantID
	f.deleteCalls = append(f.deleteCalls, id)
	if f.deleteCampaignErr != nil {
		// Delete refused inside the tx: nothing committed, so no job is recorded — the
		// real store enqueues in the SAME tx that rolls back.
		return f.deleteCampaignErr
	}
	f.deleteJobKind = jobKind
	f.deleteJobPayload = jobPayload
	return nil
}

// fakeAgentStore fakes the Agent roster/CRUD slice (#71): the agents map backs
// GetAgent/Create/Update/Delete so happy paths round-trip without a database;
// butler/chars back the roster read; the *Err hooks force the failure paths.
// updateAgentCampaign/deleteAgentCampaign record the campaign id the mutations
// were scoped to (#342).
type fakeAgentStore struct {
	*fakeActive

	butler    storage.Agent
	butlerErr error
	chars     []storage.Agent
	charsErr  error

	agents    map[uuid.UUID]storage.Agent
	createErr error
	updateErr error
	deleteErr error
	nextColor int

	updateAgentCampaign uuid.UUID
	deleteAgentCampaign uuid.UUID

	created []storage.NewAgent

	// renames records RenameAgentNode calls (#479); renameErr forces its
	// failure path.
	renames   []agentNodeRename
	renameErr error
}

// agentNodeRename is one recorded RenameAgentNode call (#479).
type agentNodeRename struct {
	campaignID uuid.UUID
	agentID    uuid.UUID
	oldName    string
	newName    string
}

func newFakeAgentStore() *fakeAgentStore {
	return &fakeAgentStore{fakeActive: newFakeActive(), agents: map[uuid.UUID]storage.Agent{}}
}

func (f *fakeAgentStore) GetButler(context.Context, uuid.UUID) (storage.Agent, error) {
	return f.butler, f.butlerErr
}

func (f *fakeAgentStore) CharacterAgents(context.Context, uuid.UUID) ([]storage.Agent, error) {
	return f.chars, f.charsErr
}

func (f *fakeAgentStore) GetAgent(_ context.Context, id uuid.UUID) (storage.Agent, error) {
	a, ok := f.agents[id]
	if !ok {
		return storage.Agent{}, storage.ErrNotFound
	}
	return a, nil
}

func (f *fakeAgentStore) CreateAgent(_ context.Context, a storage.NewAgent) (uuid.UUID, error) {
	if f.createErr != nil {
		return uuid.Nil, f.createErr
	}
	f.created = append(f.created, a)
	id := uuid.New()
	f.agents[id] = storage.Agent{
		ID:           id,
		CampaignID:   a.CampaignID,
		Role:         a.Role,
		Name:         a.Name,
		Title:        a.Title,
		Persona:      a.Persona,
		Voice:        a.Voice,
		AddressOnly:  a.AddressOnly,
		SpeakerColor: f.nextColor,
		Aliases:      a.Aliases,
	}
	f.nextColor++
	return id, nil
}

// CreateAgentWithNPCNode is the transactional create the handler calls (#479);
// the fake has no node table, so it behaves exactly like CreateAgent — the
// node half is covered by the storage integration test.
func (f *fakeAgentStore) CreateAgentWithNPCNode(ctx context.Context, a storage.NewAgent) (uuid.UUID, error) {
	return f.CreateAgent(ctx, a)
}

func (f *fakeAgentStore) RenameAgentNode(_ context.Context, campaignID, agentID uuid.UUID, oldName, newName string) error {
	f.renames = append(f.renames, agentNodeRename{campaignID, agentID, oldName, newName})
	return f.renameErr
}

func (f *fakeAgentStore) UpdateAgent(_ context.Context, u storage.AgentUpdate) (storage.Agent, error) {
	f.updateAgentCampaign = u.CampaignID
	if f.updateErr != nil {
		return storage.Agent{}, f.updateErr
	}
	a, ok := f.agents[u.ID]
	if !ok {
		return storage.Agent{}, storage.ErrNotFound
	}
	a.Name = u.Name
	a.Title = u.Title
	a.Persona = u.Persona
	a.Voice = u.Voice
	// The real UPDATE writes both pins unconditionally (storage.UpdateAgent), so
	// the fake does too — a handler that forgets to carry them erases them.
	a.VoiceProviderConfigID = u.VoiceProviderConfigID
	a.LLMProviderConfigID = u.LLMProviderConfigID
	a.AddressOnly = u.AddressOnly
	a.Aliases = u.Aliases
	f.agents[u.ID] = a
	return a, nil
}

func (f *fakeAgentStore) DeleteAgent(_ context.Context, campaignID, id uuid.UUID) error {
	f.deleteAgentCampaign = campaignID
	if f.deleteErr != nil {
		return f.deleteErr
	}
	if _, ok := f.agents[id]; !ok {
		return storage.ErrNotFound
	}
	delete(f.agents, id)
	return nil
}

// fakeCharacterStore fakes the Player Character slice (#276): characters backs
// List/Update/Delete; charsCreated records CreateCharacter inputs;
// charsListCampaign records the campaign id ListCharacters resolved (scope
// assertion); the *Err hooks force each failure path (e.g. storage.ErrConflict,
// storage.ErrNotFound). charUpdateCampaign/charDeleteCampaign record the
// campaign id the mutations were scoped to (#342).
type fakeCharacterStore struct {
	*fakeActive

	characters        []storage.Character
	charsCreated      []storage.NewCharacter
	charsListCampaign uuid.UUID
	charCreateErr     error
	charListErr       error
	charUpdateErr     error
	charDeleteErr     error

	charUpdateCampaign uuid.UUID
	charDeleteCampaign uuid.UUID

	// The ADR-0066 surface. profiles is the linked entry's body per Character (a
	// Character is linked when its NodeID is valid); journal is every stored
	// Journal Entry. The recorded calls let a test assert what reached storage
	// and under which key; the *Err hooks force each refusal.
	profiles       map[uuid.UUID]string
	journal        []storage.CharacterJournalEntry
	ownUpdates     []storage.OwnCharacterUpdate
	ownUpdateErr   error
	ownConsents    []bool
	standInUpdates []storage.CharacterStandInUpdate
	profileSets    int
	nodeLinks      []uuid.NullUUID
	setNodeErr     error
	journalLimit   int
	journalSpeaker string
}

func newFakeCharacterStore() *fakeCharacterStore {
	return &fakeCharacterStore{fakeActive: newFakeActive(), profiles: map[uuid.UUID]string{}}
}

// find returns the Character with id in the Campaign (a zero CampaignID on the
// fixture matches any Campaign).
func (f *fakeCharacterStore) find(campaignID, id uuid.UUID) *storage.Character {
	for i := range f.characters {
		c := &f.characters[i]
		if c.ID == id && (c.CampaignID == uuid.Nil || c.CampaignID == campaignID) {
			return c
		}
	}
	return nil
}

// findByUser returns the Character a Discord User plays in the Campaign.
func (f *fakeCharacterStore) findByUser(campaignID uuid.UUID, discordUserID string) *storage.Character {
	for i := range f.characters {
		c := &f.characters[i]
		if c.DiscordUserID == discordUserID && c.CampaignID == campaignID {
			return c
		}
	}
	return nil
}

func (f *fakeCharacterStore) GetCharacter(_ context.Context, campaignID, id uuid.UUID) (storage.Character, error) {
	if c := f.find(campaignID, id); c != nil {
		return *c, nil
	}
	return storage.Character{}, storage.ErrNotFound
}

func (f *fakeCharacterStore) GetCharacterByDiscordUser(_ context.Context, campaignID uuid.UUID, discordUserID string) (storage.Character, error) {
	if c := f.findByUser(campaignID, discordUserID); c != nil {
		return *c, nil
	}
	return storage.Character{}, storage.ErrNotFound
}

func (f *fakeCharacterStore) UpdateOwnCharacter(_ context.Context, u storage.OwnCharacterUpdate) (storage.Character, error) {
	if f.ownUpdateErr != nil {
		return storage.Character{}, f.ownUpdateErr
	}
	f.ownUpdates = append(f.ownUpdates, u)
	c := f.findByUser(u.CampaignID, u.DiscordUserID)
	if c == nil {
		return storage.Character{}, storage.ErrNotFound
	}
	if !c.NodeID.Valid && u.Profile != "" {
		return storage.Character{}, storage.ErrCharacterNoEntry
	}
	c.Name, c.Aliases = u.Name, u.Aliases
	if c.NodeID.Valid {
		f.profiles[c.ID] = u.Profile
	}
	return *c, nil
}

func (f *fakeCharacterStore) SetOwnStandInConsent(_ context.Context, campaignID uuid.UUID, discordUserID string, consent bool) (storage.Character, error) {
	c := f.findByUser(campaignID, discordUserID)
	if c == nil {
		return storage.Character{}, storage.ErrNotFound
	}
	f.ownConsents = append(f.ownConsents, consent)
	c.StandInConsent, c.StandInConsentBy = consent, storage.StandInConsentByPlayer
	return *c, nil
}

func (f *fakeCharacterStore) SetCharacterStandIn(_ context.Context, u storage.CharacterStandInUpdate) (storage.Character, error) {
	c := f.find(u.CampaignID, u.ID)
	if c == nil {
		return storage.Character{}, storage.ErrNotFound
	}
	by, allowed := fakeProxyWriter(u.CallerDiscordUserID, *c)
	if u.Consent != nil && *u.Consent && !allowed {
		return storage.Character{}, storage.ErrStandInConsentPlayerOwned
	}
	f.standInUpdates = append(f.standInUpdates, u)
	if u.Voice != nil {
		c.StandInVoice = *u.Voice
	}
	if u.Consent != nil {
		c.StandInConsent, c.StandInConsentBy = *u.Consent, by
	}
	return *c, nil
}

// fakeProxyWriter is storage's proxy rule (storage.proxyWriter), which the real
// store judges under the Character's row lock: the caller's own Character is
// the player's to decide, otherwise the GM acts only for a player with no
// account.
func fakeProxyWriter(caller string, c storage.Character) (by string, allowed bool) {
	switch {
	case caller != "" && caller == c.DiscordUserID:
		return storage.StandInConsentByPlayer, true
	case !c.PlayerHasAccount:
		return storage.StandInConsentByGM, true
	default:
		return storage.StandInConsentByGM, false
	}
}

func (f *fakeCharacterStore) SetCharacterProfile(_ context.Context, campaignID, characterID uuid.UUID, profile, caller string) (storage.Character, error) {
	c := f.find(campaignID, characterID)
	if c == nil {
		return storage.Character{}, storage.ErrNotFound
	}
	if _, allowed := fakeProxyWriter(caller, *c); profile != "" && !allowed {
		return storage.Character{}, storage.ErrCharacterProfilePlayerOwned
	}
	if !c.NodeID.Valid && profile != "" {
		return storage.Character{}, storage.ErrCharacterNoEntry
	}
	f.profileSets++
	f.profiles[c.ID] = profile
	return *c, nil
}

func (f *fakeCharacterStore) SetCharacterNode(_ context.Context, campaignID, characterID uuid.UUID, nodeID uuid.NullUUID) (storage.Character, error) {
	if f.setNodeErr != nil {
		return storage.Character{}, f.setNodeErr
	}
	c := f.find(campaignID, characterID)
	if c == nil {
		return storage.Character{}, storage.ErrNotFound
	}
	f.nodeLinks = append(f.nodeLinks, nodeID)
	if !nodeID.Valid {
		nodeID = uuid.NullUUID{UUID: uuid.New(), Valid: true}
	}
	c.NodeID = nodeID
	return *c, nil
}

func (f *fakeCharacterStore) CharacterProfileBody(_ context.Context, campaignID, characterID uuid.UUID) (string, bool, error) {
	c := f.find(campaignID, characterID)
	if c == nil || !c.NodeID.Valid {
		return "", false, nil
	}
	return f.profiles[c.ID], true, nil
}

func (f *fakeCharacterStore) ListCharacterJournal(_ context.Context, campaignID, characterID uuid.UUID, discordUserID string, limit int) ([]storage.CharacterJournalEntry, error) {
	f.journalLimit, f.journalSpeaker = limit, discordUserID
	var out []storage.CharacterJournalEntry
	for _, e := range f.journal {
		if e.CampaignID == campaignID && e.CharacterID == characterID && (discordUserID == "" || e.DiscordUserID == discordUserID) {
			out = append(out, e)
		}
	}
	return out, nil
}

func (f *fakeCharacterStore) deleteJournal(keep func(storage.CharacterJournalEntry) bool) error {
	for i, e := range f.journal {
		if !keep(e) {
			f.journal = append(f.journal[:i], f.journal[i+1:]...)
			return nil
		}
	}
	return storage.ErrNotFound
}

func (f *fakeCharacterStore) DeleteCharacterJournalEntry(_ context.Context, campaignID, id uuid.UUID) error {
	return f.deleteJournal(func(e storage.CharacterJournalEntry) bool {
		return e.ID != id || e.CampaignID != campaignID
	})
}

func (f *fakeCharacterStore) DeleteOwnJournalEntry(_ context.Context, campaignID uuid.UUID, discordUserID string, id uuid.UUID) error {
	c := f.findByUser(campaignID, discordUserID)
	if c == nil {
		return storage.ErrNotFound
	}
	return f.deleteJournal(func(e storage.CharacterJournalEntry) bool {
		return e.ID != id || e.CampaignID != campaignID || e.DiscordUserID != discordUserID || e.CharacterID != c.ID
	})
}

func (f *fakeCharacterStore) ListCharacters(_ context.Context, campaignID uuid.UUID) ([]storage.Character, error) {
	f.charsListCampaign = campaignID
	return f.characters, f.charListErr
}

func (f *fakeCharacterStore) CreateCharacter(_ context.Context, c storage.NewCharacter) (uuid.UUID, error) {
	if f.charCreateErr != nil {
		return uuid.Nil, f.charCreateErr
	}
	f.charsCreated = append(f.charsCreated, c)
	id := uuid.New()
	f.characters = append(f.characters, storage.Character{
		ID:            id,
		CampaignID:    c.CampaignID,
		Name:          c.Name,
		Aliases:       c.Aliases,
		DiscordUserID: c.DiscordUserID,
		// The real store creates or adopts the Character's entry in the same
		// transaction (ADR-0066).
		NodeID: uuid.NullUUID{UUID: uuid.New(), Valid: true},
	})
	return id, nil
}

func (f *fakeCharacterStore) UpdateCharacter(_ context.Context, u storage.CharacterUpdate) (storage.Character, error) {
	f.charUpdateCampaign = u.CampaignID
	if f.charUpdateErr != nil {
		return storage.Character{}, f.charUpdateErr
	}
	for i := range f.characters {
		if f.characters[i].ID == u.ID {
			f.characters[i].Name = u.Name
			f.characters[i].Aliases = u.Aliases
			f.characters[i].DiscordUserID = u.DiscordUserID
			return f.characters[i], nil
		}
	}
	return storage.Character{}, storage.ErrNotFound
}

func (f *fakeCharacterStore) DeleteCharacter(_ context.Context, campaignID, id uuid.UUID) error {
	f.charDeleteCampaign = campaignID
	if f.charDeleteErr != nil {
		return f.charDeleteErr
	}
	for i := range f.characters {
		if f.characters[i].ID == id {
			f.characters = append(f.characters[:i], f.characters[i+1:]...)
			return nil
		}
	}
	return storage.ErrNotFound
}

// fakeKGNodeStore fakes the KG-Node slice (#126, #131): nodes backs
// ListNodes/Update/Delete; nodesCreated records the storage inputs; the search
// fields record what reached storage (#131) and searchResults is returned
// verbatim so the handler's 1:1 rank-order mapping is asserted; the *Err hooks
// force each failure path. listNodesCampaign/searchNodesCampaign and the
// mutation-campaign fields record the resolved scope (#222/#342).
type fakeKGNodeStore struct {
	*fakeActive

	nodes         []storage.KGNode
	nodesCreated  []storage.NewKGNode
	nodeCreateErr error
	nodeListErr   error
	nodeUpdateErr error
	nodeDeleteErr error

	listNodesCampaign  uuid.UUID
	updateNodeCampaign uuid.UUID
	deleteNodeCampaign uuid.UUID

	searchResults       []storage.KGNode
	searchQuery         string
	searchLimit         int
	searchCalls         int
	searchNodesCampaign uuid.UUID
	nodeSearchErr       error
	publicSearchResults []storage.KGNode
	publicSearchCalls   int

	// aspects is the per-Node Aspect store (#542), keyed by node id; aspectWrites
	// records every ReplaceNodeAspects call so a test can assert the replace-in-full
	// contract (including the empty list that clears the last row).
	aspects           map[uuid.UUID][]storage.KGNodeAspect
	aspectWrites      []replaceAspectsCall
	aspectsCampaign   uuid.UUID
	nodeAspectSaveErr error

	// nodeUpdates records every KGNodeUpdate that reached storage and
	// nodeDeletes every deleted id, so a test can assert the linked-entry rails
	// (ADR-0066) the handler asks for. characterOwners, when non-nil, maps
	// character_id -> bound discord_user_id so UpdateNodeWithAspects enforces
	// the ADR-0066 #746 Aspect-write rail.
	nodeUpdates     []storage.KGNodeUpdate
	nodeDeletes     []uuid.UUID
	characterOwners map[uuid.UUID]string
}

func (f *fakeKGNodeStore) NodeCharacterID(_ context.Context, _, nodeID uuid.UUID) (uuid.NullUUID, error) {
	for _, n := range f.nodes {
		if n.ID == nodeID {
			return n.CharacterID, nil
		}
	}
	return uuid.NullUUID{}, storage.ErrNotFound
}

// replaceAspectsCall is one recorded ReplaceNodeAspects invocation.
type replaceAspectsCall struct {
	nodeID  uuid.UUID
	aspects []storage.NewKGNodeAspect
	known   []uuid.UUID
}

func newFakeKGNodeStore() *fakeKGNodeStore {
	return &fakeKGNodeStore{
		fakeActive: newFakeActive(),
		aspects:    map[uuid.UUID][]storage.KGNodeAspect{},
	}
}

// saveAspects mirrors the store's semantics: a sent row keeps its id and is
// updated in place, a row the caller loaded but no longer sends is deleted, and a
// row the caller never loaded (one a proposal approval appended meanwhile)
// survives after the authored list.
func (f *fakeKGNodeStore) saveAspects(nodeID uuid.UUID, w storage.KGNodeAspectWrite) {
	existing := map[uuid.UUID]bool{}
	for _, a := range f.aspects[nodeID] {
		existing[a.ID] = true
	}
	sent := map[uuid.UUID]bool{}
	for _, r := range w.Rows {
		if r.ID != uuid.Nil && existing[r.ID] {
			sent[r.ID] = true
		}
	}
	removed := map[uuid.UUID]bool{}
	for _, id := range w.Known {
		if existing[id] && !sent[id] {
			removed[id] = true
		}
	}

	saved := make([]storage.KGNodeAspect, 0, len(w.Rows))
	for i, r := range w.Rows {
		id := r.ID
		if id == uuid.Nil || !existing[id] {
			id = uuid.New()
		}
		saved = append(saved, storage.KGNodeAspect{
			ID: id, Position: i, Key: r.Key, Value: r.Value, GMPrivate: r.GMPrivate,
		})
	}
	for _, a := range f.aspects[nodeID] {
		if sent[a.ID] || removed[a.ID] {
			continue
		}
		a.Position = len(saved)
		saved = append(saved, a)
	}
	if len(saved) == 0 {
		delete(f.aspects, nodeID)
		return
	}
	f.aspects[nodeID] = saved
}

func (f *fakeKGNodeStore) CreateNodeWithAspects(_ context.Context, n storage.NewKGNode, in []storage.NewKGNodeAspect) (storage.KGNode, error) {
	if f.nodeCreateErr != nil {
		return storage.KGNode{}, f.nodeCreateErr
	}
	f.nodesCreated = append(f.nodesCreated, n)
	created := storage.KGNode{
		ID:         uuid.New(),
		CampaignID: n.CampaignID,
		Type:       n.Type,
		Name:       n.Name,
		Body:       n.Body,
		GMPrivate:  n.GMPrivate,
	}
	f.nodes = append(f.nodes, created)
	f.aspectsCampaign = n.CampaignID
	f.aspectWrites = append(f.aspectWrites, replaceAspectsCall{nodeID: created.ID, aspects: in})
	if f.nodeAspectSaveErr != nil {
		return storage.KGNode{}, f.nodeAspectSaveErr
	}
	f.saveAspects(created.ID, storage.KGNodeAspectWrite{Rows: in})
	created.Aspects = f.aspects[created.ID]
	return created, nil
}

func (f *fakeKGNodeStore) UpdateNodeWithAspects(_ context.Context, u storage.KGNodeUpdate, w storage.KGNodeAspectWrite) (storage.KGNode, error) {
	f.updateNodeCampaign = u.CampaignID
	f.nodeUpdates = append(f.nodeUpdates, u)
	if f.nodeUpdateErr != nil {
		return storage.KGNode{}, f.nodeUpdateErr
	}
	idx := -1
	for i := range f.nodes {
		if f.nodes[i].ID == u.ID {
			f.nodes[i].Name = u.Name
			f.nodes[i].Body = u.Body
			f.nodes[i].GMPrivate = u.GMPrivate
			idx = i
			break
		}
	}
	if idx < 0 {
		return storage.KGNode{}, storage.ErrNotFound
	}
	updated := f.nodes[idx]
	f.aspectsCampaign = u.CampaignID
	f.aspectWrites = append(f.aspectWrites, replaceAspectsCall{nodeID: u.ID, aspects: w.Rows, known: w.Known})
	if f.nodeAspectSaveErr != nil {
		return storage.KGNode{}, f.nodeAspectSaveErr
	}
	writeAspects := true
	if f.characterOwners != nil && u.ProtectLinked && updated.CharacterID.Valid {
		owner := f.characterOwners[updated.CharacterID.UUID]
		writeAspects = u.CallerDiscordUserID != "" && owner == u.CallerDiscordUserID
	}
	if writeAspects {
		f.saveAspects(u.ID, w)
	}
	updated.Aspects = f.aspects[u.ID]
	return updated, nil
}

var fakeNodeTypeOrder = map[storage.KGNodeType]int{
	storage.KGNodeCharacter:  1,
	storage.KGNodeNPC:        2,
	storage.KGNodeLocation:   3,
	storage.KGNodeFaction:    4,
	storage.KGNodeItem:       5,
	storage.KGNodePlotThread: 6,
	storage.KGNodeNote:       7,
}

func nodeKeyAfter(t storage.KGNodeType, name string, id uuid.UUID, p storage.KGNodePage) bool {
	if p.AfterType == "" {
		return true
	}
	to, po := fakeNodeTypeOrder[t], fakeNodeTypeOrder[p.AfterType]
	if to != po {
		return to > po
	}
	ln, pn := strings.ToLower(name), strings.ToLower(p.AfterName)
	if ln != pn {
		return ln > pn
	}
	return id.String() > p.AfterID.String()
}

func (f *fakeKGNodeStore) ListNodesPage(_ context.Context, campaignID uuid.UUID, p storage.KGNodePage) ([]storage.KGNode, error) {
	f.listNodesCampaign = campaignID
	if f.nodeListErr != nil {
		return nil, f.nodeListErr
	}
	var out []storage.KGNode
	for _, n := range f.nodes {
		if !p.IncludePrivate && n.GMPrivate {
			continue
		}
		if !nodeKeyAfter(n.Type, n.Name, n.ID, p) {
			continue
		}
		out = append(out, n)
		if p.Limit > 0 && len(out) >= p.Limit {
			break
		}
	}
	return out, nil
}

func (f *fakeKGNodeStore) DeleteNode(_ context.Context, campaignID, id uuid.UUID) (string, error) {
	f.deleteNodeCampaign = campaignID
	if f.nodeDeleteErr != nil {
		return "", f.nodeDeleteErr
	}
	for i := range f.nodes {
		if f.nodes[i].ID == id {
			key := f.nodes[i].PortraitBlobKey
			f.nodeDeletes = append(f.nodeDeletes, id)
			f.nodes = append(f.nodes[:i], f.nodes[i+1:]...)
			return key, nil
		}
	}
	return "", storage.ErrNotFound
}

func (f *fakeKGNodeStore) SearchNodes(_ context.Context, campaignID uuid.UUID, query string, limit int) ([]storage.KGNode, error) {
	f.searchCalls++
	f.searchNodesCampaign = campaignID
	f.searchQuery = query
	f.searchLimit = limit
	if f.nodeSearchErr != nil {
		return nil, f.nodeSearchErr
	}
	return f.searchResults, nil
}

// SearchPublicNodes is the public-material search a Campaign Guest without
// wiki.secrets is served from (ADR-0065). It records that the PUBLIC variant
// ran and returns its own scripted results, so a test can tell which of the
// two searches a handler chose.
func (f *fakeKGNodeStore) SearchPublicNodes(_ context.Context, campaignID uuid.UUID, query string, limit int) ([]storage.KGNode, error) {
	f.publicSearchCalls++
	f.searchNodesCampaign = campaignID
	f.searchQuery = query
	f.searchLimit = limit
	if f.nodeSearchErr != nil {
		return nil, f.nodeSearchErr
	}
	return f.publicSearchResults, nil
}

// UpdateEdgeDetails records the relation texture write (#546) and echoes it back.
func (f *fakeKGEdgeStore) UpdateEdgeDetails(_ context.Context, campaignID, id uuid.UUID, note string, disposition int) (storage.KGEdge, error) {
	f.edgeDetailsCampaign = campaignID
	if f.edgeDetailsErr != nil {
		return storage.KGEdge{}, f.edgeDetailsErr
	}
	for i := range f.edges {
		if f.edges[i].ID == id {
			f.edges[i].Note = note
			f.edges[i].Disposition = disposition
			return f.edges[i], nil
		}
	}
	return storage.KGEdge{}, storage.ErrNotFound
}

// setAgentCall records one SetNodeAgent invocation for assertions.
type setAgentCall struct {
	nodeID  uuid.UUID
	agentID uuid.NullUUID
}

// fakeKGEdgeStore fakes the KG-Edge slice (#132): edgesCreated records
// CreateEdge inputs; edgesOut/edgesIn back NodeEdges; setAgentCalls records
// SetNodeAgent inputs; setAgentNode is the happy-path node it returns (with
// AgentID overridden per call); the *Err hooks force each failure path. The
// *Campaign fields record the resolved scope (#342/#356).
type fakeKGEdgeStore struct {
	*fakeActive

	edgesCreated  []storage.NewKGEdge
	edgeCreateErr error
	edgeDeleteErr error
	edgesOut      []storage.KGEdgeWithNodes
	edgesIn       []storage.KGEdgeWithNodes
	nodeEdgesErr  error

	nodeEdgesCampaign  uuid.UUID
	deleteEdgeCampaign uuid.UUID
	setAgentCampaign   uuid.UUID

	// The relation-texture write (#546).
	edges               []storage.KGEdge
	edgeDetailsCampaign uuid.UUID
	edgeDetailsErr      error

	setAgentCalls []setAgentCall
	setAgentNode  storage.KGNode
	setAgentErr   error
}

func newFakeKGEdgeStore() *fakeKGEdgeStore {
	return &fakeKGEdgeStore{fakeActive: newFakeActive()}
}

func (f *fakeKGEdgeStore) CreateEdge(_ context.Context, e storage.NewKGEdge) (storage.KGEdge, error) {
	if f.edgeCreateErr != nil {
		return storage.KGEdge{}, f.edgeCreateErr
	}
	f.edgesCreated = append(f.edgesCreated, e)
	return storage.KGEdge{
		ID:         uuid.New(),
		CampaignID: e.CampaignID,
		FromNodeID: e.FromNodeID,
		ToNodeID:   e.ToNodeID,
		Type:       e.Type,
	}, nil
}

func (f *fakeKGEdgeStore) DeleteEdge(_ context.Context, campaignID, _ uuid.UUID) error {
	f.deleteEdgeCampaign = campaignID
	return f.edgeDeleteErr
}

func (f *fakeKGEdgeStore) NodeEdges(_ context.Context, campaignID, _ uuid.UUID) ([]storage.KGEdgeWithNodes, []storage.KGEdgeWithNodes, error) {
	f.nodeEdgesCampaign = campaignID
	return f.edgesOut, f.edgesIn, f.nodeEdgesErr
}

func (f *fakeKGEdgeStore) SetNodeAgent(_ context.Context, campaignID, nodeID uuid.UUID, agentID uuid.NullUUID) (storage.KGNode, error) {
	f.setAgentCampaign = campaignID
	if f.setAgentErr != nil {
		return storage.KGNode{}, f.setAgentErr
	}
	f.setAgentCalls = append(f.setAgentCalls, setAgentCall{nodeID: nodeID, agentID: agentID})
	n := f.setAgentNode
	n.ID = nodeID
	n.AgentID = agentID
	return n, nil
}

// fakeProposalStore fakes the Knowledge Proposal review slice (#300):
// pendingProposals backs the list read; getProposal/getProposalErr back
// GetPendingKnowledgeProposal; approve/reject record calls and force error
// paths; similarResults/similarErr back SimilarNodes and similarQueryVec
// records the vector it was queried with; the search fields back the fulltext
// fallback of the similarity hint (ADR-0011).
type fakeProposalStore struct {
	*fakeActive

	pendingProposals      []storage.KnowledgeProposal
	listProposalsErr      error
	listProposalsCampaign uuid.UUID
	getProposal           storage.KnowledgeProposal
	getProposalErr        error
	getProposalCampaign   uuid.UUID
	approveErr            error
	approveCalls          []uuid.UUID
	approveCampaign       uuid.UUID
	rejectErr             error
	rejectCalls           []uuid.UUID
	rejectCampaign        uuid.UUID
	similarResults        []storage.KGNode
	similarErr            error
	similarCalls          int
	similarQueryVec       []float32

	searchResults       []storage.KGNode
	searchQuery         string
	searchLimit         int
	searchCalls         int
	searchNodesCampaign uuid.UUID
	nodeSearchErr       error
}

func newFakeProposalStore() *fakeProposalStore {
	return &fakeProposalStore{fakeActive: newFakeActive()}
}

func (f *fakeProposalStore) ListPendingKnowledgeProposalsPage(_ context.Context, campaignID uuid.UUID, p storage.KnowledgeProposalPage) ([]storage.KnowledgeProposal, error) {
	f.listProposalsCampaign = campaignID
	if f.listProposalsErr != nil {
		return nil, f.listProposalsErr
	}
	var out []storage.KnowledgeProposal
	for _, prop := range f.pendingProposals {
		if !p.AfterCreatedAt.IsZero() {
			ct := prop.CreatedAt.UTC()
			at := p.AfterCreatedAt.UTC()
			if ct.Before(at) || (ct.Equal(at) && prop.ID.String() <= p.AfterID.String()) {
				continue
			}
		}
		out = append(out, prop)
		if p.Limit > 0 && len(out) >= p.Limit {
			break
		}
	}
	return out, nil
}

func (f *fakeProposalStore) GetPendingKnowledgeProposal(_ context.Context, campaignID, _ uuid.UUID) (storage.KnowledgeProposal, error) {
	f.getProposalCampaign = campaignID
	if f.getProposalErr != nil {
		return storage.KnowledgeProposal{}, f.getProposalErr
	}
	return f.getProposal, nil
}

func (f *fakeProposalStore) ApproveKnowledgeProposal(_ context.Context, campaignID, id uuid.UUID) error {
	f.approveCampaign = campaignID
	f.approveCalls = append(f.approveCalls, id)
	return f.approveErr
}

func (f *fakeProposalStore) RejectKnowledgeProposal(_ context.Context, campaignID, id uuid.UUID) error {
	f.rejectCampaign = campaignID
	f.rejectCalls = append(f.rejectCalls, id)
	return f.rejectErr
}

func (f *fakeProposalStore) SimilarNodes(_ context.Context, _ uuid.UUID, query []float32, _ int) ([]storage.KGNode, error) {
	f.similarCalls++
	f.similarQueryVec = query
	if f.similarErr != nil {
		return nil, f.similarErr
	}
	return f.similarResults, nil
}

func (f *fakeProposalStore) SearchNodes(_ context.Context, campaignID uuid.UUID, query string, limit int) ([]storage.KGNode, error) {
	f.searchCalls++
	f.searchNodesCampaign = campaignID
	f.searchQuery = query
	f.searchLimit = limit
	if f.nodeSearchErr != nil {
		return nil, f.nodeSearchErr
	}
	return f.searchResults, nil
}

// fakeGrantStore fakes the Tool Grant slice (#117): grants maps agent_id →
// tool_name → config blob (nil = no scope), backing the upsert/delete/list
// round-trip; agents backs the campaign-ownership check's GetAgent (#342/#356);
// the *Err hooks force each failure path.
type fakeGrantStore struct {
	*fakeActive

	agents map[uuid.UUID]storage.Agent

	grants         map[uuid.UUID]map[string]json.RawMessage
	grantListErr   error
	grantUpsertErr error
	grantDeleteErr error
}

func newFakeGrantStore() *fakeGrantStore {
	return &fakeGrantStore{fakeActive: newFakeActive(), agents: map[uuid.UUID]storage.Agent{}}
}

func (f *fakeGrantStore) GetAgent(_ context.Context, id uuid.UUID) (storage.Agent, error) {
	a, ok := f.agents[id]
	if !ok {
		return storage.Agent{}, storage.ErrNotFound
	}
	return a, nil
}

func (f *fakeGrantStore) ListToolGrants(_ context.Context, agentID uuid.UUID) ([]storage.ToolGrant, error) {
	if f.grantListErr != nil {
		return nil, f.grantListErr
	}
	var out []storage.ToolGrant
	for tool, cfg := range f.grants[agentID] {
		out = append(out, storage.ToolGrant{AgentID: agentID, ToolName: tool, Config: cfg})
	}
	return out, nil
}

func (f *fakeGrantStore) UpsertToolGrant(_ context.Context, g storage.NewToolGrant) error {
	if f.grantUpsertErr != nil {
		return f.grantUpsertErr
	}
	if f.grants == nil {
		f.grants = map[uuid.UUID]map[string]json.RawMessage{}
	}
	if f.grants[g.AgentID] == nil {
		f.grants[g.AgentID] = map[string]json.RawMessage{}
	}
	f.grants[g.AgentID][g.ToolName] = g.Config
	return nil
}

func (f *fakeGrantStore) DeleteToolGrant(_ context.Context, agentID uuid.UUID, toolName string) error {
	if f.grantDeleteErr != nil {
		return f.grantDeleteErr
	}
	if _, ok := f.grants[agentID][toolName]; !ok {
		return storage.ErrNotFound
	}
	delete(f.grants[agentID], toolName)
	return nil
}

// liveMgr returns a fakeSessionManager reporting an active Voice Session bound to
// campaignID — the live-first input every CampaignService surface resolves through
// (#222). The Manager enforces single-active, so one live campaign is enough.
func liveMgr(campaignID uuid.UUID) *fakeSessionManager {
	return &fakeSessionManager{active: true, current: storage.VoiceSession{ID: uuid.New(), CampaignID: campaignID}}
}

// campaignClient stands up the CampaignService handler composed from the given
// per-feature stores over an httptest server and returns a Connect-JSON client.
// WithProtoJSON forces the JSON codec on the wire, so this also asserts the RPC
// is reachable over Connect-JSON.
func campaignClient(t *testing.T, stores rpc.CampaignStores) managementv1connect.CampaignServiceClient {
	t.Helper()
	return campaignClientServe(t, rpc.NewCampaignServerWith(stores))
}

// campaignClientWithEmbedder is campaignClient with a wired Embedder so the
// ListSimilarKnowledge vector path (#300) is exercised.
func campaignClientWithEmbedder(t *testing.T, stores rpc.CampaignStores, emb rpc.Embedder) managementv1connect.CampaignServiceClient {
	t.Helper()
	srv := rpc.NewCampaignServerWith(stores)
	srv.SetEmbedder(emb)
	return campaignClientServe(t, srv)
}

// campaignClientAs is campaignClient plus an injected authenticated operator +
// tenant (the auth interceptor stack's resolved principal, ADR-0039) and an
// optional live Voice Session source (so the live-first scope can be
// exercised). A zero user/tenant injects nothing; a nil sessions leaves the
// server with no live source.
func campaignClientAs(t *testing.T, stores rpc.CampaignStores, user storage.User, tenantID uuid.UUID, sessions *fakeSessionManager) managementv1connect.CampaignServiceClient {
	t.Helper()
	srv := rpc.NewCampaignServerWith(stores)
	if sessions != nil {
		srv.SetSessions(sessions)
	}
	inject := connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			if user.DiscordUserID != "" {
				ctx = auth.WithUser(ctx, user)
			}
			if tenantID != uuid.Nil {
				ctx = auth.WithTenant(ctx, tenantID)
			}
			return next(ctx, req)
		}
	})
	return campaignClientServe(t, srv, connect.WithInterceptors(inject))
}

// campaignClientServe mounts an already-composed CampaignServer behind an
// httptest server and returns the Connect-JSON client.
func campaignClientServe(t *testing.T, srv *rpc.CampaignServer, opts ...connect.HandlerOption) managementv1connect.CampaignServiceClient {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle(srv.Handler(opts...))
	s := httptest.NewServer(mux)
	t.Cleanup(s.Close)
	return managementv1connect.NewCampaignServiceClient(
		http.DefaultClient, s.URL, connect.WithProtoJSON(),
	)
}

// fakeKGGraphStore fakes the whole-graph read slice (#534): graphNodes/edges are
// returned verbatim so the handler's 1:1 mapping is asserted, the *Calls counters
// prove the handler makes exactly one read per side, and the *Campaign fields
// record the resolved scope.
type fakeKGGraphStore struct {
	*fakeActive

	graphNodes     []storage.KGGraphNode
	graphNodeErr   error
	graphNodeCalls int
	graphCampaign  uuid.UUID

	edges        []storage.KGEdge
	edgeErr      error
	edgeCalls    int
	edgeCampaign uuid.UUID

	// The GM-initiated duplicate scan (#536): pairs/unembedded are returned
	// verbatim; the recorded floor and limit prove the handler applies a policy
	// rather than letting the client choose one.
	pairs        []storage.KGNodePair
	pairErr      error
	pairCampaign uuid.UUID
	pairFloor    float64
	pairLimit    int
	unembedded   int
}

func (f *fakeKGGraphStore) SimilarNodePairs(_ context.Context, campaignID uuid.UUID, minSimilarity float64, limit int) ([]storage.KGNodePair, error) {
	f.pairCampaign = campaignID
	f.pairFloor = minSimilarity
	f.pairLimit = limit
	return f.pairs, f.pairErr
}

func (f *fakeKGGraphStore) CountUnembeddedNodesInCampaign(_ context.Context, _ uuid.UUID) (int, error) {
	return f.unembedded, nil
}

func newFakeKGGraphStore() *fakeKGGraphStore {
	return &fakeKGGraphStore{fakeActive: newFakeActive()}
}

func (f *fakeKGGraphStore) ListGraphNodesPage(_ context.Context, campaignID uuid.UUID, p storage.KGNodePage) ([]storage.KGGraphNode, error) {
	f.graphNodeCalls++
	f.graphCampaign = campaignID
	if f.graphNodeErr != nil {
		return nil, f.graphNodeErr
	}
	var out []storage.KGGraphNode
	for _, n := range f.graphNodes {
		if !p.IncludePrivate && n.GMPrivate {
			continue
		}
		if !nodeKeyAfter(n.Type, n.Name, n.ID, p) {
			continue
		}
		out = append(out, n)
		if p.Limit > 0 && len(out) >= p.Limit {
			break
		}
	}
	return out, nil
}

func (f *fakeKGGraphStore) ListEdgesForNodes(_ context.Context, campaignID uuid.UUID, nodeIDs []uuid.UUID, includePrivate bool) ([]storage.KGEdge, error) {
	f.edgeCalls++
	f.edgeCampaign = campaignID
	if f.edgeErr != nil {
		return nil, f.edgeErr
	}
	if len(nodeIDs) == 0 {
		return nil, nil
	}
	inPage := make(map[uuid.UUID]struct{}, len(nodeIDs))
	for _, id := range nodeIDs {
		inPage[id] = struct{}{}
	}
	privateNodes := make(map[uuid.UUID]struct{})
	if !includePrivate {
		for _, n := range f.graphNodes {
			if n.GMPrivate {
				privateNodes[n.ID] = struct{}{}
			}
		}
	}
	var out []storage.KGEdge
	for _, e := range f.edges {
		_, fromIn := inPage[e.FromNodeID]
		_, toIn := inPage[e.ToNodeID]
		if !fromIn && !toIn {
			continue
		}
		if _, p := privateNodes[e.FromNodeID]; p {
			continue
		}
		if _, p := privateNodes[e.ToNodeID]; p {
			continue
		}
		out = append(out, e)
	}
	return out, nil
}

// fakeKGPreviewStore fakes the agent-knowledge lens slice (#535): agents backs the
// campaign-scoping check, linked backs the "has a wiki entry" state, and facts is
// the prompt-facing neighbourhood returned verbatim so the handler's use of the
// real renderer is asserted. factCalls proves the facts read does NOT fire for an
// unlinked or foreign Agent.
type fakeKGPreviewStore struct {
	*fakeActive

	agents    map[uuid.UUID]storage.Agent
	linked    map[uuid.UUID]storage.KGNode
	facts     map[uuid.UUID][]storage.KGNode
	factCalls int
	factsErr  error
	linkedErr error

	// The batch roster readiness read (#544).
	agentList []storage.Agent
	agentsErr error
	lastSpoke []storage.AgentLastSpoke
	spokeErr  error
}

func (f *fakeKGPreviewStore) ListAgents(_ context.Context, _ uuid.UUID) ([]storage.Agent, error) {
	return f.agentList, f.agentsErr
}

func (f *fakeKGPreviewStore) LastSpokenByAgent(_ context.Context, _ uuid.UUID) ([]storage.AgentLastSpoke, error) {
	return f.lastSpoke, f.spokeErr
}

func newFakeKGPreviewStore() *fakeKGPreviewStore {
	return &fakeKGPreviewStore{
		fakeActive: newFakeActive(),
		agents:     map[uuid.UUID]storage.Agent{},
		linked:     map[uuid.UUID]storage.KGNode{},
		facts:      map[uuid.UUID][]storage.KGNode{},
	}
}

func (f *fakeKGPreviewStore) GetAgent(_ context.Context, id uuid.UUID) (storage.Agent, error) {
	a, ok := f.agents[id]
	if !ok {
		return storage.Agent{}, storage.ErrNotFound
	}
	return a, nil
}

func (f *fakeKGPreviewStore) AgentLinkedNode(_ context.Context, agentID uuid.UUID) (storage.KGNode, bool, error) {
	if f.linkedErr != nil {
		return storage.KGNode{}, false, f.linkedErr
	}
	n, ok := f.linked[agentID]
	return n, ok, nil
}

func (f *fakeKGPreviewStore) AgentNodeFacts(_ context.Context, agentID uuid.UUID) ([]storage.KGNode, error) {
	f.factCalls++
	if f.factsErr != nil {
		return nil, f.factsErr
	}
	return f.facts[agentID], nil
}

// fakeOrganizeStore fakes the tags-and-boards slice (#543).
type fakeOrganizeStore struct {
	*fakeActive

	tags         map[uuid.UUID][]string
	tagsCampaign uuid.UUID
	tagErr       error
	renamedFrom  string
	renamedTo    string
	// updateBoardErr forces the atomic board save's failure path.
	updateBoardErr error

	boards    []storage.KGBoard
	boardErr  error
	nextBoard int
}

func newFakeOrganizeStore() *fakeOrganizeStore {
	return &fakeOrganizeStore{fakeActive: newFakeActive(), tags: map[uuid.UUID][]string{}}
}

func (f *fakeOrganizeStore) CampaignTags(_ context.Context, _ uuid.UUID) ([]storage.TaggedNode, error) {
	var out []storage.TaggedNode
	for id, tags := range f.tags {
		for _, t := range tags {
			out = append(out, storage.TaggedNode{NodeID: id, Tag: t})
		}
	}
	return out, nil
}

func (f *fakeOrganizeStore) SetNodeTags(_ context.Context, campaignID, nodeID uuid.UUID, tags []string) error {
	f.tagsCampaign = campaignID
	if f.tagErr != nil {
		return f.tagErr
	}
	f.tags[nodeID] = tags
	return nil
}

func (f *fakeOrganizeStore) NodeTags(_ context.Context, _, nodeID uuid.UUID) ([]string, error) {
	return f.tags[nodeID], f.tagErr
}

func (f *fakeOrganizeStore) RenameTag(_ context.Context, _ uuid.UUID, from, to string) error {
	f.renamedFrom, f.renamedTo = from, to
	return f.tagErr
}

func (f *fakeOrganizeStore) ListBoards(_ context.Context, _ uuid.UUID) ([]storage.KGBoard, error) {
	return f.boards, f.boardErr
}

func (f *fakeOrganizeStore) CreateBoard(_ context.Context, campaignID uuid.UUID, name string) (storage.KGBoard, error) {
	if f.boardErr != nil {
		return storage.KGBoard{}, f.boardErr
	}
	f.nextBoard++
	b := storage.KGBoard{ID: uuid.New(), CampaignID: campaignID, Name: name}
	f.boards = append(f.boards, b)
	return b, nil
}

// UpdateBoard applies the rename and the entry list together, as the real
// transaction does — the campaignID IS checked here, because a fake that ignores
// scoping turns every "campaign scoping" assertion into a tautology.
func (f *fakeOrganizeStore) UpdateBoard(_ context.Context, campaignID, id uuid.UUID, name string, nodeIDs []uuid.UUID) error {
	if f.updateBoardErr != nil {
		return f.updateBoardErr
	}
	for i := range f.boards {
		if f.boards[i].ID == id && f.boards[i].CampaignID == campaignID {
			f.boards[i].Name = name
			f.boards[i].NodeIDs = nodeIDs
			return nil
		}
	}
	return storage.ErrNotFound
}

func (f *fakeOrganizeStore) DeleteBoard(_ context.Context, _, id uuid.UUID) error {
	for i := range f.boards {
		if f.boards[i].ID == id {
			f.boards = append(f.boards[:i], f.boards[i+1:]...)
			return nil
		}
	}
	return storage.ErrNotFound
}

// fakeAgentMemoryStore fakes the NPC memory inspection & detachment slice (#902).
type fakeAgentMemoryStore struct {
	*fakeActive

	agents      map[uuid.UUID]storage.Agent
	getAgentErr error

	chunks    []storage.AgentMemoryChunk
	listErr   error
	listCalls int
	listCamp  uuid.UUID
	listAgent uuid.UUID

	detachCount int64
	detachErr   error

	detachChunksCalls  int
	detachChunksCamp   uuid.UUID
	detachChunksAgent  uuid.UUID
	detachChunksIDs    []uuid.UUID
	detachSessionCalls int
	detachSessionCamp  uuid.UUID
	detachSessionAgent uuid.UUID
	detachSessionID    uuid.UUID
	detachAllCalls     int
	detachAllCamp      uuid.UUID
	detachAllAgent     uuid.UUID
}

func newFakeAgentMemoryStore() *fakeAgentMemoryStore {
	return &fakeAgentMemoryStore{
		fakeActive: newFakeActive(),
		agents:     map[uuid.UUID]storage.Agent{},
	}
}

func (f *fakeAgentMemoryStore) GetAgent(_ context.Context, id uuid.UUID) (storage.Agent, error) {
	if f.getAgentErr != nil {
		return storage.Agent{}, f.getAgentErr
	}
	a, ok := f.agents[id]
	if !ok {
		return storage.Agent{}, storage.ErrNotFound
	}
	return a, nil
}

func (f *fakeAgentMemoryStore) ListAgentMemoryChunks(_ context.Context, campaignID, agentID uuid.UUID) ([]storage.AgentMemoryChunk, error) {
	f.listCalls++
	f.listCamp = campaignID
	f.listAgent = agentID
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.chunks, nil
}

func (f *fakeAgentMemoryStore) DetachAgentFromChunks(_ context.Context, campaignID, agentID uuid.UUID, chunkIDs []uuid.UUID) (int64, error) {
	f.detachChunksCalls++
	f.detachChunksCamp = campaignID
	f.detachChunksAgent = agentID
	f.detachChunksIDs = append([]uuid.UUID(nil), chunkIDs...)
	if f.detachErr != nil {
		return 0, f.detachErr
	}
	return f.detachCount, nil
}

func (f *fakeAgentMemoryStore) DetachAgentFromSession(_ context.Context, campaignID, agentID, voiceSessionID uuid.UUID) (int64, error) {
	f.detachSessionCalls++
	f.detachSessionCamp = campaignID
	f.detachSessionAgent = agentID
	f.detachSessionID = voiceSessionID
	if f.detachErr != nil {
		return 0, f.detachErr
	}
	return f.detachCount, nil
}

func (f *fakeAgentMemoryStore) DetachAgentAllMemory(_ context.Context, campaignID, agentID uuid.UUID) (int64, error) {
	f.detachAllCalls++
	f.detachAllCamp = campaignID
	f.detachAllAgent = agentID
	if f.detachErr != nil {
		return 0, f.detachErr
	}
	return f.detachCount, nil
}
