package blob

import (
	"bytes"
	"context"
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/MrWong99/Glyphoxa/internal/storage/crypto"
)

// ErrSealed is returned by Get when a blob is sealed with a key the process does
// not hold: the key was lost or replaced without keeping the old one, or none is
// configured at all.
var ErrSealed = errors.New("blob: sealed with a key that is not configured")

// sealMagic starts every sealed payload, followed by the id of the key that
// sealed it and the crypto.Cipher envelope. The marker lives in the bytes rather
// than in a column, so it survives a backend change (ADR-0048) and an overwrite
// by an older binary, which stores plaintext, still reads as plaintext. No
// payload type the app stores (Opus/WAV/MP3 audio, raster images) starts with it.
const sealMagic = "GXB\x01"

const (
	keyIDLen      = 8
	sealHeaderLen = len(sealMagic) + keyIDLen
)

type sealKey struct {
	id     [keyIDLen]byte
	cipher *crypto.Cipher
}

// Keyring holds the keys blobs are encrypted with (ADR-0073). The primary key
// seals; every key opens, which is what makes rotation possible. A nil Keyring
// means encryption is not configured.
type Keyring struct {
	keys []sealKey // keys[0] is the primary
}

// NewKeyring builds a Keyring from 32-byte AES-256 keys.
func NewKeyring(primary []byte, previous ...[]byte) (*Keyring, error) {
	k := &Keyring{}
	for _, raw := range append([][]byte{primary}, previous...) {
		c, err := crypto.New(raw)
		if err != nil {
			return nil, fmt.Errorf("blob: key: %w", err)
		}
		sk := sealKey{cipher: c}
		// A domain-separated digest, so the id in the header says which key
		// sealed the blob and nothing about the key itself.
		sum := sha256.Sum256(append([]byte("glyphoxa blob key id\x00"), raw...))
		copy(sk.id[:], sum[:])
		k.keys = append(k.keys, sk)
	}
	return k, nil
}

// DeriveKey derives the default blob key from the app secret ($GLYPHOXA_SECRET),
// so a deployment that sets no separate blob key still encrypts its blobs, and
// never uses one key for two purposes.
func DeriveKey(appSecret []byte) ([]byte, error) {
	return hkdf.Key(sha256.New, appSecret, nil, "glyphoxa blob encryption v1", 32)
}

// PrimaryID names the key new blobs are sealed with, for logs.
func (k *Keyring) PrimaryID() string {
	return hex.EncodeToString(k.keys[0].id[:])
}

func (k *Keyring) primaryHeader() []byte {
	return append([]byte(sealMagic), k.keys[0].id[:]...)
}

// seal encrypts payload for storage at key; a nil Keyring returns it unchanged.
func (k *Keyring) seal(key string, payload []byte) ([]byte, error) {
	if k == nil {
		return payload, nil
	}
	sealed, err := k.keys[0].cipher.SealWithAAD(payload, []byte(key))
	if err != nil {
		return nil, fmt.Errorf("blob: seal %s: %w", key, err)
	}
	return append(k.primaryHeader(), sealed...), nil
}

// open returns the plaintext of a stored payload. One without the marker was
// written before encryption was configured and is returned as it is.
func (k *Keyring) open(key string, stored []byte) ([]byte, error) {
	if !bytes.HasPrefix(stored, []byte(sealMagic)) {
		return stored, nil
	}
	if len(stored) < sealHeaderLen {
		return nil, fmt.Errorf("blob: %s: truncated seal header", key)
	}
	id := stored[len(sealMagic):sealHeaderLen]
	if k != nil {
		for _, sk := range k.keys {
			if !bytes.Equal(sk.id[:], id) {
				continue
			}
			plain, err := sk.cipher.OpenWithAAD(stored[sealHeaderLen:], []byte(key))
			if err != nil {
				return nil, fmt.Errorf("blob: open %s: %w", key, err)
			}
			return plain, nil
		}
	}
	return nil, fmt.Errorf("%w: %s needs key id %x", ErrSealed, key, id)
}

// SealExisting re-seals every blob not yet sealed with the primary key: rows
// from before encryption was configured, and rows under a previous key after a
// rotation. Each row is its own short transaction, so it runs beside live
// traffic and on several replicas at once, and an interrupted run just continues
// next time. A row that cannot be opened is skipped and reported in the error.
//
// The old bytes stay in the table's dead tuples and in the WAL until Postgres
// reuses that space; docs/deploy/encryption-at-rest.md covers clearing them.
func (p *Postgres) SealExisting(ctx context.Context) (sealed int, err error) {
	if p.keys == nil {
		return 0, nil
	}
	rows, err := p.pool.Query(ctx,
		`SELECT key FROM blob WHERE substring(bytes FROM 1 FOR $1) <> $2 ORDER BY key`,
		sealHeaderLen, p.keys.primaryHeader())
	if err != nil {
		return 0, fmt.Errorf("blob: list unsealed: %w", err)
	}
	pending, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return 0, fmt.Errorf("blob: list unsealed: %w", err)
	}

	var errs []error
	for _, key := range pending {
		done, err := p.sealRow(ctx, key)
		if err != nil {
			if ctx.Err() != nil {
				return sealed, ctx.Err()
			}
			errs = append(errs, err)
			continue
		}
		if done {
			sealed++
		}
	}
	return sealed, errors.Join(errs...)
}

// sealRow re-seals one row under a row lock, so a concurrent Put or a second
// replica's sweep can never be overwritten with older bytes. It reports false
// when the row is gone or was sealed in the meantime.
func (p *Postgres) sealRow(ctx context.Context, key string) (bool, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("blob: seal %s: begin: %w", key, err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var stored []byte
	err = tx.QueryRow(ctx, `SELECT bytes FROM blob WHERE key = $1 FOR UPDATE`, key).Scan(&stored)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("blob: seal %s: read: %w", key, err)
	}
	if bytes.HasPrefix(stored, p.keys.primaryHeader()) {
		return false, nil
	}
	plain, err := p.keys.open(key, stored)
	if err != nil {
		return false, err
	}
	resealed, err := p.keys.seal(key, plain)
	if err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `UPDATE blob SET bytes = $2 WHERE key = $1`, key, resealed); err != nil {
		return false, fmt.Errorf("blob: seal %s: write: %w", key, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("blob: seal %s: commit: %w", key, err)
	}
	return true, nil
}
