package rpc

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/internal/presence"
	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/pkg/tool"
)

// Table Actions (ADR-0070): the web form of the Slash Commands that had no RPC.
// RollDice is `/roll`, Say is `/say`, Direct is `/direct`, SetPartyMarker is
// `/where`, and SpeakRecap / PostRecap are the voiced and the public delivery
// of `/glyphoxa recap`. Each one drives the SAME seam its Slash Command drives
// (the Dice Tool, the session control surface, the Party Marker store), so the
// two surfaces cannot drift apart.
//
// All six are GM-only (the guest gate) and state-changing: CSRF-checked,
// audited and rate-limited. Say, Direct and SpeakRecap act on the live Voice
// Session, which in a split deployment lives in the voice worker: there the
// control surface is the claim-plane relay, and an unconfirmed relay answers
// CodeUnavailable with the reason control_pending.
//
// PRIVACY: the Say text, the Direct note and the Recap text are payload. No
// handler here passes one to the logger or puts one into an error message, and
// the Audit Trail records identifier fields only (audit.Targets).

// PuppetControl is the live-session seam of Say, Direct and SpeakRecap;
// *session.Manager and *session.IntentControl both satisfy it.
type PuppetControl interface {
	// SayAs has the Agent or active Stand-in agentID speak text verbatim in
	// tenantID's live Voice Session.
	SayAs(ctx context.Context, tenantID uuid.UUID, agentID, text string) error
	// DirectAs sets (non-empty text) or clears (empty text) the GM Directive of
	// the Agent or active Stand-in agentID; turns bounds how many committed
	// replies it lasts (0 = until cleared).
	DirectAs(ctx context.Context, tenantID uuid.UUID, agentID, text string, turns int) error
	// SpeakAsButler has the session Campaign's Butler speak text verbatim.
	SpeakAsButler(ctx context.Context, tenantID uuid.UUID, text string) error
}

// PuppetRoster lists the puppet targets of a Campaign: its Agents plus its
// active Stand-ins (presence.WithStandIns), each Stand-in presented as a
// Character NPC carrying its Character's id and Stand-in voice.
type PuppetRoster interface {
	ListAgents(ctx context.Context, campaignID uuid.UUID) ([]storage.Agent, error)
}

// PartyMarkerStore is the storage the Party Marker handlers use;
// *storage.Store satisfies it.
type PartyMarkerStore interface {
	GetPartyMarker(ctx context.Context, campaignID, sessionID uuid.UUID) (storage.PartyMarker, error)
	SetPartyMarker(ctx context.Context, campaignID, sessionID uuid.UUID, mapID, pinID uuid.NullUUID, x, y *float64) error
	GetMap(ctx context.Context, campaignID, id uuid.UUID) (storage.CampaignMap, error)
	GetPin(ctx context.Context, campaignID, id uuid.UUID) (storage.MapPin, error)
}

// RecapPoster posts Recap text to a text channel of the linked guild on behalf
// of the Discord user discordUserID, who must be a member of that guild at the
// time of the call ([ErrNotGuildMember] otherwise); *DeploymentSharer satisfies
// it. posted is the number of messages that reached the channel, also when err
// is non-nil.
type RecapPoster interface {
	PostText(ctx context.Context, discordUserID, channelID, text string) (posted int, err error)
}

// compile-time proofs the production types satisfy the Table Action seams.
var (
	_ PuppetControl    = (*session.Manager)(nil)
	_ PuppetControl    = (*session.IntentControl)(nil)
	_ PartyMarkerStore = (*storage.Store)(nil)
	_ RecapPoster      = (*DeploymentSharer)(nil)
)

// SetDice wires the Dice Tool RollDice rolls with: the one roller `/roll` and
// the Agents' tool-use loop share (ADR-0028). Unwired, RollDice reports
// CodeUnimplemented.
func (s *SessionServer) SetDice(d *tool.Dice) { s.dice = d }

// SetPuppetry wires the live-session control surface of Say, Direct and
// SpeakRecap, and the roster Say checks its target against. Unwired, the three
// report CodeUnimplemented.
func (s *SessionServer) SetPuppetry(ctl PuppetControl, roster PuppetRoster) {
	s.puppets = ctl
	s.puppetRoster = roster
}

