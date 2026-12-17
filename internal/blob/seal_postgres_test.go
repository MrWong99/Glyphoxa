//go:build integration

package blob_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/MrWong99/Glyphoxa/internal/blob"
	"github.com/MrWong99/Glyphoxa/internal/limits"
)

func keyring(t *testing.T, primary byte, previous ...byte) *blob.Keyring {
	t.Helper()
	var prev [][]byte
	for _, b := range previous {
		prev = append(prev, bytes.Repeat([]byte{b}, 32))
	}
	k, err := blob.NewKeyring(bytes.Repeat([]byte{primary}, 32), prev...)
	if err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}
	return k
}

func clipKey(t *testing.T, tenant uuid.UUID) string {
	t.Helper()
	key, err := blob.Key(tenant, "highlight", uuid.New(), "clip.opus")
	if err != nil {
		t.Fatalf("Key: %v", err)
	}
	return key
}

func rawRow(t *testing.T, pool *pgxpool.Pool, key string) (raw []byte, size int64) {
	t.Helper()
	if err := pool.QueryRow(context.Background(),
		`SELECT bytes, size FROM blob WHERE key = $1`, key).Scan(&raw, &size); err != nil {
		t.Fatalf("read raw row: %v", err)
	}
	return raw, size
}

func putClip(t *testing.T, s blob.Store, key string, payload []byte) {
	t.Helper()
	if err := s.Put(context.Background(), key, "audio/ogg", bytes.NewReader(payload), int64(len(payload))); err != nil {
		t.Fatalf("Put: %v", err)
	}
}

func get(s blob.Store, key string) ([]byte, blob.Meta, error) {
	rc, meta, err := s.Get(context.Background(), key)
	if err != nil {
		return nil, meta, err
	}
	defer rc.Close()
	data, err := io.ReadAll(rc)
	return data, meta, err
}

func TestSealedBlobIsUnreadableInTheTable(t *testing.T) {
	plainStore, pool := newStore(t)
	store := plainStore.WithKeyring(keyring(t, 1))
	tenant := seedTenant(t, pool, "sealed")
	key := clipKey(t, tenant)
	payload := []byte("OggS the recorded voice of a player")
	putClip(t, store, key, payload)

	raw, size := rawRow(t, pool, key)
	if bytes.Contains(raw, payload) || bytes.Contains(raw, payload[:8]) {
		t.Fatal("the table holds the plaintext")
	}
	if size != int64(len(payload)) {
		t.Fatalf("size column = %d, want the plaintext size %d", size, len(payload))
	}
	got, meta, err := get(store, key)
	if err != nil || !bytes.Equal(got, payload) || meta.Size != int64(len(payload)) {
		t.Fatalf("Get = %q, size %d, %v", got, meta.Size, err)
	}

	// The <audio> scrubber: a Range over the plaintext.
	req := httptest.NewRequest(http.MethodGet, "/clip", nil)
	req.Header.Set("Range", "bytes=5-7")
	rec := httptest.NewRecorder()
	if err := blob.Serve(rec, req, store, key, blob.ServeOptions{}); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	if rec.Code != http.StatusPartialContent || rec.Body.String() != "the" {
		t.Fatalf("range = %d %q, want 206 \"the\"", rec.Code, rec.Body.String())
	}
}

func TestSealedBlobQuotaCountsPlaintext(t *testing.T) {
	plainStore, pool := newStore(t)
	tenant := seedTenant(t, pool, "sealed-quota")
	for name, store := range map[string]*blob.Postgres{
		"keys then quota": plainStore.WithKeyring(keyring(t, 1)).WithTenantQuota(tenBytes),
		"quota then keys": plainStore.WithTenantQuota(tenBytes).WithKeyring(keyring(t, 1)),
	} {
		key := clipKey(t, tenant)
		putClip(t, store, key, []byte("0123456789"))
		if raw, _ := rawRow(t, pool, key); bytes.Contains(raw, []byte("0123456789")) {
			t.Errorf("%s: stored in plaintext", name)
		}
		err := store.Put(context.Background(), clipKey(t, tenant), "audio/ogg", bytes.NewReader([]byte("x")), 1)
		var exceeded *limits.ExceededError
		if !errors.As(err, &exceeded) {
			t.Errorf("%s: err = %v, want the quota error", name, err)
		}
		if err := store.Delete(context.Background(), key); err != nil {
			t.Fatalf("Delete: %v", err)
		}
	}
}

func tenBytes(context.Context, uuid.UUID) (int64, error) { return 10, nil }

// The sweep seals plaintext rows, re-seals rows under an old key, skips what it
// cannot open, and changes nothing on a second run.
func TestSealExisting(t *testing.T) {
	ctx := context.Background()
	plainStore, pool := newStore(t)
	tenant := seedTenant(t, pool, "sweep")
	legacy, rotated, lost := clipKey(t, tenant), clipKey(t, tenant), clipKey(t, tenant)
	putClip(t, plainStore, legacy, []byte("OggS legacy"))
	putClip(t, plainStore.WithKeyring(keyring(t, 1)), rotated, []byte("OggS rotated"))
	putClip(t, plainStore.WithKeyring(keyring(t, 9)), lost, []byte("OggS lost"))
	t.Cleanup(func() { _ = plainStore.Delete(ctx, lost) })
	before, _ := rawRow(t, pool, lost)

	if n, err := plainStore.SealExisting(ctx); n != 0 || err != nil {
		t.Fatalf("keyless sweep = %d, %v; want a no-op", n, err)
	}

	store := plainStore.WithKeyring(keyring(t, 2, 1))
	n, err := store.SealExisting(ctx)
	if !errors.Is(err, blob.ErrSealed) {
		t.Fatalf("sweep err = %v, want ErrSealed for the lost key", err)
	}
	if n < 2 {
		t.Fatalf("sweep sealed %d rows, want at least 2", n)
	}

	// Only the new key is needed afterwards.
	newOnly := plainStore.WithKeyring(keyring(t, 2))
	for key, want := range map[string]string{legacy: "OggS legacy", rotated: "OggS rotated"} {
		if raw, size := rawRow(t, pool, key); bytes.Contains(raw, []byte(want)) || size != int64(len(want)) {
			t.Errorf("%q: plaintext left in the table or size changed to %d", want, size)
		}
		if got, _, err := get(newOnly, key); err != nil || string(got) != want {
			t.Errorf("Get after sweep = %q, %v; want %q", got, err, want)
		}
	}
	if after, _ := rawRow(t, pool, lost); !bytes.Equal(before, after) {
		t.Error("the sweep changed a blob it could not open")
	}
	if n, _ := store.SealExisting(ctx); n != 0 {
		t.Errorf("second sweep sealed %d rows, want 0", n)
	}
}
