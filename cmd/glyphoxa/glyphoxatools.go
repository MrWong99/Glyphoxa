package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/blob"
	"github.com/MrWong99/Glyphoxa/internal/glyphoxatools"
	"github.com/MrWong99/Glyphoxa/internal/llmbuild"
	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/storage/crypto"
	"github.com/MrWong99/Glyphoxa/pkg/voice/tts"
)

// sessionControlHolder late-binds a *session.Manager (or any sessionControl)
// so voiceDeps can wire glyphoxatools before vd.newManager constructs the
// Manager. Safe for concurrent access.
type sessionControlHolder struct {
	ctl atomic.Pointer[sessionControl]
}

func (h *sessionControlHolder) Set(ctl sessionControl) {
	if h == nil || ctl == nil {
		return
	}
	c := ctl
	h.ctl.Store(&c)
}

func (h *sessionControlHolder) load() sessionControl {
	if h == nil {
		return nil
	}
	p := h.ctl.Load()
	if p == nil {
		return nil
	}
	return *p
}

// sessionControlAdapter bridges sessionControl (both in-process *session.Manager
// and claim-plane *session.IntentControl) plus *storage.Store to
// glyphoxatools.SessionControl.
type sessionControlAdapter struct {
	store  *storage.Store
	getCtl func() sessionControl
}

func newSessionControlAdapter(store *storage.Store, ctl sessionControl) glyphoxatools.SessionControl {
	if store == nil && ctl == nil {
		return nil
	}
	return sessionControlAdapter{
		store:  store,
		getCtl: func() sessionControl { return ctl },
	}
}

func newHeldSessionControlAdapter(store *storage.Store, holder *sessionControlHolder) glyphoxatools.SessionControl {
	return sessionControlAdapter{
		store:  store,
		getCtl: holder.load,
	}
}

func (a sessionControlAdapter) activeCampaignSession(ctx context.Context, tenantID, campaignID uuid.UUID) (storage.VoiceSession, sessionControl, bool, error) {
	ctl := a.getCtl()
	if ctl == nil {
		return storage.VoiceSession{}, nil, false, glyphoxatools.ErrSessionControlUnavailable
	}
	vs, active, err := ctl.Active(ctx, tenantID)
	if err != nil {
		return storage.VoiceSession{}, ctl, false, err
	}
	if !active || vs.CampaignID != campaignID {
		return storage.VoiceSession{}, ctl, false, nil
	}
	return vs, ctl, true, nil
}

func (a sessionControlAdapter) GetSessionState(ctx context.Context, tenantID, campaignID uuid.UUID) (glyphoxatools.SessionState, error) {
	ctl := a.getCtl()
	if ctl != nil {
		vs, active, err := ctl.Active(ctx, tenantID)
		if err != nil {
			return glyphoxatools.SessionState{}, err
		}
		if active && vs.CampaignID == campaignID {
			started := vs.StartedAt
			st := glyphoxatools.SessionState{
				Active:    true,
				SessionID: vs.ID.String(),
				StartedAt: &started,
			}
			if sceneSt, known := ctl.Scene(tenantID); known && sceneSt.Active != nil {
				st.SceneID = sceneSt.Active.ID
				st.SceneName = sceneSt.Active.Name
			}
			if muted := ctl.MutedAgentIDs(tenantID); len(muted) > 0 {
				sorted := slices.Clone(muted)
				slices.Sort(sorted)
				st.MutedAgentIDs = sorted
			}
			if a.store != nil {
				if ids, err := a.store.SessionStandInIDs(ctx, vs.ID); err == nil && len(ids) > 0 {
					out := make([]string, len(ids))
					for i, id := range ids {
						out[i] = id.String()
					}
					slices.Sort(out)
					st.ActiveStandInIDs = out
				}
				if pm, err := a.store.GetPartyMarker(ctx, campaignID, vs.ID); err == nil && pm.MapID.Valid {
					dto := &glyphoxatools.PartyMarkerDTO{
						MapID: pm.MapID.UUID.String(),
					}
					if cm, merr := a.store.GetMap(ctx, campaignID, pm.MapID.UUID); merr == nil {
						dto.MapName = cm.Name
					}
					if pm.PinID.Valid {
						dto.PinID = pm.PinID.UUID.String()
						if pin, perr := a.store.GetPin(ctx, campaignID, pm.PinID.UUID); perr == nil {
							dto.PinLabel = pin.Label()
						}
					}
					dto.X = pm.X
					dto.Y = pm.Y
					st.PartyMarker = dto
				}
				if rec, err := a.store.GetActiveRecordingForSession(ctx, vs.ID); err == nil {
					recStarted := rec.StartedAt
					st.RecordingActive = true
					st.RecordingID = rec.ID.String()
					st.RecordingStartedAt = &recStarted
				}
			} else if rc, ok := ctl.(interface {
				ActiveRecording(ctx context.Context, tenantID uuid.UUID) (storage.VoiceSessionRecording, bool, error)
			}); ok {
				if rec, recActive, err := rc.ActiveRecording(ctx, tenantID); err == nil && recActive {
					recStarted := rec.StartedAt
					st.RecordingActive = true
					st.RecordingID = rec.ID.String()
					st.RecordingStartedAt = &recStarted
				}
			}
			return st, nil
		}
	}

	var st glyphoxatools.SessionState
	if a.store != nil {
		if latest, err := a.store.GetLatestVoiceSession(ctx, campaignID); err == nil && latest.EndedAt != nil {
			ended := *latest.EndedAt
			st.LastSessionEndedAt = &ended
			st.LastSessionLines = latest.LineCount
		}
	}
	return st, nil
}