// SetPartyMarkers wires the Party Marker store behind SetPartyMarker and the
// marker GetSession reports. Unwired, SetPartyMarker reports CodeUnimplemented
// and GetSession reports no marker.
func (s *SessionServer) SetPartyMarkers(store PartyMarkerStore) { s.partyMarkers = store }

// SetRecapPoster wires the Discord text post behind PostRecap. Unwired,
// PostRecap reports CodeUnimplemented.
func (s *SessionServer) SetRecapPoster(p RecapPoster) { s.recapPoster = p }

// errActionUnwired is the CodeUnimplemented answer of a Table Action whose seam
// was not wired (web-standalone tests, a build without the feature), the
// sharingEnabled shape.
func errActionUnwired(what string) error {
	return connect.NewError(connect.CodeUnimplemented, errors.New(what+" is not enabled on this server"))
}

// errNoActiveSession is the one wording every Table Action gives when the
// Tenant has no live Voice Session.
func errNoActiveSession() error {
	return reasonErr(connect.CodeFailedPrecondition, reasonNoActiveSession, "no active voice session")
}

// controlErr maps a failure of the three relayed live controls (Say, Direct,
// SpeakRecap) onto its Connect code and reason. An unconfirmed relay is
// CodeUnavailable with control_pending: the control may still happen, so the
// message does not invite a retry. Anything unclassified is logged under op
// and answered with a static CodeInternal. err is the control surface's own
// error and carries no text or note; neither is ever passed in here.
func (s *SessionServer) controlErr(op string, err error) error {
	switch {
	case errors.Is(err, session.ErrSplitMode):
		return connect.NewError(connect.CodeFailedPrecondition, errSplitMode)
	case errors.Is(err, session.ErrControlPending):
		return reasonErr(connect.CodeUnavailable, reasonControlPending, "the voice worker has not confirmed yet")
	case errors.Is(err, session.ErrNoActiveSession):
		return errNoActiveSession()
	case errors.Is(err, session.ErrAgentNotInCampaign):
		return connect.NewError(connect.CodeNotFound, errors.New("agent not found"))
	case errors.Is(err, session.ErrButlerVoiceless):
		return errButlerVoiceless()
	default:
		return internalErr(s.log, op+" failed", err)
	}
}

// errButlerVoiceless refuses a voiced Recap the Butler cannot speak.
func errButlerVoiceless() error {
	return reasonErr(connect.CodeFailedPrecondition, reasonButlerVoiceless, "the Butler has no voice yet")
}

// activeSession reads tenantID's live Voice Session for a handler that needs
// its Campaign before it acts. No live session is the no_active_session
// refusal; a failed read is logged under op and answered CodeInternal.
func (s *SessionServer) activeSession(ctx context.Context, op string, tenantID uuid.UUID) (storage.VoiceSession, error) {
	vs, active, err := s.mgr.Active(ctx, tenantID)
	if err != nil {
		return storage.VoiceSession{}, internalErr(s.log, op+": read active session failed", err)
	}
	if !active {
		return storage.VoiceSession{}, errNoActiveSession()
	}
	return vs, nil
}

// RollDice rolls an NdM dice expression with the Dice Tool (ADR-0028): the
// parser and the roller `/roll` uses, so the grammar and the bounds are the
// same on both surfaces. The result goes to the caller only. It needs neither
// a Voice Session nor a Campaign, so it resolves neither: campaign_id is on the
// request for the Campaign Scope contract alone. An expression that is not NdM
// is CodeInvalidArgument with the reason dice_invalid; a count outside 1..100
// or sides outside 2..1000 is CodeInvalidArgument with dice_out_of_range.
func (s *SessionServer) RollDice(
	ctx context.Context,
	req *connect.Request[managementv1.RollDiceRequest],
) (*connect.Response[managementv1.RollDiceResponse], error) {
	if _, err := s.tenant(ctx); err != nil {
		return nil, err
	}
	if s.dice == nil {
		return nil, errActionUnwired("rolling dice")
	}

	count, sides, err := tool.ParseDiceExpr(req.Msg.GetExpression())
	switch {
	case errors.Is(err, tool.ErrDiceRange):
		return nil, errDiceOutOfRange() // digits too large to be a count or a side
	case err != nil:
		return nil, reasonErr(connect.CodeInvalidArgument, reasonDiceInvalid,
			"use NdM like 2d6 (N optional, e.g. d20)")
	}
	rolls, total, err := s.dice.Roll(count, sides)
	switch {
	case errors.Is(err, tool.ErrDiceRange):
		return nil, errDiceOutOfRange()
	case err != nil:
		return nil, internalErr(s.log, "RollDice: roll failed", err)
	}

	// The bounds Roll enforces (100 dice of at most 1000 sides) keep every
	// number below far inside int32.
	out := make([]int32, len(rolls))
	for i, r := range rolls {
		out[i] = int32(r) //nolint:gosec // 1..1000 by Roll's bounds
	}
	return connect.NewResponse(&managementv1.RollDiceResponse{
		Count: int32(count), //nolint:gosec // 1..100 by Roll's bounds
		Sides: int32(sides), //nolint:gosec // 2..1000 by Roll's bounds
		Rolls: out,
		Total: int32(total), //nolint:gosec // at most 100*1000 by Roll's bounds
	}), nil
}

