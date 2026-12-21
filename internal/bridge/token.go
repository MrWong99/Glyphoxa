// Package bridge implements the VTT live bridge HTTP API (/api/bridge/v1/...),
// campaign-scoped machine tokens (glx_<random>), and short-lived single-use
// pairing codes (ADR-0016 amendment, #729).
//
// Security boundary:
//   - Every bridge endpoint emits permissive CORS (Access-Control-Allow-Origin: *)
//     without Access-Control-Allow-Credentials so self-hosted VTT clients
//     (Foundry VTT running on arbitrary origins) can call it from the GM's browser.
//   - Authentication is STRICTLY via Authorization: Bearer glx_<random>. Session
//     cookies are never read or accepted on bridge routes, and cookie-authenticated
//     Connect/HTTP endpoints never emit Access-Control-Allow-Origin.
package bridge

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"math/big"
	"strings"
	"time"
)

const (
	// TokenPrefix identifies Glyphoxa machine bearer tokens (ADR-0016).
	TokenPrefix = "glx_"
	// PairingCodeTTL is how long a newly minted pairing code remains redeemable.
	PairingCodeTTL = 10 * time.Minute

	tokenRandomBytes = 32
	// pairingAlphabet omits visually ambiguous characters (0/O, 1/I/L).
	pairingAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	pairingChars    = 12 // 32^12 = 60 bits of entropy, formatted XXXX-XXXX-XXXX
)

// HashToken returns the unpadded base64url SHA-256 digest of a raw bearer token
// (matching ADR-0016's session token digest format).
func HashToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// NewMachineToken generates a fresh glx_<random> bearer token along with its
// SHA-256 digest (for database storage) and its trailing 4 characters (for UI
// identification). The raw token is shown to the caller once and never stored.
func NewMachineToken() (raw, hash, lastFour string, err error) {
	buf := make([]byte, tokenRandomBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", "", "", fmt.Errorf("bridge: generate machine token: %w", err)
	}
	raw = TokenPrefix + base64.RawURLEncoding.EncodeToString(buf)
	return raw, HashToken(raw), raw[len(raw)-4:], nil
}

// NormalizePairingCode strips whitespace and hyphens and uppercases a
// user-entered pairing code before hashing.
func NormalizePairingCode(code string) string {
	var b strings.Builder
	b.Grow(len(code))
	for _, r := range strings.ToUpper(code) {
		if r == '-' || r == ' ' || r == '\t' || r == '\n' || r == '\r' {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// HashPairingCode returns the SHA-256 digest of a normalized pairing code.
func HashPairingCode(code string) string {
	norm := NormalizePairingCode(code)
	if norm == "" {
		return ""
	}
	return HashToken("pair:" + norm)
}

// NewPairingCode generates a short-lived human-typable pairing code formatted
// as XXXX-XXXX-XXXX (60 bits of entropy) and its SHA-256 digest.
func NewPairingCode() (displayCode, hash string, err error) {
	maxIdx := big.NewInt(int64(len(pairingAlphabet)))
	chars := make([]byte, pairingChars)
	for i := range chars {
		n, err := rand.Int(rand.Reader, maxIdx)
		if err != nil {
			return "", "", fmt.Errorf("bridge: generate pairing code: %w", err)
		}
		chars[i] = pairingAlphabet[n.Int64()]
	}
	displayCode = fmt.Sprintf("%s-%s-%s", chars[0:4], chars[4:8], chars[8:12])
	return displayCode, HashPairingCode(displayCode), nil
}

// ExtractBearerToken parses an HTTP Authorization header for a Glyphoxa machine
// bearer token ("Bearer glx_<secret>"). Returns ok=false for missing,
// non-Bearer, or non-glx_ credentials.
func ExtractBearerToken(header string) (string, bool) {
	scheme, rest, ok := strings.Cut(strings.TrimSpace(header), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}
	tok := strings.TrimSpace(rest)
	if !strings.HasPrefix(tok, TokenPrefix) || len(tok) <= len(TokenPrefix)+8 || len(tok) > 256 {
		return "", false
	}
	return tok, true
}
