package voice

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"testing"
	"time"
	"weak"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/gateway"
	disgovoice "github.com/disgoorg/disgo/voice"
	"github.com/disgoorg/snowflake/v2"
)

// closeRaceConn is a minimal disgo voice.Conn whose Close mimics real network
// teardown latency before invoking disgo's removeConnFunc (which calls
// VoiceManager.RemoveConn and mutates m.conns). This reproduces the exact
// #799 race window in disgo v0.20.0's VoiceManager.Close.
type closeRaceConn struct {
	disgovoice.Conn
	remove  func()
	openErr error
}

func (f *closeRaceConn) Open(context.Context, snowflake.ID, bool, bool) error {
	return f.openErr
}

func (f *closeRaceConn) SetOpusFrameProvider(disgovoice.OpusFrameProvider)    {}
func (f *closeRaceConn) SetOpusFrameReceiver(disgovoice.OpusFrameReceiver)    {}
func (f *closeRaceConn) HandleVoiceStateUpdate(gateway.EventVoiceStateUpdate) {}
func (f *closeRaceConn) HandleVoiceServerUpdate(gateway.EventVoiceServerUpdate) {
}

func (f *closeRaceConn) Close(context.Context) {
	time.Sleep(200 * time.Microsecond)
	f.remove()
}

// blockingCloseGateway is a minimal gateway.Gateway whose Close signals entry
// and blocks until release is closed (simulating disgo's S9 IDENTIFY-pacer
// Gateway.Close stall).
type blockingCloseGateway struct {
	gateway.Gateway
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (g *blockingCloseGateway) Close(context.Context) {
	g.once.Do(func() { close(g.entered) })
	<-g.release
}

func newRaceTestClient(openErrForGuild func(snowflake.ID) error) *bot.Client {
	vm := disgovoice.NewManager(nil, 1, disgovoice.WithConnCreateFunc(
		func(guildID, _ snowflake.ID, _ disgovoice.StateUpdateFunc, remove func(), _ ...disgovoice.ConnConfigOpt) disgovoice.Conn {
			var openErr error
			if openErrForGuild != nil {
				openErr = openErrForGuild(guildID)
			}
			return &closeRaceConn{remove: remove, openErr: openErr}
		},
	))
	return &bot.Client{VoiceManager: vm}
}

func TestCloseClientNil(t *testing.T) {
	CloseClient(context.Background(), nil)
}

// TestCloseClientVsConcurrentVoiceOps pins #799: disgo v0.20.0's
// VoiceManager.Close iterates m.conns without holding connsMu while
// CreateConn/RemoveConn/conn.Close mutate that same map. Serializing via the
// per-client mutex and snapshotting via vm.Conns() must keep concurrent
// Manager.Open, Session.Close, Manager.Close, and CloseClient race-free across
// multiple managers sharing one *bot.Client.
func TestCloseClientVsConcurrentVoiceOps(t *testing.T) {
	errJoinFailed := errors.New("join failed")

	for round := 0; round < 50; round++ {
		client := newRaceTestClient(func(guild snowflake.ID) error {
			if guild == 200 {
				return errJoinFailed
			}
			return nil
		})

		// Seed several live voice connections on the shared client so
		// CloseClient closes multiple conns in m.conns.
		seedMgr := NewManager(client, WithDave(false))
		seeded := make([]*Session, 0, 3)
		for g := snowflake.ID(1); g <= 3; g++ {
			s, err := seedMgr.Open(context.Background(), g, 10)
			if err != nil {
				t.Fatalf("round %d seed Open(%d): %v", round, g, err)
			}
			seeded = append(seeded, s)
		}

		var wg sync.WaitGroup
		wg.Add(4)

		// Goroutine 1: close the shared client (simulates presence.Clients.invalidate).
		go func() {
			defer wg.Done()
			CloseClient(context.Background(), client)
		}()

		// Goroutine 2: another session's voice loop opening and closing on guild 100.
		go func() {
			defer wg.Done()
			mgr := NewManager(client, WithDave(false))
			for i := 0; i < 10; i++ {
				s, err := mgr.Open(context.Background(), 100, 10)
				if err != nil {
					t.Errorf("round %d Open(100): %v", round, err)
					return
				}
				_ = s.Close()
				_ = mgr.Close()
			}
		}()

		// Goroutine 3: a voice loop whose Open fails and unwinds (conn.Close + RemoveConn).
		go func() {
			defer wg.Done()
			mgr := NewManager(client, WithDave(false))
			for i := 0; i < 10; i++ {
				_, _ = mgr.Open(context.Background(), 200, 10)
			}
			_ = mgr.Close()
		}()

		// Goroutine 4: direct Session.Close + seedMgr.Close on the pre-seeded guilds.
		go func() {
			defer wg.Done()
			for _, s := range seeded {
				_ = s.Close()
			}
			_ = seedMgr.Close()
		}()

		wg.Wait()
	}
}

// TestCloseClientVsDisgoInternalRemoveAndVoiceEvents pins the two disgo-internal
// race paths bypassed by CloseClient (#799):
//  1. An unwrapped conn.Close (simulating disgo's connImpl.handleGatewayClose
//     invoking removeConnFunc -> RemoveConn without clientLock).
//  2. Live gateway voice events (HandleVoiceStateUpdate / HandleVoiceServerUpdate
//     calling GetConn under connsMu) arriving during CloseClient.
//
// Because CloseClient snapshots via vm.Conns() under connsMu instead of calling
// disgo v0.20.0's unlocked VoiceManager.Close, both paths stay race-free.
func TestCloseClientVsDisgoInternalRemoveAndVoiceEvents(t *testing.T) {
	for round := 0; round < 50; round++ {
		var (
			rawMu    sync.Mutex
			rawConns []disgovoice.Conn
		)
		vm := disgovoice.NewManager(nil, 1, disgovoice.WithConnCreateFunc(
			func(_, _ snowflake.ID, _ disgovoice.StateUpdateFunc, remove func(), _ ...disgovoice.ConnConfigOpt) disgovoice.Conn {
				c := &closeRaceConn{remove: remove}
				rawMu.Lock()
				rawConns = append(rawConns, c)
				rawMu.Unlock()
				return c
			},
		))
		client := &bot.Client{VoiceManager: vm}

		seedMgr := NewManager(client, WithDave(false))
		for g := snowflake.ID(1); g <= 4; g++ {
			if _, err := seedMgr.Open(context.Background(), g, 10); err != nil {
				t.Fatalf("round %d seed Open(%d): %v", round, g, err)
			}
		}

		var wg sync.WaitGroup
		wg.Add(3)

		// Goroutine 1: CloseClient tearing down the client.
		go func() {
			defer wg.Done()
			CloseClient(context.Background(), client)
		}()

		// Goroutine 2: disgo-internal handleGatewayClose calling unwrapped
		// conn.Close -> removeConnFunc -> RemoveConn without clientLock.
		go func() {
			defer wg.Done()
			rawMu.Lock()
			conns := append([]disgovoice.Conn(nil), rawConns...)
			rawMu.Unlock()
			for _, c := range conns {
				c.Close(context.Background())
			}
		}()

		// Goroutine 3: live gateway voice events arriving concurrently (GetConn).
		go func() {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				g := snowflake.ID((i % 4) + 1)
				vm.HandleVoiceStateUpdate(gateway.EventVoiceStateUpdate{
					VoiceState: discord.VoiceState{GuildID: g},
				})
				vm.HandleVoiceServerUpdate(gateway.EventVoiceServerUpdate{
					GuildID: g,
				})
			}
		}()

		wg.Wait()
		_ = seedMgr.Close()
	}
}