// errDiceOutOfRange refuses a well-formed roll outside the Dice Tool's bounds.
func errDiceOutOfRange() error {
	return reasonErr(connect.CodeInvalidArgument, reasonDiceOutOfRange,
		"roll between 1 and 100 dice with 2 to 1000 sides each")
}

// Say has one Agent, or the Stand-in of one Character, speak the text verbatim
// in the live Voice Session: the web form of `/say` (ADR-0010).
//
// The control surface itself accepts ANY Agent of the Campaign, the Butler and
// a voiceless NPC included (the Butler reaches it through SpeakAsButler), so
// the two refusals `/say` makes before it are made here too, against the same
// roster: the Butler is no puppet target (CodeNotFound, like an unknown id),
// and a target with no voice is refused (agent_voiceless) rather than handed a
// line the room would never hear. The text is never logged.
func (s *SessionServer) Say(
	ctx context.Context,
	req *connect.Request[managementv1.SayRequest],
) (*connect.Response[managementv1.SayResponse], error) {
	tenantID, err := s.tenant(ctx)
	if err != nil {
		return nil, err
	}
	if s.puppets == nil || s.puppetRoster == nil {
		return nil, errActionUnwired("puppeteering")
	}
	agentID, err := uuid.Parse(req.Msg.GetAgentId())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("agent_id must be a UUID"))
	}
	text := strings.TrimSpace(req.Msg.GetText())
	if text == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("text must not be empty"))
	}
	if err := s.requireSessionInScope(ctx, tenantID); err != nil {
		return nil, err
	}
	vs, err := s.activeSession(ctx, "Say", tenantID)
	if err != nil {
		return nil, err
	}

	notFound := connect.NewError(connect.CodeNotFound, errors.New("agent not found"))
	roster, err := s.puppetRoster.ListAgents(ctx, vs.CampaignID)
	if err != nil {
		return nil, internalErr(s.log, "Say: list puppet targets failed", err, "campaign_id", vs.CampaignID)
	}
	var target *storage.Agent
	for i := range roster {
		if roster[i].ID == agentID {
			target = &roster[i]
			break
		}
	}
	if target == nil || target.Role == storage.AgentRoleButler {
		return nil, notFound
	}
	if !presence.HasVoice(*target) {
		return nil, reasonErr(connect.CodeFailedPrecondition, reasonAgentVoiceless, "this agent has no voice yet")
	}

	// The canonical lower-case form: it is the target's id on the voice plane.
	if err := s.puppets.SayAs(ctx, tenantID, agentID.String(), text); err != nil {
		return nil, s.controlErr("Say", err)
	}
	return connect.NewResponse(&managementv1.SayResponse{}), nil
}

