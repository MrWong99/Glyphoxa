package presence

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	disgovoice "github.com/disgoorg/disgo/voice"
	"github.com/disgoorg/snowflake/v2"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"

	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/storage/crypto"
	gxvoice "github.com/MrWong99/Glyphoxa/pkg/voice"
)

// raceVoiceConn models disgo's voice.Conn Close path for #799: it waits briefly
// (simulating gateway/UDP teardown I/O) and then invokes disgo's remove callback,
// which calls VoiceManager.RemoveConn and mutates m.conns.
type raceVoiceConn struct {
	disgovoice.Conn
	remove func()
}

func (c *raceVoiceConn) Open(context.Context, snowflake.ID, bool, bool) error { return nil }
func (c *raceVoiceConn) SetOpusFrameProvider(disgovoice.OpusFrameProvider)    {}
func (c *raceVoiceConn) SetOpusFrameReceiver(disgovoice.OpusFrameReceiver)    {}
func (c *raceVoiceConn) Close(context.Context) {
	time.Sleep(200 * time.Microsecond)
	c.remove()
}

func newVoiceRaceClient() *bot.Client {
	vm := disgovoice.NewManager(nil, 1, disgovoice.WithConnCreateFunc(
		func(_, _ snowflake.ID, _ disgovoice.StateUpdateFunc, remove func(), _ ...disgovoice.ConnConfigOpt) disgovoice.Conn {
			return &raceVoiceConn{remove: remove}
		},
	))
	return &bot.Client{VoiceManager: vm}
}

// TestInvalidateVsConcurrentVoiceOpenClose is the #799 regression test: it
// drives Clients.invalidate (using the real production closeClient ->
// gxvoice.CloseClient path via closeBounded) against concurrent voice
// connection open/close on the same standing *bot.Client under -race.
func TestInvalidateVsConcurrentVoiceOpenClose(t *testing.T) {
	cipher, err := crypto.New(make([]byte, 32))
	if err != nil {
		t.Fatalf("crypto.New: %v", err)
	}

	for round := 0; round < 50; round++ {
		store := newFakeTenantStore()
		tenantID := uuid.New()
		store.set(tenantID, storage.DeploymentConfig{GuildID: "1"})

		reg := NewRegistry(NewGate(gmInTenants{}, fakeTenants{}), nil)
		// Keep c.closeClient at its production default (gxvoice.CloseClient)
		// so this test exercises the real closeBounded -> CloseClient guard.
		c := NewClients(store, cipher, reg, "shared-central-token", nil)
		c.build = func(string) (*bot.Client, error) { return newVoiceRaceClient(), nil }
		c.open = func(context.Context, *bot.Client) error { return nil }
		c.register = func(context.Context, *bot.Client, string, []discord.ApplicationCommandCreate) error { return nil }

		client, err := c.ClientForTenant(context.Background(), tenantID)
		if err != nil {
			t.Fatalf("round %d ClientForTenant: %v", round, err)
		}

		// Populate several live voice connections on the standing client so
		// disgo's VoiceManager.Close iterates a non-trivial m.conns map.
		seedMgr := gxvoice.NewManager(client, gxvoice.WithDave(false))
		seeded := make([]*gxvoice.Session, 0, 3)
		for g := snowflake.ID(1); g <= 3; g++ {
			s, err := seedMgr.Open(context.Background(), g, 10)
			if err != nil {
				t.Fatalf("round %d seed Open(%d): %v", round, g, err)
			}
			seeded = append(seeded, s)
		}

		var wg sync.WaitGroup
		wg.Add(3)

		// Goroutine 1: terminal gateway death invalidates and closes the standing client.
		go func() {
			defer wg.Done()
			c.invalidate(client, &websocket.CloseError{Code: 4004, Text: "Authentication failed"})
		}()

		// Goroutine 2: a concurrent voice loop opening and closing connections
		// on another guild sharing the same standing client.
		go func() {
			defer wg.Done()
			mgr := gxvoice.NewManager(client, gxvoice.WithDave(false))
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

		// Goroutine 3: teardown of the pre-existing voice sessions on the same client.
		go func() {
			defer wg.Done()
			for _, s := range seeded {
				_ = s.Close()
			}
			_ = seedMgr.Close()
		}()

		wg.Wait()

		if st := c.IntegrationStatus(tenantID); st.State != IntegrationFailed {
			t.Fatalf("round %d status = %q, want %q", round, st.State, IntegrationFailed)
		}
		c.Close()
	}
}

// TestClientsCloseVsConcurrentVoiceOpenClose ensures Clients.Close (process
// shutdown) and detachFromEntry (token switch / setWaiting) are also guarded
// against concurrent voice connection open/close via closeBounded.
func TestClientsCloseVsConcurrentVoiceOpenClose(t *testing.T) {
	cipher, err := crypto.New(make([]byte, 32))
	if err != nil {
		t.Fatalf("crypto.New: %v", err)
	}

	for round := 0; round < 25; round++ {
		store := newFakeTenantStore()
		tenantID := uuid.New()
		store.set(tenantID, storage.DeploymentConfig{GuildID: "1"})

		reg := NewRegistry(NewGate(gmInTenants{}, fakeTenants{}), nil)
		c := NewClients(store, cipher, reg, "shared-central-token", nil)
		c.build = func(string) (*bot.Client, error) { return newVoiceRaceClient(), nil }
		c.open = func(context.Context, *bot.Client) error { return nil }
		c.register = func(context.Context, *bot.Client, string, []discord.ApplicationCommandCreate) error { return nil }

		client, err := c.ClientForTenant(context.Background(), tenantID)
		if err != nil {
			t.Fatalf("round %d ClientForTenant: %v", round, err)
		}

		seedMgr := gxvoice.NewManager(client, gxvoice.WithDave(false))
		for g := snowflake.ID(1); g <= 3; g++ {
			if _, err := seedMgr.Open(context.Background(), g, 10); err != nil {
				t.Fatalf("round %d seed Open(%d): %v", round, g, err)
			}
		}

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			if round%2 == 0 {
				c.Close()
			} else {
				c.setWaiting(tenantID)
				c.Close()
			}
		}()
		go func() {
			defer wg.Done()
			mgr := gxvoice.NewManager(client, gxvoice.WithDave(false))
			for i := 0; i < 10; i++ {
				s, err := mgr.Open(context.Background(), 100, 10)
				if err != nil {
					t.Errorf("round %d Open(100): %v", round, err)
					return
				}
				_ = s.Close()
				_ = mgr.Close()
			}
			_ = seedMgr.Close()
		}()
		wg.Wait()
	}
}
