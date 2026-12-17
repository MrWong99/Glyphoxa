package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"filippo.io/age"
)

const backupUsage = `usage:
  glyphoxa backup encrypt -to <age recipient>   encrypt stdin to stdout
  glyphoxa backup install-self <path>           copy this binary to <path>`

// RunBackup is the backup CronJob's half of ADR-0073. The dump runs in the
// Postgres image, which has no encryption tool, and the app image has no shell,
// so an init container copies this static binary over (install-self) and the dump
// is piped through it (encrypt). The plaintext never touches a disk, and the
// cluster holds only the public key.
//
// The output is a standard age file: restoring needs the age CLI and the private
// key, not Glyphoxa.
func RunBackup(args []string, stdin io.Reader, stdout io.Writer) error {
	switch {
	case len(args) == 3 && args[0] == "encrypt" && args[1] == "-to":
		return encryptBackup(args[2], stdin, stdout)
	case len(args) == 2 && args[0] == "install-self":
		self, err := os.Executable()
		if err != nil {
			return fmt.Errorf("backup: locate binary: %w", err)
		}
		return installFile(self, args[1])
	}
	return errors.New(backupUsage)
}

func encryptBackup(recipients string, in io.Reader, out io.Writer) error {
	// Commas separate several recipients, so a second key can open the backups
	// when the first is lost.
	to, err := age.ParsePostQuantumRecipients(strings.NewReader(strings.ReplaceAll(recipients, ",", "\n")))
	if err != nil {
		return fmt.Errorf("backup: recipient (the public key from `age-keygen -pq`, age1pq1..., age 1.3 or newer): %w", err)
	}
	w, err := age.Encrypt(out, to...)
	if err != nil {
		return fmt.Errorf("backup: encrypt: %w", err)
	}
	n, err := io.Copy(w, in)
	if err != nil {
		return fmt.Errorf("backup: encrypt: %w", err)
	}
	if n == 0 {
		return errors.New("backup: nothing to encrypt: the dump was empty")
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("backup: encrypt: %w", err)
	}
	return nil
}

func installFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("backup: install: %w", err)
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return fmt.Errorf("backup: install: %w", err)
	}
	// 0755: the dump container may run as another user than this one.
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return fmt.Errorf("backup: install: %w", err)
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return fmt.Errorf("backup: install: %w", err)
	}
	if err := out.Close(); err != nil {
		return fmt.Errorf("backup: install: %w", err)
	}
	return nil
}