// TestCloseClientGatewayHangDoesNotBlockVoiceOps verifies that CloseClient
// releases clientLock(client) BEFORE calling client.Gateway.Close(ctx).
// Under S9, Gateway.Close can block for minutes waiting on the IDENTIFY pacer;
// holding clientLock across it would stall borrowed Sessions' Close/Open for
// minutes past sessionLeaveTimeout while holding Session.playMu.
func TestCloseClientGatewayHangDoesNotBlockVoiceOps(t *testing.T) {
	gw := &blockingCloseGateway{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	client := newRaceTestClient(nil)
	client.Gateway = gw

	mgr := NewManager(client, WithDave(false))
	sess, err := mgr.Open(context.Background(), 1, 10)
	if err != nil {
		t.Fatalf("seed Open: %v", err)
	}

	closeDone := make(chan struct{})
	go func() {
		defer close(closeDone)
		CloseClient(context.Background(), client)
	}()

	select {
	case <-gw.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("CloseClient did not reach Gateway.Close")
	}

	// Gateway.Close is now blocked; voice ops on the same client must NOT block.
	opsDone := make(chan error, 1)
	go func() {
		_ = sess.Close()
		s2, err := mgr.Open(context.Background(), 2, 10)
		if err != nil {
			opsDone <- err
			return
		}
		_ = s2.Close()
		_ = mgr.Close()
		opsDone <- nil
	}()

	select {
	case err := <-opsDone:
		if err != nil {
			t.Fatalf("voice ops while Gateway.Close blocked: %v", err)
		}
	case <-time.After(2 * time.Second):
		close(gw.release)
		t.Fatal("voice ops deadlocked/stalled while CloseClient was blocked in Gateway.Close")
	}

	close(gw.release)
	select {
	case <-closeDone:
	case <-time.After(2 * time.Second):
		t.Fatal("CloseClient did not finish after Gateway.Close was released")
	}
}

// TestClientLockCleanupOnGC verifies that closed *bot.Client entries are
// removed from clientLocks once garbage-collected, so long-running processes
// with client rebuilds do not leak entries or clients.
func TestClientLockCleanupOnGC(t *testing.T) {
	var wp weak.Pointer[bot.Client]
	func() {
		cl := &bot.Client{}
		wp = weak.Make(cl)
		_ = clientLock(cl)
		runtime.KeepAlive(cl)
	}()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		runtime.GC()
		clientLocksMu.Lock()
		_, stillPresent := clientLocks[wp]
		clientLocksMu.Unlock()
		if !stillPresent {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("clientLocks entry was not reclaimed after *bot.Client became unreachable")
}

// TestLockedVoiceConnPreservesMediaLivenessInterface pins that lockedVoiceConn
// keeps the UDP()/Gateway() methods Session.MediaLiveness type-asserts on.
func TestLockedVoiceConnPreservesMediaLivenessInterface(t *testing.T) {
	var vc voiceConn = &lockedVoiceConn{mu: &sync.Mutex{}}
	if _, ok := vc.(interface {
		UDP() disgovoice.UDPConn
		Gateway() disgovoice.Gateway
	}); !ok {
		t.Fatal("lockedVoiceConn does not satisfy the UDP()/Gateway() interface expected by Session.MediaLiveness")
	}
}
