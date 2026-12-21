package voice

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"sync"
	"time"

	"github.com/disgoorg/disgo/voice"

	"github.com/MrWong99/Glyphoxa/pkg/voice/safego"
)

// trackedAudioSender is the [voice.AudioSender] [guardedConnCreate] installs
// via [voice.WithConnAudioSenderCreateFunc]. It mirrors disgo v0.21.0's
// defaultAudioSender wire protocol (20ms pacing, 5 silence frames before
// SpeakingFlagNone, SpeakingFlagMicrophone before audio, pausing while the
// voice gateway is not StatusReady or DAVE cannot yet send) with two teardown
// improvements (#747):
//
//  1. [guardedConn.Close] calls closeAndWait BEFORE entering disgo's conn.Close
//     (outside disgo's connImpl.stateMu), cancelling the sender context
//     (including any in-flight SetSpeaking call) and waiting for the goroutine
//     to exit before tearing down the voice gateway and shard. That eliminates
//     the false ERROR "failed to send audio ... shard is not ready" burst on
//     clean Voice Session stop.
//  2. Close (the [voice.AudioSender] method disgo's connImpl.closeAudioLocked
//     invokes WHILE HOLDING connImpl.stateMu in Close and HandleVoiceStateUpdate)
//     cancels the sender and closes the opus provider asynchronously without
//     waiting on s.done — preventing an AB-BA deadlock with connImpl.SetSpeaking,
//     which acquires connImpl.stateMu in disgo v0.21.0. Any send failure
//     observed after cancellation or discard is logged at Debug rather than
//     Error, while live-session send errors keep the exact "failed to send
//     audio" ERROR record so observe's counter and alert path remain intact.
type trackedAudioSender struct {
	logger       *slog.Logger
	opusProvider voice.OpusFrameProvider
	conn         voice.Conn
	guard        *connGuard

	ctx    context.Context
	cancel context.CancelFunc

	openOnce      sync.Once
	closeOnce     sync.Once
	closeProvOnce sync.Once
	done          chan struct{}
	started       bool
	mu            sync.Mutex

	silentFrames      int
	sentSpeakingStop  bool
	sentSpeakingStart bool
}