// Direct sets or clears the GM Directive of one Agent, or of the Stand-in of
// one Character, in the live Voice Session: the web form of `/direct`
// (ADR-0059). An empty note clears it, and then turns means nothing and is
// sent as 0. The control surface validates the target itself (a foreign or
// unknown id and the Butler are all "agent not found"), so no roster is read
// here. The note is never persisted, never logged and never part of an error.
func (s *SessionServer) Direct(
	ctx context.Context,
	req *connect.Request[managementv1.DirectRequest],
) (*connect.Response[managementv1.DirectResponse], error) {
	tenantID, err := s.tenant(ctx)
	if err != nil {
		return nil, err
	}
	if s.puppets == nil {
		return nil, errActionUnwired("directing")
	}
	agentID, err := uuid.Parse(req.Msg.GetAgentId())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("agent_id must be a UUID"))
	}
	note := strings.TrimSpace(req.Msg.GetNote())
	turns := int(req.Msg.GetTurns())
	if turns < 0 || turns > presence.DirectMaxTurns {
		return nil, connect.NewError(connect.CodeInvalidArgument,
			fmt.Errorf("turns must be between 0 and %d", presence.DirectMaxTurns))
	}
	if note == "" {
		turns = 0
	}
	if err := s.requireSessionInScope(ctx, tenantID); err != nil {
		return nil, err
	}

	if err := s.puppets.DirectAs(ctx, tenantID, agentID.String(), note, turns); err != nil {
		return nil, s.controlErr("Direct", err)
	}
	return connect.NewResponse(&managementv1.DirectResponse{}), nil
}

// SetPartyMarker places the Party Marker of the live Voice Session on a Map,
// optionally at one of its Pins, or takes the party off the map: the web form
// of `/where` (ADR-0060). It answers with the marker as it now stands.
//
// The store's write verifies in SQL that the Map and the Pin belong to the
// session's Campaign and answers one ErrNotFound for a foreign Map, a foreign
// Pin and a session that is gone alike. So the Map and the Pin are read first,
// which names the two "not found" answers, and a NotFound from the write
// itself can then only mean the session ended meanwhile.
func (s *SessionServer) SetPartyMarker(
	ctx context.Context,
	req *connect.Request[managementv1.SetPartyMarkerRequest],
) (*connect.Response[managementv1.SetPartyMarkerResponse], error) {
	tenantID, err := s.tenant(ctx)
	if err != nil {
		return nil, err
	}
	if s.partyMarkers == nil {
		return nil, errActionUnwired("the party marker")
	}
	mapID, err := parseOptionalUUID(req.Msg.GetMapId())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("map_id must be a UUID"))
	}
	pinID, err := parseOptionalUUID(req.Msg.GetPinId())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("pin_id must be a UUID"))
	}
	if pinID.Valid && !mapID.Valid {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("pin_id needs the map_id of its map"))
	}
	if err := s.requireSessionInScope(ctx, tenantID); err != nil {
		return nil, err
	}
	vs, err := s.activeSession(ctx, "SetPartyMarker", tenantID)
	if err != nil {
		return nil, err
	}

	// placed is the marker as the validated rows describe it: the answer when
	// the read-back below fails.
	var placed storage.PartyMarker
	if mapID.Valid {
		m, merr := s.partyMarkers.GetMap(ctx, vs.CampaignID, mapID.UUID)
		if errors.Is(merr, storage.ErrNotFound) {
			return nil, connect.NewError(connect.CodeNotFound, errors.New("map not found"))
		}
		if merr != nil {
			return nil, internalErr(s.log, "SetPartyMarker: load map failed", merr, "map_id", mapID.UUID)
		}
		placed = storage.PartyMarker{MapID: mapID, MapName: m.Name, MapGMPrivate: m.GMPrivate}
	}
	if pinID.Valid {
		p, perr := s.partyMarkers.GetPin(ctx, vs.CampaignID, pinID.UUID)
		if errors.Is(perr, storage.ErrNotFound) || (perr == nil && p.MapID != mapID.UUID) {
			return nil, connect.NewError(connect.CodeNotFound, errors.New("pin not found"))
		}
		if perr != nil {
			return nil, internalErr(s.log, "SetPartyMarker: load pin failed", perr, "pin_id", pinID.UUID)
		}
		placed.PinID = pinID
		placed.PinLabel = p.Label()
		placed.PinHidden = p.Hidden()
	}

	err = s.partyMarkers.SetPartyMarker(ctx, vs.CampaignID, vs.ID, mapID, pinID, nil, nil)
	if errors.Is(err, storage.ErrNotFound) {
		// The Map and the Pin were just validated: the session is what is gone.
		return nil, errNoActiveSession()
	}
	if err != nil {
		return nil, internalErr(s.log, "SetPartyMarker: write failed", err, "session_id", vs.ID)
	}

	// Answer with the stored marker, the read GetSession makes. The write has
	// succeeded, so a failed read-back must not fail the call, nor answer "off
	// the map" for a party that was just placed: it answers what was written.
	marker, err := s.partyMarkers.GetPartyMarker(ctx, vs.CampaignID, vs.ID)
	if err != nil {
		s.log.Warn("SetPartyMarker: read back failed", "session_id", vs.ID, "err", err)
		marker = placed
	}
	return connect.NewResponse(&managementv1.SetPartyMarkerResponse{
		PartyMarker: toProtoPartyMarker(marker),
	}), nil
}

