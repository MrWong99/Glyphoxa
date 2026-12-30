package voiceevent

import (
	"sync"
	"testing"
)

func TestVADSpeechStart_EventName(t *testing.T) {
	t.Parallel()

	got := VADSpeechStart{}.EventName()
	if got != "vad.speech_start" {
		t.Errorf("EventName = %q, want %q", got, "vad.speech_start")
	}
}

func TestVADSpeechEnd_EventName(t *testing.T) {
	t.Parallel()

	got := VADSpeechEnd{}.EventName()
	if got != "vad.speech_end" {
		t.Errorf("EventName = %q, want %q", got, "vad.speech_end")
	}
}

func TestSTTFinal_EventName(t *testing.T) {
	t.Parallel()

	got := STTFinal{}.EventName()
	if got != "stt.final" {
		t.Errorf("EventName = %q, want %q", got, "stt.final")
	}
}

func TestSTTPartial_EventName(t *testing.T) {
	t.Parallel()

	got := STTPartial{}.EventName()
	if got != "stt.partial" {
		t.Errorf("EventName = %q, want %q", got, "stt.partial")
	}
}

// TestNewUtteranceID_UniqueNonEmpty pins that utterance ids are minted non-empty
// and distinct (ADR-0042): they join an utterance's partials to its final, so a
// collision would cross-link two utterances' streams.
func TestNewUtteranceID_UniqueNonEmpty(t *testing.T) {
	t.Parallel()

	seen := make(map[string]bool, 128)
	for range 128 {
		id := NewUtteranceID()
		if id == "" {
			t.Fatal("NewUtteranceID returned an empty id")
		}
		if seen[id] {
			t.Fatalf("NewUtteranceID returned a duplicate id %q", id)
		}
		seen[id] = true
	}
}

func TestAddressRouted_EventName(t *testing.T) {
	t.Parallel()

	got := AddressRouted{}.EventName()
	if got != "address.routed" {
		t.Errorf("EventName = %q, want %q", got, "address.routed")
	}
}

func TestTTSInvoked_EventName(t *testing.T) {
	t.Parallel()

	got := TTSInvoked{}.EventName()
	if got != "tts.invoked" {
		t.Errorf("EventName = %q, want %q", got, "tts.invoked")
	}
}

func TestFirstAudio_EventName(t *testing.T) {
	t.Parallel()

	got := FirstAudio{}.EventName()
	if got != "voice.first_audio" {
		t.Errorf("EventName = %q, want %q", got, "voice.first_audio")
	}
}

func TestFirstOpus_EventName(t *testing.T) {
	t.Parallel()

	got := FirstOpus{}.EventName()
	if got != "voice.first_opus" {
		t.Errorf("EventName = %q, want %q", got, "voice.first_opus")
	}
}

func TestPlaybackEnded_EventName(t *testing.T) {
	t.Parallel()

	got := PlaybackEnded{}.EventName()
	if got != "voice.playback_ended" {
		t.Errorf("EventName = %q, want %q", got, "voice.playback_ended")
	}
}

func TestTurnEnded_EventName(t *testing.T) {
	t.Parallel()

	got := TurnEnded{}.EventName()
	if got != "turn.ended" {
		t.Errorf("EventName = %q, want %q", got, "turn.ended")
	}
}

func TestMuteChanged_EventName(t *testing.T) {
	t.Parallel()

	got := MuteChanged{}.EventName()
	if got != "mute.changed" {
		t.Errorf("EventName = %q, want %q", got, "mute.changed")
	}
}

func TestSceneChanged_EventName(t *testing.T) {
	t.Parallel()

	if got := (SceneChanged{}).EventName(); got != "scene.changed" {
		t.Errorf("EventName = %q, want %q", got, "scene.changed")
	}
}

// TestStandInChanged_WireContract pins the Stand-in event's wire name and the
// constant strings other packages key on (ADR-0066): the role a Stand-in's
// address target carries and the reasons a change is published with.
func TestStandInChanged_WireContract(t *testing.T) {
	t.Parallel()

	if got := (StandInChanged{}).EventName(); got != "standin.changed" {
		t.Errorf("EventName = %q, want %q", got, "standin.changed")
	}
	for got, want := range map[string]string{
		AgentRoleStandIn:         "standin",
		StandInReasonGM:          "gm",
		StandInReasonPlayerSpoke: "player_spoke",
		StandInReasonWithdrawn:   "withdrawn",
	} {
		if got != want {
			t.Errorf("constant = %q, want %q", got, want)
		}
	}
	// A Stand-in is not an Agent Role: the role string must not collide with one.
	if AgentRoleStandIn == AgentRoleButler || AgentRoleStandIn == AgentRoleCharacter {
		t.Errorf("AgentRoleStandIn %q collides with an Agent Role", AgentRoleStandIn)
	}
}

