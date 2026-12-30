package main

import (
	"github.com/MrWong99/Glyphoxa/internal/blob"
	"github.com/MrWong99/Glyphoxa/internal/rpc"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/pkg/tool"
)

// wireTableActions hands the SessionService the seams of the Table Actions
// (ADR-0070): the web form of /roll, /say, /direct, /where and the voiced and
// public delivery of /glyphoxa recap. Each one drives the seam its Slash
// Command drives, so the two surfaces cannot drift apart:
//
//   - RollDice rolls with a Dice Tool, the roller /roll and the Agents use.
//   - Say, Direct and SpeakRecap act through ctl. In all Mode that is the
//     in-process Manager; on the web tier of a split deployment it is the
//     claim-plane relay (session.IntentControl), so the three reach the
//     hosting voice worker exactly as a mute does. Say checks its target
//     against the roster /say picks from: Agents plus active Stand-ins.
//   - SetPartyMarker, and the marker GetSession reports, use the store /where
//     writes to.
//   - PostRecap posts through poster.
//
// It is its own function so a test can pin the wiring for BOTH control
// surfaces: an unwired seam only shows as CodeUnimplemented at request time.
func wireTableActions(srv *rpc.SessionServer, ctl sessionControl, store *storage.Store, blobs blob.Store, poster rpc.RecapPoster) {
	srv.SetDice(tool.NewDice())
	srv.SetPuppetry(ctl, puppetTargets(store))
	srv.SetPartyMarkers(store)
	srv.SetRecapPoster(poster)
	// The Scene switch (ADR-0072), manual Highlight clip (#694), and Voice
	// Session audio recordings (ADR-0081) act through the same control surface:
	// the Manager in all Mode, the claim-plane relay on a split web tier.
	srv.SetScenes(ctl)
	srv.SetClips(ctl)
	srv.SetRecordings(ctl, store, blobs)
}