func (a sessionControlAdapter) SwitchScene(ctx context.Context, tenantID, campaignID uuid.UUID, sceneID uuid.NullUUID) (glyphoxatools.SessionState, error) {
	_, ctl, active, err := a.activeCampaignSession(ctx, tenantID, campaignID)
	if err != nil {
		return glyphoxatools.SessionState{}, err
	}
	if !active {
		return glyphoxatools.SessionState{}, glyphoxatools.ErrNoLiveSession
	}
	var sceneStr string
	if sceneID.Valid {
		sceneStr = sceneID.UUID.String()
	}
	sceneSt, err := ctl.SetScene(ctx, tenantID, sceneStr)
	if err != nil {
		return glyphoxatools.SessionState{}, mapSessionControlErr(err)
	}
	st, err := a.GetSessionState(ctx, tenantID, campaignID)
	if err != nil {
		return glyphoxatools.SessionState{}, err
	}
	if sceneSt.Active != nil {
		if st.SceneID == "" {
			st.SceneID = sceneSt.Active.ID
		}
		if st.SceneName == "" {
			st.SceneName = sceneSt.Active.Name
		}
	}
	return st, nil
}

func (a sessionControlAdapter) SetAgentMute(ctx context.Context, tenantID, campaignID, agentID uuid.UUID, muted bool) error {
	_, ctl, active, err := a.activeCampaignSession(ctx, tenantID, campaignID)
	if err != nil {
		return err
	}
	if !active {
		return glyphoxatools.ErrNoLiveSession
	}
	if _, err := ctl.SetAgentMute(ctx, tenantID, agentID.String(), muted); err != nil {
		return mapSessionControlErr(err)
	}
	return nil
}

func (a sessionControlAdapter) SetStandIn(ctx context.Context, tenantID, campaignID, characterID uuid.UUID, active bool) error {
	_, ctl, live, err := a.activeCampaignSession(ctx, tenantID, campaignID)
	if err != nil {
		return err
	}
	if !live {
		return glyphoxatools.ErrNoLiveSession
	}
	if _, err := ctl.SetStandIn(ctx, tenantID, characterID.String(), active); err != nil {
		return mapSessionControlErr(err)
	}
	return nil
}

func (a sessionControlAdapter) SetRecording(ctx context.Context, tenantID, campaignID uuid.UUID, active bool) (glyphoxatools.RecordingState, error) {
	_, ctl, live, err := a.activeCampaignSession(ctx, tenantID, campaignID)
	if err != nil {
		return glyphoxatools.RecordingState{}, err
	}
	if !live {
		return glyphoxatools.RecordingState{}, glyphoxatools.ErrNoLiveSession
	}
	var rec storage.VoiceSessionRecording
	if active {
		rec, err = ctl.StartRecording(ctx, tenantID)
	} else {
		rec, err = ctl.StopRecording(ctx, tenantID)
	}
	if err != nil {
		return glyphoxatools.RecordingState{}, mapSessionControlErr(err)
	}
	st := glyphoxatools.RecordingState{
		Active:     active,
		DurationMs: rec.DurationMs,
		SizeBytes:  rec.SizeBytes,
	}
	if rec.ID != uuid.Nil {
		st.RecordingID = rec.ID.String()
	}
	if !rec.StartedAt.IsZero() {
		started := rec.StartedAt
		st.StartedAt = &started
	}
	if rec.EndedAt != nil && !rec.EndedAt.IsZero() {
		ended := *rec.EndedAt
		st.EndedAt = &ended
	}
	if !rec.ExpiresAt.IsZero() {
		exp := rec.ExpiresAt
		st.ExpiresAt = &exp
	}
	return st, nil
}

func mapSessionControlErr(err error) error {
	switch {
	case errors.Is(err, session.ErrNoActiveSession):
		return glyphoxatools.ErrNoLiveSession
	case errors.Is(err, session.ErrAgentNotInCampaign),
		errors.Is(err, session.ErrSceneNotFound),
		errors.Is(err, session.ErrCharacterNotInCampaign):
		return fmt.Errorf("%w: %v", glyphoxatools.ErrNotFound, err)
	case errors.Is(err, session.ErrStandInNoConsent):
		return fmt.Errorf("%w: %v", glyphoxatools.ErrConsentRequired, err)
	case errors.Is(err, session.ErrStandInVoiceless),
		errors.Is(err, session.ErrStandInNoEntry),
		errors.Is(err, session.ErrStandInNameCollision):
		return fmt.Errorf("%w: %v", glyphoxatools.ErrInvalidArgs, err)
	case errors.Is(err, session.ErrStandInNoticeFailed),
		errors.Is(err, session.ErrControlPending):
		return fmt.Errorf("%w: %v", glyphoxatools.ErrSessionControlUnavailable, err)
	default:
		return err
	}
}

func newGlyphoxaToolsService(
	store *storage.Store,
	sc glyphoxatools.SessionControl,
	cipher *crypto.Cipher,
	keyEnt llmbuild.PlatformKeyEntitlement,
	speakers glyphoxatools.SpeakerInvalidator,
	blobs blob.Store,
) *glyphoxatools.Service {
	var voices glyphoxatools.VoiceLister
	if store != nil {
		vl := newPlanningVoiceLister(store, cipher, keyEnt)
		voices = func(ctx context.Context, tenantID uuid.UUID) ([]tts.Voice, error) {
			return vl(ctx, tenantID)
		}
	}
	var bd glyphoxatools.BlobDeleter
	if blobs != nil {
		bd = blobs
	}
	var st glyphoxatools.Store
	if store != nil {
		st = store
	}
	return glyphoxatools.New(glyphoxatools.Deps{
		Store:    st,
		Session:  sc,
		Voices:   voices,
		Speakers: speakers,
		Blobs:    bd,
	})
}
