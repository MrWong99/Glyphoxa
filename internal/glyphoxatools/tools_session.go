package glyphoxatools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/bridge"
	"github.com/MrWong99/Glyphoxa/internal/recording"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

const (
	maxExternalIDRunes = 256
	maxSourceRunes     = 64
)

// --- switch_scene (GM-only) -------------------------------------------------

func (s *Service) execSwitchScene(ctx context.Context, caller Caller, args json.RawMessage) (Result, error) {
	var a struct {
		Scene   string `json:"scene"`
		SceneID string `json:"scene_id"`
		Clear   bool   `json:"clear"`
	}
	if err := decodeStrict(args, &a); err != nil {
		return Result{}, err
	}
	if s.session == nil {
		return Result{}, ErrSessionControlUnavailable
	}

	rawScene := strings.TrimSpace(a.Scene)
	rawID := strings.TrimSpace(a.SceneID)
	clearScene := a.Clear || strings.EqualFold(rawScene, storage.ReservedSceneName)

	var targetID uuid.NullUUID
	var resolvedSceneName string
	targets := map[string]string{}
	if !clearScene {
		lookup := rawID
		if lookup == "" {
			lookup = rawScene
		}
		if lookup == "" {
			return Result{}, fmt.Errorf("%w: provide scene, scene_id, or clear=true", ErrInvalidArgs)
		}
		sc, err := s.resolveScene(ctx, caller.CampaignID, lookup)
		if err != nil {
			return Result{}, fmt.Errorf("switch_scene: %w", err)
		}
		resolvedSceneName = sc.Name
		targetID = uuid.NullUUID{UUID: sc.ID, Valid: true}
		targets["scene_id"] = sc.ID.String()
	} else {
		targets["scene_id"] = ""
	}

	st, err := s.session.SwitchScene(ctx, caller.TenantID, caller.CampaignID, targetID)
	if err != nil {
		return Result{}, fmt.Errorf("switch_scene: %w", err)
	}
	if st.SessionID != "" {
		targets["session_id"] = st.SessionID
	}

	text := "Cleared the active scene; all Character NPCs are present again."
	if targetID.Valid {
		if st.SceneName == "" && resolvedSceneName != "" {
			st.SceneName = resolvedSceneName
		}
		name := st.SceneName
		if name == "" {
			name = rawScene
		}
		text = fmt.Sprintf("Switched live session to scene %q (id: %s).", name, targetID.UUID)
	}
	return Result{
		Data:    st,
		Text:    text,
		Targets: targets,
	}, nil
}

// --- set_agent_mute (GM-only) -----------------------------------------------

func (s *Service) execSetAgentMute(ctx context.Context, caller Caller, args json.RawMessage) (Result, error) {
	var a struct {
		Target string `json:"target"`
		Muted  *bool  `json:"muted"`
	}
	if err := decodeStrict(args, &a); err != nil {
		return Result{}, err
	}
	if a.Muted == nil {
		return Result{}, fmt.Errorf("%w: muted is required", ErrInvalidArgs)
	}
	if s.session == nil {
		return Result{}, ErrSessionControlUnavailable
	}

	agent, _, err := s.resolveAgent(ctx, caller.CampaignID, a.Target)
	if err != nil {
		// Helpful refusal when the caller tried to mute a Player Character Stand-in.
		if ch, cerr := s.resolveCharacter(ctx, caller.CampaignID, a.Target); cerr == nil {
			return Result{}, fmt.Errorf("%w: Stand-in %q cannot be muted; use set_standin with active=false", ErrInvalidArgs, ch.Name)
		}
		return Result{}, fmt.Errorf("set_agent_mute: %w", err)
	}
	if agent.Role == storage.AgentRoleButler {
		return Result{}, fmt.Errorf("set_agent_mute: %w", ErrButlerProtected)
	}

	if err := s.session.SetAgentMute(ctx, caller.TenantID, caller.CampaignID, agent.ID, *a.Muted); err != nil {
		return Result{}, fmt.Errorf("set_agent_mute: %w", err)
	}
	verb := "Muted"
	if !*a.Muted {
		verb = "Unmuted"
	}
	return Result{
		Data: map[string]any{
			"agent_id": agent.ID.String(),
			"name":     agent.Name,
			"muted":    *a.Muted,
		},
		Text:    fmt.Sprintf("%s Character NPC %q (id: %s).", verb, agent.Name, agent.ID),
		Targets: map[string]string{"agent_id": agent.ID.String()},
	}, nil
}