// parseOptionalUUID parses an id field that may be empty: "" is the invalid
// (absent) NullUUID, anything else must be a UUID.
func parseOptionalUUID(raw string) (uuid.NullUUID, error) {
	if raw == "" {
		return uuid.NullUUID{}, nil
	}
	id, err := uuid.Parse(raw)
	if err != nil {
		return uuid.NullUUID{}, err
	}
	return uuid.NullUUID{UUID: id, Valid: true}, nil
}

// partyMarker reads the live session's Party Marker for GetSession (ADR-0060).
// It reports none when the store is unwired, when the party is off the map,
// and when the read fails: that is logged, the Session screen must still load,
// and the next poll corrects it (the standInIDs posture).
func (s *SessionServer) partyMarker(ctx context.Context, vs storage.VoiceSession) *managementv1.PartyMarker {
	if s.partyMarkers == nil {
		return nil
	}
	m, err := s.partyMarkers.GetPartyMarker(ctx, vs.CampaignID, vs.ID)
	if err != nil {
		s.log.Warn("GetSession: read party marker failed", "session_id", vs.ID, "err", err)
		return nil
	}
	return toProtoPartyMarker(m)
}

// toProtoPartyMarker maps a storage.PartyMarker onto its wire view; a marker
// that is not set (the party is off the map) maps to nil.
func toProtoPartyMarker(m storage.PartyMarker) *managementv1.PartyMarker {
	if !m.Set() {
		return nil
	}
	pb := &managementv1.PartyMarker{
		MapId:        m.MapID.UUID.String(),
		MapName:      m.MapName,
		PinLabel:     m.PinLabel,
		MapGmPrivate: m.MapGMPrivate,
		PinHidden:    m.PinHidden,
	}
	if m.PinID.Valid {
		pb.PinId = m.PinID.UUID.String()
	}
	return pb
}

// SpeakRecap has the Butler read a Recap aloud in the live Voice Session: the
// voiced delivery of `/glyphoxa recap` (ADR-0010). A Recap is never persisted
// (gate #271), so the text is the caller's. A Campaign with no Butler has
// nobody to read it and answers like a voiceless one (butler_voiceless). The
// text is never logged.
func (s *SessionServer) SpeakRecap(
	ctx context.Context,
	req *connect.Request[managementv1.SpeakRecapRequest],
) (*connect.Response[managementv1.SpeakRecapResponse], error) {
	tenantID, err := s.tenant(ctx)
	if err != nil {
		return nil, err
	}
	if s.puppets == nil {
		return nil, errActionUnwired("reading a recap aloud")
	}
	text := strings.TrimSpace(req.Msg.GetText())
	if text == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("text must not be empty"))
	}
	if err := s.requireSessionInScope(ctx, tenantID); err != nil {
		return nil, err
	}

	err = s.puppets.SpeakAsButler(ctx, tenantID, text)
	if errors.Is(err, session.ErrAgentNotInCampaign) {
		return nil, errButlerVoiceless() // no Butler to speak
	}
	if err != nil {
		return nil, s.controlErr("SpeakRecap", err)
	}
	return connect.NewResponse(&managementv1.SpeakRecapResponse{}), nil
}

