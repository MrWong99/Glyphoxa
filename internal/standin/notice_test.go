package standin_test

import (
	"strings"
	"testing"

	"github.com/MrWong99/Glyphoxa/internal/standin"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

func TestEscapeMarkdown(t *testing.T) {
	cases := map[string]string{
		"Kira":                  "Kira",
		"Kira O'Neil-Vöss":      "Kira O'Neil-Vöss",
		"[x](http://evil.test)": `\[x\]\(http://evil.test\)`,
		"**bold** _it_ ~s~":     `\*\*bold\*\* \_it\_ \~s\~`,
		"`code` |sp| > # h":     "\\`code\\` \\|sp\\| \\> \\# h",
		`back\slash`:            `back\\slash`,
		"two\nlines\r\nhere":    "two lines here",
	}
	for in, want := range cases {
		if got := standin.EscapeMarkdown(in); got != want {
			t.Errorf("EscapeMarkdown(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestNoticesEscapeTheName: the name is written by a player and posted into a
// Discord channel; it must arrive as text, never as a link or formatting.
func TestNoticesEscapeTheName(t *testing.T) {
	const name = "[x](http://evil.test)"
	const escaped = `\[x\]\(http://evil.test\)`
	notices := map[string]string{
		"on":        standin.NoticeOn(name),
		"on by gm":  standin.NoticeOnFor(name, true),
		"off gm":    standin.NoticeOff(name, voiceevent.StandInReasonGM),
		"off spoke": standin.NoticeOff(name, voiceevent.StandInReasonPlayerSpoke),
		"off gone":  standin.NoticeOff(name, voiceevent.StandInReasonWithdrawn),
		"retract":   standin.NoticeRetract(name),
	}
	for label, text := range notices {
		if strings.Contains(text, name) {
			t.Errorf("%s: raw name posted: %q", label, text)
		}
		if !strings.Contains(text, escaped) {
			t.Errorf("%s: escaped name missing: %q", label, text)
		}
	}
}

func TestNoticeTexts(t *testing.T) {
	cases := []struct{ got, want string }{
		{standin.NoticeOn("Kira"), "**Kira** is voiced by an AI stand-in for this session — Kira's player is away and has allowed it. Say Kira's name to talk to them. Stand-in lines are marked in the transcript."},
		{standin.NoticeOnFor("Kira", false), standin.NoticeOn("Kira")},
		// Consent the GM gave for a player without an account is not the player's act.
		{standin.NoticeOnFor("Kira", true), "**Kira** is voiced by an AI stand-in for this session — Kira's player is away and the GM has allowed it on their behalf. Say Kira's name to talk to them. Stand-in lines are marked in the transcript."},
		{standin.NoticeOff("Kira", voiceevent.StandInReasonGM), "Kira's stand-in has stepped back."},
		{standin.NoticeOff("Kira", voiceevent.StandInReasonPlayerSpoke), "Kira's player is here — the stand-in has stepped back."},
		{standin.NoticeOff("Kira", voiceevent.StandInReasonWithdrawn), "Kira's stand-in has been switched off."},
		{standin.NoticeRetract("Kira"), "Kira's stand-in could not be started."},
	}
	for _, c := range cases {
		if c.got != c.want {
			t.Errorf("notice = %q, want %q", c.got, c.want)
		}
	}
}
