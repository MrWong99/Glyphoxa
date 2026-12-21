package voice

import "log/slog"

// MetricsRecorder receives counters for the voice-plumbing events worth
// observing across Sessions — the ones pkg/voice emits by direct call on the
// hot path (frame handling, playback, the session lifecycle). It is
// deliberately tiny: callers wire a Prometheus adapter, and the wrapper stays
// dependency-free. All methods must be safe for concurrent use; the no-op
// default ([DiscardMetrics]) is used when unset.
//
// Cardinality note (ADR-0032 §2.1): every method takes guild so a self-host
// build can opt into a per-guild cut, but the production Prometheus adapter
// aggregates guild away — guild/agent_id are the same unbounded SaaS class as
// tenant_id and are never series labels. The bus-derived stage/turn timings and
// provider-call counters live on the orchestrator's sibling recorder
// (internal/observe), NOT here, so per-frame instrumentation stays off the hot
// path.
type MetricsRecorder interface {
	// InboundFramesDropped reports n frames dropped from a Session's inbound
	// buffer under the drop-oldest policy (see [Session.Inbound]).
	// (glyphoxa_voice_inbound_frames_dropped_total)
	InboundFramesDropped(guild string, n int)
	// InboundUndecodableFrame reports one inbound frame skipped because
	// codec.DecodeInbound returned a non-fatal error (the wire.go:147 skip,
	// re-leveled to Debug in A1). On a healthy call this is a benign transient
	// trickle around DAVE key rolls; a sustained rate is a codec/feed fault.
	// (glyphoxa_voice_inbound_undecodable_frames_total — pairs with log L1)
	InboundUndecodableFrame(guild string)
	// SessionOpened reports a voice Session joining guild; SessionClosed reports
	// it leaving. Together they drive the glyphoxa_voice_sessions gauge.
	SessionOpened(guild string)
	// SessionClosed reports a voice Session leaving guild.
	SessionClosed(guild string)
	// PlaybackStarted reports a new [Playback] taking the floor on guild.
	PlaybackStarted(guild string)
	// PlaybackFinished reports a [Playback] ending; interrupted is true when it
	// was swapped out or stopped rather than reaching EOF.
	// (glyphoxa_voice_playback_total{interrupted})
	PlaybackFinished(guild string, interrupted bool)
	// BargeCancelled reports a confirmed barge-in that tore down an Agent's
	// active turn (ADR-0027): the voiceevent.BargeDetected moment.
	// (glyphoxa_voice_barge_cancels_total)
	BargeCancelled(guild string)
	// UDPKeepaliveSent reports one keepalive datagram written to the voice UDP
	// socket. Unlike the methods above it takes no guild: disgo constructs the
	// transport before the guild is known there, and the adapter would discard
	// it anyway (ADR-0032). A healthy connection moves this ~every 5s, so a
	// flat series while a session is open is itself a transport alarm.
	// (glyphoxa_voice_udp_keepalives_total)
	UDPKeepaliveSent()
	// UDPKeepaliveSendError reports one keepalive datagram that failed to
	// write (transient socket errors; net.ErrClosed ends the loop instead and
	// is not counted). (glyphoxa_voice_udp_keepalive_send_errors_total)
	UDPKeepaliveSendError()
	// MediaStallRebuild reports the receive-side media watchdog declaring the
	// inbound media path dead — remote participants kept announcing speech
	// while no RTP arrived — and ending the cycle so the reconnect loop
	// rebuilds the voice connection.
	// (glyphoxa_voice_media_stall_rebuilds_total)
	MediaStallRebuild(guild string)
	// InboundRTPSeqGap reports an inbound RTP sequence discontinuity observed
	// on one speaker's SSRC stream (#688). When reorder is false, n is the
	// count of missing sequence numbers jumped over (diff - 1 > 0); when
	// reorder is true, n is 1 for an out-of-order or duplicate packet.
	// (glyphoxa_voice_inbound_rtp_seq_gaps_total{kind="gap"|"reorder"})
	InboundRTPSeqGap(guild string, reorder bool, n int)
}

// DiscardMetrics is the no-op MetricsRecorder used when none is configured.
type DiscardMetrics struct{}

func (DiscardMetrics) InboundFramesDropped(string, int)   {}
func (DiscardMetrics) InboundUndecodableFrame(string)     {}
func (DiscardMetrics) SessionOpened(string)               {}
func (DiscardMetrics) SessionClosed(string)               {}
func (DiscardMetrics) PlaybackStarted(string)             {}
func (DiscardMetrics) PlaybackFinished(string, bool)      {}
func (DiscardMetrics) BargeCancelled(string)              {}
func (DiscardMetrics) UDPKeepaliveSent()                  {}
func (DiscardMetrics) UDPKeepaliveSendError()             {}
func (DiscardMetrics) MediaStallRebuild(string)           {}
func (DiscardMetrics) InboundRTPSeqGap(string, bool, int) {}

// discardLogger returns a logger that drops everything, used when no logger is
// configured so call sites never nil-check.
func discardLogger() *slog.Logger {
	return slog.New(slog.DiscardHandler)
}