// PostRecap posts a Recap as text to a text channel of the linked Discord
// server: the public delivery of `/glyphoxa recap` (ADR-0010). It needs no
// Voice Session. The poster re-validates the channel against the linked server
// and splits a long Recap into several messages; the answer says how many.
//
// TRUST BOUNDARY (ADR-0070 decision 3): a Recap is never persisted, so the
// text is whatever the caller sends, and it is posted under the Bot's name
// with no attribution. The only thing between a web caller and the linked
// server is the guild link, which is proven once, at save time (ADR-0058).
// So the caller's Discord account must be a member of the linked server on
// every call: a GM who left it, or was removed, is refused with
// CodePermissionDenied and the reason not_guild_member, as is a caller with no
// Discord account to check (the GLYPHOXA_DEV_MODE operator, ADR-0041; no dev
// bypass, the ADR-0058 posture). The post pings nobody and unfurls no link.
//
// A post that fails after its first message is CodeUnavailable with the reason
// discord_post_partial, whatever stopped it: part of the Recap is in the
// channel, which the GM has to know before posting again. A post that Discord
// refused outright, or that could not reach Discord at all, is CodeUnavailable
// with discord_post_failed. On success the channel is remembered for the
// Campaign, like a Highlight share.
func (s *SessionServer) PostRecap(
	ctx context.Context,
	req *connect.Request[managementv1.PostRecapRequest],
) (*connect.Response[managementv1.PostRecapResponse], error) {
	if _, err := s.tenant(ctx); err != nil {
		return nil, err
	}
	if s.recapPoster == nil || s.shareStore == nil {
		return nil, errActionUnwired("posting a recap")
	}
	text := strings.TrimSpace(req.Msg.GetText())
	if text == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("text must not be empty"))
	}
	channelID := req.Msg.GetChannelId()
	if channelID == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("a text channel is required"))
	}

	// Without a Discord id there is nobody to check against the linked server:
	// refuse here, so no id-shaped junk is ever put into a Discord URL.
	discordUserID := callerSnowflake(ctx)
	if !isSnowflake(discordUserID) {
		return nil, errNotGuildMember()
	}

	posted, err := s.recapPoster.PostText(ctx, discordUserID, channelID, text)
	if err != nil {
		return nil, s.postRecapErr(posted, err)
	}

	// Remember the channel for the dialog's next pre-selection. Best-effort: the
	// Recap is posted, so neither an unresolved Campaign nor a failed write may
	// fail the call.
	if campaignID, ok, cerr := s.searchCampaign(ctx); cerr != nil {
		s.log.Error("PostRecap: resolve campaign to remember the channel failed", "err", cerr)
	} else if ok {
		if serr := s.shareStore.SetCampaignShareChannel(ctx, campaignID, channelID); serr != nil {
			s.log.Error("PostRecap: remember share channel failed", "err", serr, "campaign", campaignID)
		}
	}
	return connect.NewResponse(&managementv1.PostRecapResponse{
		Messages: int32(posted), //nolint:gosec // a handful: the Recap is capped at 8000 characters
	}), nil
}

// errNotGuildMember is PostRecap's refusal of a caller who is not a member of
// the linked Discord server now, or has no Discord account to check.
func errNotGuildMember() error {
	return reasonErr(connect.CodePermissionDenied, reasonNotGuildMember,
		"your Discord account must be a member of the linked Discord server to post there")
}

// postRecapErr maps a failed Recap post. posted is how many messages reached
// the channel before err.
func (s *SessionServer) postRecapErr(posted int, err error) error {
	switch {
	case errors.Is(err, ErrNoDiscordToken):
		return reasonErr(connect.CodeFailedPrecondition, reasonBotTokenMissing, "save a Discord Bot token first")
	case errors.Is(err, ErrNoGuildLinked):
		return reasonErr(connect.CodeFailedPrecondition, reasonDiscordNotConfigured, "link a Discord server first")
	case errors.Is(err, ErrChannelNotLinked):
		return reasonErr(connect.CodeInvalidArgument, reasonChannelNotLinked,
			"that text channel is not in the linked Discord server")
	case errors.Is(err, ErrNotGuildMember):
		return errNotGuildMember()
	}
	// Each branch logs the cause: a status or a transport error, never the text.
	// Discord not answering is Discord's outage, a warning; discordError tells a
	// Discord refusal from a fault on this side.
	unreachable := errors.Is(err, ErrDiscordUnreachable)
	var ce *connect.Error
	if unreachable {
		s.log.Warn("PostRecap: Discord could not be reached", "err", err, "posted", posted)
	} else {
		ce = s.discordError("PostRecap", err)
	}
	if posted > 0 {
		return reasonErr(connect.CodeUnavailable, reasonDiscordPostPartial, "only part of the recap was posted")
	}
	if unreachable {
		// A request that timed out may still have been delivered, so this does
		// not claim that nothing was posted.
		return reasonErr(connect.CodeUnavailable, reasonDiscordPostFailed,
			"Discord could not be reached; check the channel before posting again")
	}
	if ce.Code() == connect.CodeUnavailable {
		ce.Meta().Set(errorReasonHeader, reasonDiscordPostFailed)
	}
	return ce
}