func newTrackedAudioSender(logger *slog.Logger, provider voice.OpusFrameProvider, conn voice.Conn, guard *connGuard) *trackedAudioSender {
	if logger == nil {
		logger = discardLogger()
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &trackedAudioSender{
		logger:       logger,
		opusProvider: provider,
		conn:         conn,
		guard:        guard,
		ctx:          ctx,
		cancel:       cancel,
		done:         make(chan struct{}),
		silentFrames: 5,
	}
}

func (s *trackedAudioSender) Open() {
	s.openOnce.Do(func() {
		s.mu.Lock()
		s.started = true
		s.mu.Unlock()
		go s.open()
	})
}

func (s *trackedAudioSender) open() {
	defer close(s.done)
	defer s.closeProvider()
	defer s.logger.Debug("closing audio sender")
	defer s.cancel()
	defer safego.Recover(safego.WithLogger(s.ctx, s.logger), safego.ComponentTransport)

	lastFrameSent := time.Now().UnixMilli()
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()

	for {
		if s.ctx.Err() != nil {
			return
		}
		s.send()
		if s.ctx.Err() != nil {
			return
		}
		sleepMs := int64(voice.OpusFrameSizeMs) - (time.Now().UnixMilli() - lastFrameSent)
		if sleepMs > 0 {
			d := time.Duration(sleepMs) * time.Millisecond
			if timer == nil {
				timer = time.NewTimer(d)
			} else {
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				timer.Reset(d)
			}
			select {
			case <-s.ctx.Done():
				return
			case <-timer.C:
			}
		}
		now := time.Now().UnixMilli()
		if now < lastFrameSent+int64(voice.OpusFrameSizeMs)*3 {
			lastFrameSent += int64(voice.OpusFrameSizeMs)
		} else {
			lastFrameSent = now
		}
	}
}

func (s *trackedAudioSender) send() {
	if s.opusProvider == nil || s.ctx.Err() != nil {
		return
	}
	if s.guard != nil && s.guard.discarded.Load() {
		s.selfStop()
		return
	}
	// Pause while (re)connecting, e.g. after being moved to another channel:
	// the new voice gateway connection needs a fresh Speaking announcement
	// (mirrors disgo v0.21.0 defaultAudioSender).
	gw := s.conn.Gateway()
	if gw != nil && gw.Status() != voice.StatusReady {
		s.sentSpeakingStart = false
		return
	}
	// Only pull frames when they can be sent without leaking plaintext.
	if !canSendAudio(gw, s.conn.DAVE()) {
		return
	}

	opus, err := s.opusProvider.ProvideOpusFrame()
	if err != nil && !errors.Is(err, io.EOF) {
		s.logger.Error("error while reading opus frame", slog.Any("err", err))
		return
	}
	if s.ctx.Err() != nil {
		return
	}

	if len(opus) == 0 {
		if s.silentFrames > 0 {
			if _, err = s.conn.UDP().Write(voice.SilenceAudioFrame); err != nil {
				s.handleErr(err)
				return
			}
			s.silentFrames--
		} else if !s.sentSpeakingStop {
			if !s.setSpeaking(voice.SpeakingFlagNone) {
				return
			}
			s.sentSpeakingStop = true
			s.sentSpeakingStart = false
		}
		return
	}

	if !s.sentSpeakingStart {
		if !s.setSpeaking(voice.SpeakingFlagMicrophone) {
			return
		}
		s.sentSpeakingStart = true
		s.sentSpeakingStop = false
		s.silentFrames = 5
	}
	if s.ctx.Err() != nil {
		return
	}

	if _, err = s.conn.UDP().Write(opus); err != nil {
		s.handleErr(err)
	}
}

func (s *trackedAudioSender) setSpeaking(flags voice.SpeakingFlags) bool {
	if s.ctx.Err() != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(s.ctx, 5*time.Second)
	defer cancel()
	if err := s.conn.SetSpeaking(ctx, flags); err != nil {
		return s.handleErr(err)
	}
	return true
}

// handleErr returns true if the sender should keep running (a live-session
// non-terminal error that was logged at Error) and false if this send aborted.
func (s *trackedAudioSender) handleErr(err error) bool {
	if s.ctx.Err() != nil || (s.guard != nil && s.guard.discarded.Load()) {
		s.logger.Debug("audio sender stopped during teardown", slog.Any("err", err))
		s.selfStop()
		return false
	}
	// On keepaliveUDPConn, net.ErrClosed is returned only after permanent
	// termination (paused writes drop frames). On a transient gateway disconnect
	// (e.g. channel move), keep the sender alive and re-announce Speaking once
	// the new voice gateway becomes ready (mirrors disgo v0.21.0).
	if errors.Is(err, net.ErrClosed) {
		s.selfStop()
		return false
	}
	if errors.Is(err, voice.ErrGatewayNotConnected) {
		s.sentSpeakingStart = false
		return false
	}
	s.logger.Error("failed to send audio", slog.Any("err", err))
	return true
}

func (s *trackedAudioSender) selfStop() {
	s.cancel()
	s.closeProvider()
}

func (s *trackedAudioSender) closeProvider() {
	s.closeProvOnce.Do(func() {
		if s.opusProvider != nil {
			s.opusProvider.Close()
		}
	})
}

// stopAsync cancels the sender loop and closes the opus provider without
// waiting for the goroutine to exit. Safe to call from discard callbacks, from
// disgo's connImpl.closeAudioLocked (which holds connImpl.stateMu), or
// concurrently with closeAndWait.
func (s *trackedAudioSender) stopAsync() {
	s.cancel()
	s.closeProvider()
}

// Close implements [voice.AudioSender]. It cancels the sender loop and closes
// the opus provider (unblocking any in-flight ProvideOpusFrame) without waiting
// for s.done, because disgo v0.21.0 calls audioSender.Close while holding
// connImpl.stateMu — waiting here would deadlock against an in-flight
// connImpl.SetSpeaking acquiring that same mutex. Callers outside stateMu
// ([guardedConn.Close]) use closeAndWait to drain the goroutine synchronously.
func (s *trackedAudioSender) Close() {
	s.stopAsync()
}

// closeAndWait cancels the sender loop, closes the opus provider, and waits
// for the goroutine to exit if Open was called. It is idempotent and must only
// be called outside disgo's connImpl.stateMu and never from the sender
// goroutine itself.
func (s *trackedAudioSender) closeAndWait() {
	s.closeOnce.Do(func() {
		s.stopAsync()
		s.mu.Lock()
		started := s.started
		s.mu.Unlock()
		if started {
			<-s.done
		}
	})
}
