package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"log/slog"
	"testing"
	"time"

	"github.com/MrWong99/Glyphoxa/internal/blob"
)

func TestBlobKeyring(t *testing.T) {
	b64 := func(b byte) string { return base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{b}, 32)) }
	primary := func(key []byte) string {
		k, err := blob.NewKeyring(key)
		if err != nil {
			t.Fatal(err)
		}
		return k.PrimaryID()
	}
	derived, err := blob.DeriveKey(bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}

	for name, tc := range map[string]struct {
		secret, key, previous string
		wantID                string // "" = no keyring
		wantErr               bool
	}{
		"nothing set stores plaintext":             {},
		"secret alone derives the key":             {secret: b64(1), wantID: primary(derived)},
		"own key wins over the secret":             {secret: b64(1), key: b64(2), wantID: primary(bytes.Repeat([]byte{2}, 32))},
		"own key needs no secret":                  {key: b64(2), wantID: primary(bytes.Repeat([]byte{2}, 32))},
		"previous keys are accepted":               {key: b64(2), previous: b64(3) + ", " + b64(4), wantID: primary(bytes.Repeat([]byte{2}, 32))},
		"a malformed own key never falls back":     {secret: b64(1), key: "not-base64!", wantErr: true},
		"a short own key is refused":               {key: base64.StdEncoding.EncodeToString([]byte("short")), wantErr: true},
		"a malformed previous key is refused":      {key: b64(2), previous: "nope", wantErr: true},
		"a previous key without a current one":     {previous: b64(3), wantErr: true},
		"a malformed secret keeps keyless posture": {secret: "nope"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("GLYPHOXA_SECRET", tc.secret)
			t.Setenv("GLYPHOXA_BLOB_KEY", tc.key)
			t.Setenv("GLYPHOXA_BLOB_KEY_PREVIOUS", tc.previous)
			k, err := blobKeyring()
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			got := ""
			if k != nil {
				got = k.PrimaryID()
			}
			if got != tc.wantID {
				t.Fatalf("primary key id = %q, want %q", got, tc.wantID)
			}
		})
	}
}

// Without a key there is nothing to sweep, and the store must not be touched.
func TestSealExistingBlobsWithoutKeysReturns(t *testing.T) {
	sealExistingBlobs(context.Background(), slog.New(slog.DiscardHandler), nil, nil, time.Hour)
}