// --- set_standin (GM-only, strict StandInAllowed check) ---------------------

func (s *Service) execSetStandIn(ctx context.Context, caller Caller, args json.RawMessage) (Result, error) {
	var a struct {
		Target string `json:"target"`
		Active *bool  `json:"active"`
	}
	if err := decodeStrict(args, &a); err != nil {
		return Result{}, err
	}
	if a.Active == nil {
		return Result{}, fmt.Errorf("%w: active is required", ErrInvalidArgs)
	}
	if s.session == nil {
		return Result{}, ErrSessionControlUnavailable
	}

	ch, err := s.resolveCharacter(ctx, caller.CampaignID, a.Target)
	if err != nil {
		return Result{}, fmt.Errorf("set_standin: %w", err)
	}
	// Strictly enforce ADR-0066 consent rule before touching SessionControl.
	if *a.Active && !ch.StandInAllowed() {
		return Result{}, fmt.Errorf("%w: %q does not have valid stand-in consent", ErrConsentRequired, ch.Name)
	}

	if err := s.session.SetStandIn(ctx, caller.TenantID, caller.CampaignID, ch.ID, *a.Active); err != nil {
		return Result{}, fmt.Errorf("set_standin: %w", err)
	}
	verb := "Activated"
	if !*a.Active {
		verb = "Deactivated"
	}
	return Result{
		Data: map[string]any{
			"character_id": ch.ID.String(),
			"name":         ch.Name,
			"active":       *a.Active,
		},
		Text:    fmt.Sprintf("%s stand-in for %q (id: %s).", verb, ch.Name, ch.ID),
		Targets: map[string]string{"character_id": ch.ID.String()},
	}, nil
}

// --- set_party_marker (GM-only) ---------------------------------------------

func (s *Service) resolveMap(ctx context.Context, campaignID uuid.UUID, mapIDStr, mapName, extSource, extID string) (storage.CampaignMap, error) {
	mapIDStr = strings.TrimSpace(mapIDStr)
	mapName = strings.TrimSpace(mapName)
	extSource = strings.TrimSpace(extSource)
	extID = strings.TrimSpace(extID)

	if mapIDStr == "" && mapName == "" && extID == "" {
		return storage.CampaignMap{}, fmt.Errorf("%w: map_id, map_name, or external_id is required", ErrInvalidArgs)
	}

	var cm storage.CampaignMap
	var err error
	switch {
	case mapIDStr != "":
		id, perr := uuid.Parse(mapIDStr)
		if perr != nil {
			return storage.CampaignMap{}, fmt.Errorf("%w: invalid map_id UUID", ErrInvalidArgs)
		}
		cm, err = s.store.GetMap(ctx, campaignID, id)
	case extID != "":
		if utf8.RuneCountInString(extID) > maxExternalIDRunes || utf8.RuneCountInString(extSource) > maxSourceRunes {
			return storage.CampaignMap{}, fmt.Errorf("%w: external_id or external_source is too long", ErrInvalidArgs)
		}
		if extSource == "" {
			extSource = bridge.DefaultExternalSource
		}
		cm, err = s.store.ResolveMapByExternalID(ctx, campaignID, extSource, extID)
	default:
		cm, err = s.store.ResolveMapByName(ctx, campaignID, mapName)
	}

	switch {
	case errors.Is(err, storage.ErrNotFound):
		return storage.CampaignMap{}, fmt.Errorf("%w: map not found", ErrNotFound)
	case errors.Is(err, storage.ErrConflict):
		return storage.CampaignMap{}, fmt.Errorf("%w: multiple maps match in this campaign", ErrConflict)
	case err != nil:
		return storage.CampaignMap{}, err
	default:
		return cm, nil
	}
}

