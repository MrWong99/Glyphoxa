package rpc

import (
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"connectrpc.com/connect"
)

// The caps on what a player writes about their own Character (ADR-0066). The
// GM's Players panel is not held to them.
const (
	maxCharacterNameRunes = 80
	maxCharacterAliases   = 8
	maxAliasRunes         = 40
)

// validatePlayerWrittenName accepts a name or alias a PLAYER wrote: one line of
// letters (any script), combining marks, digits, spaces, apostrophes, hyphens
// and dots, non-empty and at most maxRunes long. A Stand-in is addressed by
// this text and it is quoted to the model and posted to Discord, so markup,
// line breaks and other punctuation never reach storage from the own-character
// path. Anything else is CodeInvalidArgument.
func validatePlayerWrittenName(s string, maxRunes int) error {
	if strings.TrimSpace(s) == "" {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("name must not be empty"))
	}
	if utf8.RuneCountInString(s) > maxRunes {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("name must be at most %d characters", maxRunes))
	}
	for _, r := range s {
		switch {
		case unicode.IsLetter(r), unicode.IsMark(r), unicode.IsDigit(r):
		case r == ' ', r == '\'', r == '’', r == '-', r == '.':
		default:
			return connect.NewError(connect.CodeInvalidArgument,
				errors.New("name may only contain letters, digits, spaces, apostrophes, hyphens and dots"))
		}
	}
	return nil
}
