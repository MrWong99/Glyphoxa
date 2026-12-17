package main

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filippo.io/age"
)

func TestBackupEncryptOpensWithEitherPrivateKey(t *testing.T) {
	a, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	b, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	dump := bytes.Repeat([]byte("PGDMP transcript "), 100_000)
	var out bytes.Buffer
	to := a.Recipient().String() + "," + b.Recipient().String()
	if err := RunBackup([]string{"encrypt", "-to", to}, bytes.NewReader(dump), &out); err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	if bytes.Contains(out.Bytes(), []byte("transcript")) {
		t.Fatal("the output contains plaintext")
	}
	for _, id := range []age.Identity{a, b} {
		r, err := age.Decrypt(bytes.NewReader(out.Bytes()), id)
		if err != nil {
			t.Fatalf("decrypt: %v", err)
		}
		if got, err := io.ReadAll(r); err != nil || !bytes.Equal(got, dump) {
			t.Fatalf("decrypted %d bytes, %v; want the dump", len(got), err)
		}
	}
}

func TestBackupRefusesBadInput(t *testing.T) {
	id, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	to := id.Recipient().String()
	for name, tc := range map[string]struct {
		args []string
		in   io.Reader
	}{
		"no arguments":          {nil, strings.NewReader("x")},
		"empty recipient":       {[]string{"encrypt", "-to", ""}, strings.NewReader("x")},
		"private key as target": {[]string{"encrypt", "-to", id.String()}, strings.NewReader("x")},
		"not post-quantum":      {[]string{"encrypt", "-to", "age1ql3z7hjy54pw3hyww5ayyfg7zqgvc7w3j2elw8zmrj2kg5sfn9aqmcac8p"}, strings.NewReader("x")},
		"empty dump":            {[]string{"encrypt", "-to", to}, strings.NewReader("")},
		"broken input":          {[]string{"encrypt", "-to", to}, io.MultiReader(strings.NewReader("x"), errReader{})},
	} {
		if err := RunBackup(tc.args, tc.in, io.Discard); err == nil {
			t.Errorf("%s: no error", name)
		} else if strings.Contains(err.Error(), id.String()) {
			t.Errorf("%s: the error prints the private key", name)
		}
	}
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("pg_dump died") }

func TestInstallFileIsExecutable(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src"), filepath.Join(dir, "tools", "glyphoxa")
	if err := os.WriteFile(src, []byte("binary"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := installFile(src, dst); err != nil {
		t.Fatalf("install: %v", err)
	}
	info, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o555 != 0o555 {
		t.Fatalf("mode = %v, want readable and executable by every user", info.Mode())
	}
}
