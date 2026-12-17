package main

import (
	"context"
	"encoding/base64"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"github.com/MrWong99/Glyphoxa/internal/blob"
)

// blobKeyring resolves the keys blobs are encrypted with (ADR-0073):
//
//   - $GLYPHOXA_BLOB_KEY, when set, seals new blobs. Otherwise the key derived
//     from $GLYPHOXA_SECRET does.
//   - The derived key and every key in $GLYPHOXA_BLOB_KEY_PREVIOUS (comma
//     separated) still open older blobs, until the boot sweep has re-sealed them.
//
// With neither variable set it returns nil: blobs are stored in plaintext, the
// same keyless posture as provider credentials (ADR-0004). A malformed blob key
// is an error, never a silent fall-back to plaintext.
func blobKeyring() (*blob.Keyring, error) {
	var keys [][]byte
	add := func(name, value string) error {
		key, err := decodeKey(value)
		if err != nil {
			return fmt.Errorf("$%s %w", name, err)
		}
		keys = append(keys, key)
		return nil
	}

	if v := strings.TrimSpace(os.Getenv("GLYPHOXA_BLOB_KEY")); v != "" {
		if err := add("GLYPHOXA_BLOB_KEY", v); err != nil {
			return nil, err
		}
	}
	// A malformed app secret is reported by appCipher and leaves credentials
	// disabled rather than stopping the boot; blobs follow that posture unless
	// they have a key of their own.
	if secret, err := decodeKey(os.Getenv("GLYPHOXA_SECRET")); err == nil {
		derived, err := blob.DeriveKey(secret)
		if err != nil {
			return nil, fmt.Errorf("derive blob key: %w", err)
		}
		keys = append(keys, derived)
	}
	if len(keys) == 0 {
		if strings.TrimSpace(os.Getenv("GLYPHOXA_BLOB_KEY_PREVIOUS")) != "" {
			return nil, fmt.Errorf("$GLYPHOXA_BLOB_KEY_PREVIOUS is set but there is no current key: set $GLYPHOXA_BLOB_KEY or $GLYPHOXA_SECRET")
		}
		return nil, nil
	}
	for _, v := range strings.Split(os.Getenv("GLYPHOXA_BLOB_KEY_PREVIOUS"), ",") {
		if v = strings.TrimSpace(v); v == "" {
			continue
		}
		if err := add("GLYPHOXA_BLOB_KEY_PREVIOUS", v); err != nil {
			return nil, err
		}
	}
	return blob.NewKeyring(keys[0], keys[1:]...)
}

// decodeKey decodes a base64 AES-256 key.
func decodeKey(value string) ([]byte, error) {
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(value))
	if err != nil {
		return nil, fmt.Errorf("must be base64 (generate with `openssl rand -base64 32`): %w", err)
	}
	if len(key) != 32 {
		return nil, fmt.Errorf("must decode to exactly 32 bytes (generate with `openssl rand -base64 32`), got %d", len(key))
	}
	return key, nil
}

// warnPlaintextBlobs says once at boot that blobs are not encrypted.
func warnPlaintextBlobs(log *slog.Logger, keys *blob.Keyring) {
	if keys == nil {
		log.Warn("blob encryption is disabled: clips and images are stored in plaintext until $GLYPHOXA_SECRET or $GLYPHOXA_BLOB_KEY is set")
	}
}

// sealExistingBlobs encrypts the blobs written before encryption was configured
// or under a previous key. It runs in the background of the web tier's boot: the
// store reads both forms, so nothing waits for it.
func sealExistingBlobs(ctx context.Context, log *slog.Logger, store *blob.Postgres, keys *blob.Keyring) {
	if keys == nil {
		return
	}
	n, err := store.SealExisting(ctx)
	if ctx.Err() != nil {
		return // shutdown; the next boot continues
	}
	if err != nil {
		log.Error("blob encryption sweep left blobs it could not re-seal", "sealed", n, "key_id", keys.PrimaryID(), "err", err)
		return
	}
	if n > 0 {
		log.Info("encrypted existing blobs", "sealed", n, "key_id", keys.PrimaryID())
	}
}
