package voice

import (
	"context"
	"runtime"
	"sync"
	"weak"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/voice"
)

// clientLocks maps each disgo *bot.Client (keyed by weak.Pointer so closed
// clients are garbage-collected normally) to a per-client mutex serializing
// voice-manager connection map mutations (CreateConn, RemoveConn, conn.Close)
// against [CloseClient] (#799).
//
// disgo v0.21.0's voice.Manager.Close still snapshots m.conns under connsMu,
// drops the lock, iterates that same map while each conn.Close calls RemoveConn
// (deleting from m.conns), and finally reassigns m.conns without holding
// connsMu. That races both our own CreateConn/RemoveConn calls and disgo's
// internal handleGatewayClose / HandleVoiceStateUpdate / HandleVoiceServerUpdate
// goroutines, causing a fatal Go runtime concurrent map read/write crash.
var (
	clientLocksMu sync.Mutex
	clientLocks   = map[weak.Pointer[bot.Client]]*sync.Mutex{}
)

// clientLock returns the per-client mutex for client, creating one on first
// use and attaching a GC cleanup so the map entry is reclaimed once client
// becomes unreachable.
func clientLock(client *bot.Client) *sync.Mutex {
	wp := weak.Make(client)
	clientLocksMu.Lock()
	defer clientLocksMu.Unlock()
	if mu, ok := clientLocks[wp]; ok {
		return mu
	}
	mu := &sync.Mutex{}
	clientLocks[wp] = mu
	runtime.AddCleanup(client, deleteClientLock, wp)
	return mu
}

func deleteClientLock(wp weak.Pointer[bot.Client]) {
	clientLocksMu.Lock()
	delete(clientLocks, wp)
	clientLocksMu.Unlock()
}

// closeVoiceManager tears down every live voice connection on vm while holding
// client's per-client mutex, bypassing disgo v0.21.0's buggy VoiceManager.Close
// (#799). Snapshotting via vm.Conns() holds disgo's connsMu, and closing each
// conn removes it via removeConnFunc -> RemoveConn under connsMu — so every
// access to m.conns (including disgo-internal handleGatewayClose and gateway
// voice-state/server events) stays serialized under connsMu.
func closeVoiceManager(ctx context.Context, client *bot.Client, vm voice.Manager) {
	mu := clientLock(client)
	mu.Lock()
	defer mu.Unlock()

	var conns []voice.Conn
	for conn := range vm.Conns() {
		conns = append(conns, conn)
	}
	for _, conn := range conns {
		conn.Close(ctx)
	}
}

// CloseClient closes client safely without invoking disgo v0.21.0's racy
// VoiceManager.Close (#799). Voice connections are snapshotted and closed under
// client's per-client mutex (serializing against [Manager] and [Session] voice
// operations), then the mutex is released BEFORE closing Gateway, Rest,
// ShardManager, and HTTPServer (mirroring disgo@v0.21.0/bot/client.go Close)
// so a Gateway.Close stalled on the IDENTIFY pacer (S9) cannot wedge borrowed
// voice sessions' teardown.
//
// Every path that closes a *bot.Client which may have live voice connections
// must call CloseClient rather than client.Close directly. A nil client is a
// no-op.
func CloseClient(ctx context.Context, client *bot.Client) {
	if client == nil {
		return
	}
	if vm := client.VoiceManager; vm != nil {
		closeVoiceManager(ctx, client, vm)
	}
	if client.Gateway != nil {
		client.Gateway.Close(ctx)
	}
	if client.Rest != nil {
		client.Rest.Close(ctx)
	}
	if client.ShardManager != nil {
		client.ShardManager.Close(ctx)
	}
	if client.HTTPServer != nil {
		client.HTTPServer.Close(ctx)
	}
}
