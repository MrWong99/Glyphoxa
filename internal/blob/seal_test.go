package blob

import (
	"bytes"
	"errors"
	"testing"
)

func testKeyring(t *testing.T, primary byte, previous ...byte) *Keyring {
	t.Helper()
	var prev [][]byte
	for _, b := range previous {
		prev = append(prev, bytes.Repeat([]byte{b}, 32))
	}
	k, err := NewKeyring(bytes.Repeat([]byte{primary}, 32), prev...)
	if err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}
	return k
}

func TestKeyringRoundTrip(t *testing.T) {
	k := testKeyring(t, 1)
	for _, payload := range [][]byte{nil, []byte("OggS clip"), bytes.Repeat([]byte("x"), 1<<20)} {
		stored, err := k.seal("t/a", payload)
		if err != nil {
			t.Fatalf("seal: %v", err)
		}
		if len(payload) > 0 && bytes.Contains(stored, payload) {
			t.Fatal("stored bytes contain the plaintext")
		}
		got, err := k.open("t/a", stored)
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		if !bytes.Equal(got, payload) {
			t.Fatalf("round trip returned %d bytes, want %d", len(got), len(payload))
		}
	}
}

func TestKeyringReadsPlaintextFromBeforeEncryption(t *testing.T) {
	for name, k := range map[string]*Keyring{"keyed": testKeyring(t, 1), "keyless": nil} {
		got, err := k.open("t/a", []byte("OggS old clip"))
		if err != nil || string(got) != "OggS old clip" {
			t.Errorf("%s: open = %q, %v; want the bytes unchanged", name, got, err)
		}
	}
}

func TestKeyringOpensWithAPreviousKey(t *testing.T) {
	stored, err := testKeyring(t, 1).seal("t/a", []byte("clip"))
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	if got, err := testKeyring(t, 2, 1).open("t/a", stored); err != nil || string(got) != "clip" {
		t.Fatalf("open with previous key = %q, %v", got, err)
	}
}

// A lost key must be an error, never ciphertext handed to a browser as a clip.
func TestKeyringRefusesAnUnknownKey(t *testing.T) {
	stored, err := testKeyring(t, 1).seal("t/a", []byte("clip"))
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	for name, k := range map[string]*Keyring{"other key": testKeyring(t, 2), "keyless": nil} {
		if _, err := k.open("t/a", stored); !errors.Is(err, ErrSealed) {
			t.Errorf("%s: err = %v, want ErrSealed", name, err)
		}
	}
}

// The blob key is authenticated, so a database writer cannot serve one Tenant's
// clip under another Tenant's key.
func TestKeyringBindsTheBlobKey(t *testing.T) {
	k := testKeyring(t, 1)
	stored, err := k.seal("t/a", []byte("clip"))
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	if _, err := k.open("t/b", stored); err == nil {
		t.Fatal("a payload moved to another key was opened")
	}
	if _, err := k.open("t/a", stored[:sealHeaderLen-1]); err == nil {
		t.Fatal("a truncated header was accepted")
	}
}

func TestDeriveKeyIsStableAndNotTheSecret(t *testing.T) {
	secret := bytes.Repeat([]byte{7}, 32)
	a, err := DeriveKey(secret)
	if err != nil {
		t.Fatalf("DeriveKey: %v", err)
	}
	b, _ := DeriveKey(secret)
	if !bytes.Equal(a, b) || bytes.Equal(a, secret) || len(a) != 32 {
		t.Fatal("derived key must be stable, 32 bytes and different from the secret")
	}
}