func (s *Service) execSetPartyMarker(ctx context.Context, caller Caller, args json.RawMessage) (Result, error) {
	var a struct {
		MapID          string   `json:"map_id"`
		MapName        string   `json:"map_name"`
		ExternalSource string   `json:"external_source"`
		ExternalID     string   `json:"external_id"`
		PinID          string   `json:"pin_id"`
		PinLabel       string   `json:"pin_label"`
		PinExternalID  string   `json:"pin_external_id"`
		X              *float64 `json:"x"`
		Y              *float64 `json:"y"`
		Clear          bool     `json:"clear"`
	}
	if err := decodeStrict(args, &a); err != nil {
		return Result{}, err
	}

	vs, err := s.store.GetRunningVoiceSession(ctx, caller.CampaignID)
	if errors.Is(err, storage.ErrNotFound) {
		return Result{}, ErrNoLiveSession
	}
	if err != nil {
		return Result{}, mapStoreErr("set_party_marker", err)
	}

	targets := map[string]string{"session_id": vs.ID.String()}

	if a.Clear {
		if err := s.store.SetPartyMarker(ctx, caller.CampaignID, vs.ID, uuid.NullUUID{}, uuid.NullUUID{}, nil, nil); err != nil {
			return Result{}, mapStoreErr("set_party_marker", err)
		}
		return Result{
			Data: map[string]any{
				"session_id": vs.ID.String(),
				"cleared":    true,
			},
			Text:    "Cleared the live session's party marker.",
			Targets: targets,
		}, nil
	}

	if (a.X == nil) != (a.Y == nil) {
		return Result{}, fmt.Errorf("%w: x and y must both be provided together", ErrInvalidArgs)
	}
	if a.X != nil {
		if math.IsNaN(*a.X) || math.IsInf(*a.X, 0) || *a.X < 0 || *a.X > 1 ||
			math.IsNaN(*a.Y) || math.IsInf(*a.Y, 0) || *a.Y < 0 || *a.Y > 1 {
			return Result{}, fmt.Errorf("%w: x and y must be finite numbers in [0, 1]", ErrInvalidArgs)
		}
	}

	cm, err := s.resolveMap(ctx, caller.CampaignID, a.MapID, a.MapName, a.ExternalSource, a.ExternalID)
	if err != nil {
		return Result{}, err
	}
	targets["map_id"] = cm.ID.String()

	var pinUUID uuid.NullUUID
	var pinLabel string
	pinIDStr := strings.TrimSpace(a.PinID)
	pinLabelStr := strings.TrimSpace(a.PinLabel)
	pinExtID := strings.TrimSpace(a.PinExternalID)
	if pinIDStr != "" || pinLabelStr != "" || pinExtID != "" {
		var pin storage.MapPin
		var perr error
		switch {
		case pinIDStr != "":
			id, parseErr := uuid.Parse(pinIDStr)
			if parseErr != nil {
				return Result{}, fmt.Errorf("%w: invalid pin_id UUID", ErrInvalidArgs)
			}
			pin, perr = s.store.GetPin(ctx, caller.CampaignID, id)
		case pinExtID != "":
			extSource := strings.TrimSpace(a.ExternalSource)
			if utf8.RuneCountInString(pinExtID) > maxExternalIDRunes || utf8.RuneCountInString(extSource) > maxSourceRunes {
				return Result{}, fmt.Errorf("%w: pin_external_id or external_source is too long", ErrInvalidArgs)
			}
			if extSource == "" {
				extSource = bridge.DefaultExternalSource
			}
			pin, perr = s.store.ResolvePinByExternalID(ctx, caller.CampaignID, cm.ID, extSource, pinExtID)
		default:
			pin, perr = s.store.ResolvePinByLabel(ctx, caller.CampaignID, cm.ID, pinLabelStr)
		}
		switch {
		case errors.Is(perr, storage.ErrNotFound):
			return Result{}, fmt.Errorf("%w: pin not found on map", ErrNotFound)
		case errors.Is(perr, storage.ErrConflict):
			return Result{}, fmt.Errorf("%w: multiple pins match on this map", ErrConflict)
		case perr != nil:
			return Result{}, perr
		}
		if pin.MapID != cm.ID {
			return Result{}, fmt.Errorf("%w: pin not found on map", ErrNotFound)
		}
		pinUUID = uuid.NullUUID{UUID: pin.ID, Valid: true}
		pinLabel = pin.Label()
		targets["pin_id"] = pin.ID.String()
	}

	if err := s.store.SetPartyMarker(ctx, caller.CampaignID, vs.ID, uuid.NullUUID{UUID: cm.ID, Valid: true}, pinUUID, a.X, a.Y); err != nil {
		return Result{}, mapStoreErr("set_party_marker", err)
	}

	resp := map[string]any{
		"session_id": vs.ID.String(),
		"map_id":     cm.ID.String(),
		"map_name":   cm.Name,
	}
	text := fmt.Sprintf("Moved party marker to map %q", cm.Name)
	if pinUUID.Valid {
		resp["pin_id"] = pinUUID.UUID.String()
		resp["pin_label"] = pinLabel
		text += fmt.Sprintf(" at pin %q", pinLabel)
	}
	if a.X != nil {
		resp["x"] = *a.X
		resp["y"] = *a.Y
		text += fmt.Sprintf(" (%.2f, %.2f)", *a.X, *a.Y)
	}
	text += "."

	return Result{
		Data:    resp,
		Text:    text,
		Targets: targets,
	}, nil
}

