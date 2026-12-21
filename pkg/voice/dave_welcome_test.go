//go:build dave

package voice

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/binary"
	"log/slog"
	"sync"
	"testing"

	"github.com/disgoorg/godave"
	davesession "github.com/thomas-vilte/dave-go/session"
	"github.com/thomas-vilte/mls-go"
	"github.com/thomas-vilte/mls-go/ciphersuite"
	"github.com/thomas-vilte/mls-go/credentials"
	memorystore "github.com/thomas-vilte/mls-go/storage/memory"
)

type recordingDaveCallbacks struct {
	mu             sync.Mutex
	keyPackages    [][]byte
	invalidCommits []uint16
}

func (c *recordingDaveCallbacks) SendMLSKeyPackage(kp []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.keyPackages = append(c.keyPackages, append([]byte(nil), kp...))
	return nil
}

func (c *recordingDaveCallbacks) SendMLSCommitWelcome([]byte) error { return nil }
func (c *recordingDaveCallbacks) SendReadyForTransition(uint16) error {
	return nil
}
func (c *recordingDaveCallbacks) SendInvalidCommitWelcome(transitionID uint16) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.invalidCommits = append(c.invalidCommits, transitionID)
	return nil
}

func (c *recordingDaveCallbacks) lastKeyPackage() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.keyPackages) == 0 {
		return nil
	}
	return c.keyPackages[len(c.keyPackages)-1]
}

func (c *recordingDaveCallbacks) invalidCommitCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.invalidCommits)
}

func encodeVLBytes(b []byte) []byte {
	n := len(b)
	var hdr []byte
	switch {
	case n < 0x40:
		hdr = []byte{byte(n)}
	case n < 0x4000:
		hdr = []byte{byte(0x40 | (n >> 8)), byte(n)}
	default:
		hdr = []byte{byte(0x80 | (n >> 24)), byte(n >> 16), byte(n >> 8), byte(n)}
	}
	return append(hdr, b...)
}

func testExternalSenderPackage(t *testing.T) []byte {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate external sender key: %v", err)
	}
	ecdhPub, err := priv.PublicKey.ECDH()
	if err != nil {
		t.Fatalf("convert external sender key to ECDH: %v", err)
	}
	cred := credentials.NewBasicCredentialFromUint64(1)
	return append(encodeVLBytes(ecdhPub.Bytes()), cred.Marshal()...)
}

// TestDaveSession_Op25ThenWelcomeSameChannelID pins the regression from
// thomas-vilte/dave-go#67: when Discord sends Op 25 (ExternalSenderPackage)
// before Op 30 (Welcome) for the SAME channel-derived 8-byte big-endian
// group_id, the session must join the Welcome cleanly without rejecting it as
// "mls: group already exists", sending Op 31 (InvalidCommitWelcome), or
// entering degraded state.
func TestDaveSession_Op25ThenWelcomeSameChannelID(t *testing.T) {
	const (
		channelID godave.ChannelID = 1476280943785283616
		botUserID godave.UserID    = "1477441235500400671"
		peerID    uint64           = 1573408679439499344
	)

	cb := &recordingDaveCallbacks{}
	create := WrapDaveSessionCreate(davesession.CreateFunc())
	sess := create(slog.New(slog.DiscardHandler), botUserID, cb)
	t.Cleanup(func() { _ = sess.Close() })

	sess.SetChannelID(channelID)
	sess.OnSelectProtocolAck(1)

	botKP := cb.lastKeyPackage()
	if len(botKP) == 0 {
		t.Fatal("expected initial KeyPackage after OnSelectProtocolAck(1)")
	}

	// Step 1: Discord sends Op 25 (ExternalSenderPackage). dave-go eagerly
	// creates a local epoch-0 MLS group keyed by big-endian(channelID).
	extPkg := testExternalSenderPackage(t)
	sess.OnDaveMLSExternalSenderPackage(extPkg)

	// Step 2: An existing peer in the same voice channel invites the bot into
	// the channel's MLS group (same 8-byte big-endian channelID as group_id).
	ctx := context.Background()
	peerIdentity := binary.BigEndian.AppendUint64(nil, peerID)
	store := memorystore.NewStore()
	peer, err := mls.NewClient(peerIdentity, ciphersuite.MLS128DHKEMP256,
		mls.WithStorage(store, store),
		mls.WithCacheStrategy(mls.CacheNone),
	)
	if err != nil {
		t.Fatalf("mls.NewClient(peer): %v", err)
	}
	peerKP, err := peer.FreshKeyPackageBytes(ctx)
	if err != nil {
		t.Fatalf("peer.FreshKeyPackageBytes: %v", err)
	}
	groupID := binary.BigEndian.AppendUint64(nil, uint64(channelID))
	if _, err := peer.CreateGroupWithExternalSender(ctx, groupID, peerKP, extPkg); err != nil {
		t.Fatalf("peer.CreateGroupWithExternalSender: %v", err)
	}
	_, welcome, err := peer.InviteMember(ctx, groupID, botKP)
	if err != nil {
		t.Fatalf("peer.InviteMember: %v", err)
	}

	// Step 3: Discord delivers Op 30 (Welcome, transition_id=0) for that group.
	sess.OnDaveMLSWelcome(0, welcome)

	if got := cb.invalidCommitCount(); got != 0 {
		t.Fatalf("SendInvalidCommitWelcome called %d times, want 0 (thomas-vilte/dave-go#67)", got)
	}
	if !sess.Ready() {
		t.Fatal("session.Ready() = false after initial Welcome, want true")
	}

	// Unwrap reapableDaveSession to inspect dave-go's own stats when available.
	if wrap, ok := sess.(*reapableDaveSession); ok {
		if ds, ok := wrap.Session.(*davesession.Session); ok {
			st := ds.Stats()
			if st.WelcomesJoined != 1 || st.WelcomesFailed != 0 || st.RecoveryAttempts != 0 {
				t.Fatalf("dave stats = %+v, want WelcomesJoined=1 WelcomesFailed=0 RecoveryAttempts=0", st)
			}
		}
	}
}