// TestStandInChanged_SurvivesForwardStamping pins that the event crosses the
// session → process bridge with its payload intact and the session stamped —
// both switches in session.go know it.
func TestStandInChanged_SurvivesForwardStamping(t *testing.T) {
	t.Parallel()

	src, dst := NewBus(), NewBus()
	var got []StandInChanged
	On(dst, func(e StandInChanged) { got = append(got, e) })
	stop := Forward(src, dst, "sess-1")
	defer stop()

	src.Publish(StandInChanged{CharacterID: "c-1", Name: "Aravel", Active: true, Reason: StandInReasonGM})
	if len(got) != 1 {
		t.Fatalf("process bus got %d StandInChanged, want 1", len(got))
	}
	e := got[0]
	if e.SessionID != "sess-1" || SessionIDOf(e) != "sess-1" {
		t.Errorf("SessionID = %q (SessionIDOf %q), want sess-1", e.SessionID, SessionIDOf(e))
	}
	if e.CharacterID != "c-1" || e.Name != "Aravel" || !e.Active || e.Reason != StandInReasonGM {
		t.Errorf("payload changed across Forward: %+v", e)
	}
}

func TestTapeConsentChanged_EventName(t *testing.T) {
	t.Parallel()

	got := TapeConsentChanged{}.EventName()
	if got != "tape.consent_changed" {
		t.Errorf("EventName = %q, want %q", got, "tape.consent_changed")
	}
}

func TestConnectionStateChanged_EventName(t *testing.T) {
	t.Parallel()

	got := ConnectionStateChanged{}.EventName()
	if got != "connection.state" {
		t.Errorf("EventName = %q, want %q", got, "connection.state")
	}
}

// TestConnectionState_WireValues pins the connecting/connected/failed wire values.
// They are the shared voice-event taxonomy the deferred split-Mode relay path
// stays contract-compatible with (#123 AC5), so a rename here is a wire break.
func TestConnectionState_WireValues(t *testing.T) {
	t.Parallel()

	if ConnectionConnecting != "connecting" || ConnectionConnected != "connected" || ConnectionFailed != "failed" {
		t.Errorf("connection states = %q/%q/%q, want connecting/connected/failed",
			ConnectionConnecting, ConnectionConnected, ConnectionFailed)
	}
}

func TestBus_PublishDeliversToSubscriber(t *testing.T) {
	t.Parallel()

	bus := NewBus()
	var got []Event
	unsub := bus.Subscribe(func(e Event) { got = append(got, e) })
	t.Cleanup(unsub)

	bus.Publish(VADSpeechStart{Probability: 0.9})

	if len(got) != 1 {
		t.Fatalf("subscriber received %d events, want 1", len(got))
	}
	if got[0].EventName() != "vad.speech_start" {
		t.Errorf("EventName = %q, want %q", got[0].EventName(), "vad.speech_start")
	}
}

func TestBus_UnsubscribeStopsDelivery(t *testing.T) {
	t.Parallel()

	bus := NewBus()
	var got []Event
	unsub := bus.Subscribe(func(e Event) { got = append(got, e) })

	bus.Publish(VADSpeechStart{Probability: 0.9})
	unsub()
	bus.Publish(VADSpeechStart{Probability: 0.9})

	if len(got) != 1 {
		t.Errorf("after unsubscribe got %d events, want 1", len(got))
	}
}

func TestBus_PublishFansOutToMultipleSubscribers(t *testing.T) {
	t.Parallel()

	bus := NewBus()
	var a, b int
	t.Cleanup(bus.Subscribe(func(Event) { a++ }))
	t.Cleanup(bus.Subscribe(func(Event) { b++ }))

	bus.Publish(VADSpeechStart{})
	bus.Publish(VADSpeechStart{})

	if a != 2 || b != 2 {
		t.Errorf("fan-out counts: a=%d b=%d, want 2,2", a, b)
	}
}

func TestOn_DeliversOnlyMatchingType(t *testing.T) {
	t.Parallel()

	bus := NewBus()
	var starts []VADSpeechStart
	t.Cleanup(On(bus, func(e VADSpeechStart) { starts = append(starts, e) }))

	bus.Publish(VADSpeechStart{Probability: 0.9})
	bus.Publish(VADSpeechEnd{Probability: 0.1}) // ignored: different type
	bus.Publish(STTFinal{Text: "hi"})           // ignored: different type
	bus.Publish(VADSpeechStart{Probability: 0.8})

	if len(starts) != 2 {
		t.Fatalf("typed handler received %d events, want 2", len(starts))
	}
	if starts[0].Probability != 0.9 || starts[1].Probability != 0.8 {
		t.Errorf("typed handler got %+v, want probabilities 0.9 then 0.8", starts)
	}
}