// --- set_recording (GM-only) ------------------------------------------------

func (s *Service) execSetRecording(ctx context.Context, caller Caller, args json.RawMessage) (Result, error) {
	var a struct {
		Active *bool `json:"active"`
	}
	if err := decodeStrict(args, &a); err != nil {
		return Result{}, err
	}
	if a.Active == nil {
		return Result{}, fmt.Errorf("%w: active is required", ErrInvalidArgs)
	}
	if s.session == nil {
		return Result{}, ErrSessionControlUnavailable
	}

	st, err := s.session.SetRecording(ctx, caller.TenantID, caller.CampaignID, *a.Active)
	if err != nil {
		switch {
		case errors.Is(err, recording.ErrAlreadyActive), errors.Is(err, storage.ErrRecordingActive):
			return Result{}, fmt.Errorf("set_recording: %w: %w", ErrConflict, err)
		case errors.Is(err, recording.ErrNotActive):
			return Result{}, fmt.Errorf("set_recording: %w: %w", ErrConflict, err)
		case errors.Is(err, recording.ErrQuotaExceeded):
			return Result{}, fmt.Errorf("set_recording: %w: %w", ErrConflict, err)
		case errors.Is(err, recording.ErrCodecUnavailable):
			return Result{}, fmt.Errorf("set_recording: %w: %w", ErrSessionControlUnavailable, err)
		default:
			return Result{}, fmt.Errorf("set_recording: %w", err)
		}
	}

	targets := map[string]string{
		"active": strconv.FormatBool(*a.Active),
	}
	if st.RecordingID != "" {
		targets["recording_id"] = st.RecordingID
	}

	var text string
	if *a.Active {
		if st.RecordingID != "" {
			text = fmt.Sprintf("Started recording the live voice session (recording id: %s). Only participants who gave consent (plus NPC and Butler voices) are recorded.", st.RecordingID)
		} else {
			text = "Started recording the live voice session. Only participants who gave consent (plus NPC and Butler voices) are recorded."
		}
	} else {
		var details []string
		if st.DurationMs > 0 {
			details = append(details, formatRecordingDuration(time.Duration(st.DurationMs)*time.Millisecond))
		} else if st.StartedAt != nil && st.EndedAt != nil && st.EndedAt.After(*st.StartedAt) {
			details = append(details, formatRecordingDuration(st.EndedAt.Sub(*st.StartedAt)))
		}
		if st.SizeBytes > 0 {
			details = append(details, formatRecordingBytes(st.SizeBytes))
		}
		if st.ExpiresAt != nil && !st.ExpiresAt.IsZero() {
			details = append(details, "expires "+st.ExpiresAt.UTC().Format("2006-01-02"))
		}
		if len(details) > 0 {
			text = fmt.Sprintf("Stopped and saved the voice session recording (%s). It is available in the Session Recordings tab.", strings.Join(details, ", "))
		} else {
			text = "Stopped and saved the voice session recording. It is available in the Session Recordings tab."
		}
	}

	return Result{
		Data:    st,
		Text:    text,
		Targets: targets,
	}, nil
}

func formatRecordingDuration(d time.Duration) string {
	d = d.Round(time.Second)
	if d < time.Second {
		return "0s"
	}
	h := d / time.Hour
	d -= h * time.Hour
	m := d / time.Minute
	d -= m * time.Minute
	s := d / time.Second
	switch {
	case h > 0:
		return fmt.Sprintf("%dh %dm %ds", h, m, s)
	case m > 0:
		return fmt.Sprintf("%dm %ds", m, s)
	default:
		return fmt.Sprintf("%ds", s)
	}
}

func formatRecordingBytes(n int64) string {
	const (
		kb = 1024
		mb = 1024 * kb
		gb = 1024 * mb
	)
	switch {
	case n >= gb:
		return fmt.Sprintf("%.1f GB", float64(n)/float64(gb))
	case n >= mb:
		return fmt.Sprintf("%.1f MB", float64(n)/float64(mb))
	case n >= kb:
		return fmt.Sprintf("%.1f KB", float64(n)/float64(kb))
	default:
		return fmt.Sprintf("%d B", n)
	}
}