func TestOn_UnsubscribeStopsDelivery(t *testing.T) {
	t.Parallel()

	bus := NewBus()
	var n int
	unsub := On(bus, func(VADSpeechStart) { n++ })

	bus.Publish(VADSpeechStart{})
	unsub()
	bus.Publish(VADSpeechStart{})

	if n != 1 {
		t.Errorf("after unsubscribe got %d events, want 1", n)
	}
}

// TestBus_DeliversInSubscriptionOrder pins the ordering guarantee: subscribers
// are invoked in the order Subscribe was called, every Publish, so a
// deterministic pipeline stays deterministic.
func TestBus_DeliversInSubscriptionOrder(t *testing.T) {
	t.Parallel()

	bus := NewBus()
	var order []int
	for i := range 5 {
		id := i
		t.Cleanup(bus.Subscribe(func(Event) { order = append(order, id) }))
	}

	for range 3 {
		order = order[:0]
		bus.Publish(VADSpeechStart{})
		for i := range 5 {
			if order[i] != i {
				t.Fatalf("delivery order = %v, want 0..4 (subscription order)", order)
			}
		}
	}
}

// TestBus_UnsubscribeDuringPublishKeepsSnapshot pins the snapshot guarantee: a
// subscriber removed by another subscriber's callback mid-fan-out still
// receives the in-flight event, and is gone from the next Publish.
func TestBus_UnsubscribeDuringPublishKeepsSnapshot(t *testing.T) {
	t.Parallel()

	bus := NewBus()
	var victimCalls int
	var unsubVictim func()
	// First subscriber removes the victim during the fan-out.
	t.Cleanup(bus.Subscribe(func(Event) {
		if unsubVictim != nil {
			unsubVictim()
		}
	}))
	unsubVictim = bus.Subscribe(func(Event) { victimCalls++ })

	bus.Publish(VADSpeechStart{}) // victim was snapshotted before removal → still called
	if victimCalls != 1 {
		t.Fatalf("victim got %d calls on the publish that removed it, want 1 (snapshot)", victimCalls)
	}

	bus.Publish(VADSpeechStart{}) // now removed → not called
	if victimCalls != 1 {
		t.Errorf("victim got %d calls after removal, want 1", victimCalls)
	}
}

// TestBus_ReentrantPublishCompletesDepthFirst pins re-entrancy: a callback that
// publishes a second event (the live AddressDetector → AddressRouted path) does
// not deadlock, and the nested delivery completes before the outer fan-out
// continues to the next subscriber.
func TestBus_ReentrantPublishCompletesDepthFirst(t *testing.T) {
	t.Parallel()

	bus := NewBus()
	var log []string
	// Subscriber A republishes a different event type on the first STTFinal.
	published := false
	t.Cleanup(On(bus, func(STTFinal) {
		log = append(log, "A:stt")
		if !published {
			published = true
			bus.Publish(AddressRouted{}) // nested
		}
	}))
	t.Cleanup(On(bus, func(AddressRouted) { log = append(log, "B:routed") }))
	// Subscriber C (registered after A) sees the outer STTFinal only after the
	// nested AddressRouted fan-out has completed.
	t.Cleanup(On(bus, func(STTFinal) { log = append(log, "C:stt") }))

	bus.Publish(STTFinal{})

	want := []string{"A:stt", "B:routed", "C:stt"}
	if len(log) != len(want) {
		t.Fatalf("delivery log = %v, want %v", log, want)
	}
	for i := range want {
		if log[i] != want[i] {
			t.Fatalf("delivery log = %v, want %v (nested publish must complete depth-first)", log, want)
		}
	}
}

func TestBus_ConcurrentPublishAndSubscribe(t *testing.T) {
	t.Parallel()

	bus := NewBus()
	var wg sync.WaitGroup
	stop := make(chan struct{})

	// Publisher goroutine.
	wg.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
				bus.Publish(VADSpeechStart{})
			}
		}
	})

	// Repeatedly subscribe and unsubscribe — the race detector catches
	// any unsynchronised access to the subs map.
	for range 100 {
		var n int
		var mu sync.Mutex
		unsub := bus.Subscribe(func(Event) {
			mu.Lock()
			n++
			mu.Unlock()
		})
		unsub()
	}
	close(stop)
	wg.Wait()
}

func TestReplayRequested_EventName(t *testing.T) {
	got := ReplayRequested{}.EventName()
	if got != "replay.requested" {
		t.Errorf("EventName = %q, want %q", got, "replay.requested")
	}
}

func TestRecordingStateChanged_EventName(t *testing.T) {
	t.Parallel()

	got := RecordingStateChanged{}.EventName()
	if got != "recording.state_changed" {
		t.Errorf("EventName = %q, want %q", got, "recording.state_changed")
	}
}
