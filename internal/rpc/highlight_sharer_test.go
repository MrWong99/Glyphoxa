package rpc_test

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/discordguild"
	"github.com/MrWong99/Glyphoxa/internal/discordrest"
	"github.com/MrWong99/Glyphoxa/internal/discordshare"
	"github.com/MrWong99/Glyphoxa/internal/rpc"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/storage/crypto"
)

type fakeDeploymentReader struct {
	dep storage.DeploymentConfig
	err error
}

func (f fakeDeploymentReader) GetDeploymentConfig(context.Context, uuid.UUID) (storage.DeploymentConfig, error) {
	return f.dep, f.err
}

// shareCtx carries a resolved Tenant so the tenant-scoped resolve (#489) finds
// one — the share path runs behind the auth stack in production.
func shareCtx() context.Context {
	return auth.WithTenant(context.Background(), uuid.New())
}

// TestDeploymentSharer_NoTokenPaths pins that every token-less shape — no saved
// token AND no env fallback — is ErrNoDiscordToken (the RPC renders it as
// "save a Discord Bot token first", now accurate advice): no deployment row,
// the ENV placeholder, and an unsaved empty last4, each with no env token set.
func TestDeploymentSharer_NoTokenPaths(t *testing.T) {
	cipher := testCipher(t)

	cases := map[string]struct {
		deps   fakeDeploymentReader
		cipher *crypto.Cipher
	}{
		"no deployment row": {fakeDeploymentReader{err: storage.ErrNotFound}, cipher},
		"env placeholder":   {fakeDeploymentReader{dep: storage.DeploymentConfig{DiscordBotTokenLast4: "env"}}, cipher},
		"unsaved (empty)":   {fakeDeploymentReader{dep: storage.DeploymentConfig{DiscordBotTokenLast4: ""}}, cipher},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			s := rpc.NewDeploymentSharer(c.deps, c.cipher, slog.Default())
			if _, err := s.ListTextChannels(shareCtx()); !errors.Is(err, rpc.ErrNoDiscordToken) {
				t.Fatalf("ListTextChannels err = %v, want ErrNoDiscordToken", err)
			}
			if err := s.PostClip(shareCtx(), "c", "cap", "highlight.wav", "audio/wav", []byte("x")); !errors.Is(err, rpc.ErrNoDiscordToken) {
				t.Fatalf("PostClip err = %v, want ErrNoDiscordToken", err)
			}
		})
	}
}

// TestDeploymentSharer_SavedTokenWithoutCipherIsHardError pins the wirenpc AC3
// posture: a REAL saved token that cannot be decrypted (no $GLYPHOXA_SECRET) is
// a CLEAR error — never ErrNoDiscordToken ("save a token first" would be wrong:
// one IS saved) and never a silent env fall-through.
func TestDeploymentSharer_SavedTokenWithoutCipherIsHardError(t *testing.T) {
	deps := fakeDeploymentReader{dep: storage.DeploymentConfig{
		DiscordBotTokenLast4:      "abcd",
		DiscordBotTokenCiphertext: []byte("x"),
		GuildID:                   "guild-42",
	}}
	s := rpc.NewDeploymentSharer(deps, nil, slog.Default())
	s.SetEnvBotToken("central-env-token") // must NOT be silently used

	_, err := s.ListTextChannels(shareCtx())
	if err == nil || errors.Is(err, rpc.ErrNoDiscordToken) {
		t.Fatalf("ListTextChannels err = %v, want a hard decrypt error (not nil, not ErrNoDiscordToken)", err)
	}
	if !strings.Contains(err.Error(), "GLYPHOXA_SECRET") {
		t.Fatalf("ListTextChannels err = %v, want the $GLYPHOXA_SECRET hint", err)
	}
}

// TestDeploymentSharer_EnvTokenFallback is the ADR-0057 central-token case the
// production incident hit: a Tenant with a linked guild and NO saved per-tenant
// Bot token (empty last4 / the seed's "env" placeholder / no row at all) must
// list channels and post clips with the deployment's central env token — the
// SAME ladder its session starts already resolve — instead of dead-ending on
// "save a Discord Bot token first" while Start works.
func TestDeploymentSharer_EnvTokenFallback(t *testing.T) {
	cipher := testCipher(t)
	for name, dep := range map[string]fakeDeploymentReader{
		"empty last4":     {dep: storage.DeploymentConfig{GuildID: "guild-42"}},
		"env placeholder": {dep: storage.DeploymentConfig{GuildID: "guild-42", DiscordBotTokenLast4: "env"}},
	} {
		t.Run(name, func(t *testing.T) {
			s := rpc.NewDeploymentSharer(dep, cipher, slog.Default())
			s.SetEnvBotToken("central-env-token")

			var gotToken, gotGuild, gotVoiceToken, gotVoiceGuild, gotPostToken string
			s.SetShareSeamsForTest(
				func(_ context.Context, token, guildID string, _ *slog.Logger) ([]discordshare.Channel, error) {
					gotToken, gotGuild = token, guildID
					return []discordshare.Channel{{ID: "1", Name: "general"}}, nil
				},
				func(_ context.Context, token, _, _, _, _ string, _ []byte, _ *slog.Logger) error {
					gotPostToken = token
					return nil
				},
			)
			s.SetVoiceListSeamForTest(func(_ context.Context, token, guildID string, _ *slog.Logger) ([]discordshare.Channel, error) {
				gotVoiceToken, gotVoiceGuild = token, guildID
				return []discordshare.Channel{{ID: "2", Name: "Tavern"}}, nil
			})

			if _, err := s.ListTextChannels(shareCtx()); err != nil {
				t.Fatalf("ListTextChannels: %v", err)
			}
			if gotToken != "central-env-token" || gotGuild != "guild-42" {
				t.Fatalf("text list got token %q guild %q, want the env token + linked guild", gotToken, gotGuild)
			}
			if _, err := s.ListVoiceChannels(shareCtx()); err != nil {
				t.Fatalf("ListVoiceChannels: %v", err)
			}
			if gotVoiceToken != "central-env-token" || gotVoiceGuild != "guild-42" {
				t.Fatalf("voice list got token %q guild %q, want the env token + linked guild", gotVoiceToken, gotVoiceGuild)
			}
			if err := s.PostClip(shareCtx(), "1", "cap", "highlight.wav", "audio/wav", []byte("x")); err != nil {
				t.Fatalf("PostClip: %v", err)
			}
			if gotPostToken != "central-env-token" {
				t.Fatalf("post got token %q, want the env token", gotPostToken)
			}
		})
	}
}

// TestDeploymentSharer_EnvTokenWithoutGuildIsNoGuildLinked: with the env rung a
// token resolves for a Tenant that never linked a server, so the LIST paths
// must answer that state with ErrNoGuildLinked ("link a Discord server first"),
// not a misleading token error and not a raw empty-guild transport failure.
func TestDeploymentSharer_EnvTokenWithoutGuildIsNoGuildLinked(t *testing.T) {
	for name, dep := range map[string]fakeDeploymentReader{
		"no deployment row": {err: storage.ErrNotFound},
		"row without guild": {dep: storage.DeploymentConfig{}},
	} {
		t.Run(name, func(t *testing.T) {
			s := rpc.NewDeploymentSharer(dep, testCipher(t), slog.Default())
			s.SetEnvBotToken("central-env-token")
			if _, err := s.ListTextChannels(shareCtx()); !errors.Is(err, rpc.ErrNoGuildLinked) {
				t.Fatalf("ListTextChannels err = %v, want ErrNoGuildLinked", err)
			}
			if _, err := s.ListVoiceChannels(shareCtx()); !errors.Is(err, rpc.ErrNoGuildLinked) {
				t.Fatalf("ListVoiceChannels err = %v, want ErrNoGuildLinked", err)
			}
			if err := s.PostClip(shareCtx(), "1", "cap", "highlight.wav", "audio/wav", []byte("WAV")); !errors.Is(err, rpc.ErrNoGuildLinked) {
				t.Fatalf("PostClip err = %v, want ErrNoGuildLinked", err)
			}
		})
	}
}

// TestDeploymentSharer_ResolvesTokenAndCalls pins that a saved token is decrypted
// and the guild id + token flow into the Discord seams.
func TestDeploymentSharer_ResolvesTokenAndCalls(t *testing.T) {
	cipher := testCipher(t)
	sealed, err := cipher.Seal([]byte("bot-token-xyz"))
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	deps := fakeDeploymentReader{dep: storage.DeploymentConfig{
		DiscordBotTokenLast4:      "-xyz",
		DiscordBotTokenCiphertext: sealed,
		GuildID:                   "guild-42",
	}}
	s := rpc.NewDeploymentSharer(deps, cipher, slog.Default())

	var gotToken, gotGuild, gotChannel string
	var gotData []byte
	s.SetShareSeamsForTest(
		func(_ context.Context, token, guildID string, _ *slog.Logger) ([]discordshare.Channel, error) {
			gotToken, gotGuild = token, guildID
			return []discordshare.Channel{{ID: "1", Name: "general"}}, nil
		},
		func(_ context.Context, token, channelID, _, _, _ string, data []byte, _ *slog.Logger) error {
			gotToken, gotChannel, gotData = token, channelID, data
			return nil
		},
	)

	chs, err := s.ListTextChannels(shareCtx())
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if gotToken != "bot-token-xyz" || gotGuild != "guild-42" {
		t.Fatalf("list resolved token/guild = %q/%q, want bot-token-xyz/guild-42", gotToken, gotGuild)
	}
	if len(chs) != 1 || chs[0].Name != "general" {
		t.Fatalf("channels = %+v", chs)
	}

	if err := s.PostClip(shareCtx(), "1", "cap", "highlight.wav", "audio/wav", []byte("WAV")); err != nil {
		t.Fatalf("post: %v", err)
	}
	if gotToken != "bot-token-xyz" || gotChannel != "1" || string(gotData) != "WAV" {
		t.Fatalf("post got token=%q channel=%q data=%q", gotToken, gotChannel, gotData)
	}
}

// TestDeploymentSharer_PostClipRefusesForeignChannel pins the destination check:
// a clip may only land in a text channel of the Tenant's LINKED guild. With a
// central Bot token (ADR-0057) the Bot is a member of every Tenant's guild, so an
// unchecked client-supplied channel id would be a cross-tenant post.
func TestDeploymentSharer_PostClipRefusesForeignChannel(t *testing.T) {
	cipher := testCipher(t)
	sealed, err := cipher.Seal([]byte("bot-token-xyz"))
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	deps := fakeDeploymentReader{dep: storage.DeploymentConfig{
		DiscordBotTokenLast4:      "-xyz",
		DiscordBotTokenCiphertext: sealed,
		GuildID:                   "guild-42",
	}}
	s := rpc.NewDeploymentSharer(deps, cipher, slog.Default())
	posted := false
	s.SetShareSeamsForTest(
		func(_ context.Context, _, _ string, _ *slog.Logger) ([]discordshare.Channel, error) {
			return []discordshare.Channel{{ID: "1", Name: "general"}}, nil
		},
		func(_ context.Context, _, _, _, _, _ string, _ []byte, _ *slog.Logger) error {
			posted = true
			return nil
		},
	)

	err = s.PostClip(shareCtx(), "9999", "cap", "highlight.wav", "audio/wav", []byte("WAV"))
	if !errors.Is(err, rpc.ErrChannelNotLinked) {
		t.Fatalf("PostClip err = %v, want ErrChannelNotLinked", err)
	}
	if posted {
		t.Fatal("the clip was posted to a channel outside the linked guild")
	}
}

// textSharer is a DeploymentSharer for the PostText tests: a central-token
// Tenant linked to guild-42, whose text channels are "1" and "2". It records
// every text message it is asked to post and fails the failAt-th one (1-based;
// 0 = never).
type textSharer struct {
	*rpc.DeploymentSharer
	listed    int
	gotTokens []string
	gotChans  []string
	parts     []string
	failAt    int
	failWith  error
	// memberErr is what the guild-member check answers (nil = the caller is a
	// member); memberAsked records each check as "token guild user".
	memberErr   error
	memberAsked []string
}

// textCaller is the Discord id of the GM posting in the PostText tests.
const textCaller = "555000000000000000"

func newTextSharer(t *testing.T) *textSharer {
	t.Helper()
	ts := &textSharer{}
	ts.DeploymentSharer = rpc.NewDeploymentSharer(
		fakeDeploymentReader{dep: storage.DeploymentConfig{GuildID: "guild-42"}}, testCipher(t), slog.Default())
	ts.SetEnvBotToken("central-env-token")
	ts.SetShareSeamsForTest(
		func(_ context.Context, _, guildID string, _ *slog.Logger) ([]discordshare.Channel, error) {
			ts.listed++
			if guildID != "guild-42" {
				t.Errorf("channels listed for guild %q, want the linked guild-42", guildID)
			}
			return []discordshare.Channel{{ID: "1", Name: "general"}, {ID: "2", Name: "recaps"}}, nil
		},
		func(context.Context, string, string, string, string, string, []byte, *slog.Logger) error {
			t.Error("PostText uploaded a file")
			return nil
		},
	)
	ts.SetMemberSeamForTest(func(_ context.Context, token, guildID, userID string, _ *slog.Logger) error {
		ts.memberAsked = append(ts.memberAsked, token+" "+guildID+" "+userID)
		return ts.memberErr
	})
	ts.SetPostTextSeamForTest(func(_ context.Context, token, channelID, content string, _ *slog.Logger) error {
		if ts.failAt > 0 && len(ts.parts)+1 == ts.failAt {
			return ts.failWith
		}
		ts.gotTokens = append(ts.gotTokens, token)
		ts.gotChans = append(ts.gotChans, channelID)
		ts.parts = append(ts.parts, content)
		return nil
	})
	return ts
}

// TestDeploymentSharer_PostText_PostsOneMessage: a Recap under Discord's cap is
// one message, the text as given (no header), to the chosen channel of the
// linked guild, with the Tenant's resolved token.
func TestDeploymentSharer_PostText_PostsOneMessage(t *testing.T) {
	ts := newTextSharer(t)
	const recap = "Last time, the party met Bart at the docks."
	posted, err := ts.PostText(shareCtx(), textCaller, "2", recap)
	if err != nil {
		t.Fatalf("PostText: %v", err)
	}
	if posted != 1 || len(ts.parts) != 1 || ts.parts[0] != recap {
		t.Fatalf("posted %d, parts %q: want the recap as one message", posted, ts.parts)
	}
	if ts.gotChans[0] != "2" || ts.gotTokens[0] != "central-env-token" {
		t.Errorf("posted to %q with %q, want channel 2 with the resolved token", ts.gotChans[0], ts.gotTokens[0])
	}
	if ts.listed != 1 {
		t.Errorf("the linked guild's channels were listed %d times, want once (the destination check)", ts.listed)
	}
	if want := []string{"central-env-token guild-42 " + textCaller}; !slices.Equal(ts.memberAsked, want) {
		t.Errorf("member checks = %q, want one, of the caller against the linked guild with the resolved token: %q", ts.memberAsked, want)
	}
}

// TestDeploymentSharer_PostText_RefusesNonMember pins the liveness check
// (ADR-0070, the ADR-0058 TOCTOU): the guild link is proven once, at save
// time, so a caller who has since left or been removed from the linked server
// is refused on every post, before anything reaches a channel. The refusal
// comes before the destination check, so it tells a non-member nothing about
// which channels exist. A caller with no Discord id is refused without asking
// Discord.
func TestDeploymentSharer_PostText_RefusesNonMember(t *testing.T) {
	for _, channelID := range []string{"1", "9999"} {
		ts := newTextSharer(t)
		ts.memberErr = discordguild.ErrUserNotInGuild
		posted, err := ts.PostText(shareCtx(), textCaller, channelID, "Last time.")
		if !errors.Is(err, rpc.ErrNotGuildMember) {
			t.Fatalf("channel %s: PostText err = %v, want ErrNotGuildMember", channelID, err)
		}
		if posted != 0 || len(ts.parts) != 0 {
			t.Fatalf("channel %s: posted %d (seam saw %d) for a caller who is not in the linked guild", channelID, posted, len(ts.parts))
		}
	}

	ts := newTextSharer(t)
	posted, err := ts.PostText(shareCtx(), "", "1", "Last time.")
	if !errors.Is(err, rpc.ErrNotGuildMember) || posted != 0 || len(ts.parts) != 0 {
		t.Fatalf("no Discord id: posted %d (seam saw %d), err = %v, want ErrNotGuildMember and no post", posted, len(ts.parts), err)
	}
	if len(ts.memberAsked) != 0 {
		t.Errorf("no Discord id: Discord was asked about %q", ts.memberAsked)
	}
}

// TestDeploymentSharer_PostText_MemberCheckFailures: a member check that could
// not decide never lets the post through, and each failure keeps the meaning
// the RPC maps: the Bot losing the guild is ErrNoAccess, a status Discord
// answered is an *APIError carrying it, and no answer at all is
// ErrDiscordUnreachable.
func TestDeploymentSharer_PostText_MemberCheckFailures(t *testing.T) {
	transport := errors.New("dial tcp: i/o timeout")
	cases := map[string]struct {
		memberErr error
		check     func(error) bool
	}{
		"the Bot lost the guild": {discordguild.ErrBotNotInGuild, func(err error) bool { return errors.Is(err, discordshare.ErrNoAccess) }},
		"Discord answered 429": {&discordrest.StatusError{Op: "discordguild: GET /guilds/members", Status: 429}, func(err error) bool {
			var apiErr *discordshare.APIError
			return errors.As(err, &apiErr) && apiErr.Status == 429
		}},
		"no answer": {transport, func(err error) bool {
			return errors.Is(err, rpc.ErrDiscordUnreachable) && errors.Is(err, transport)
		}},
	}
	for name, tc := range cases {
		ts := newTextSharer(t)
		ts.memberErr = tc.memberErr
		posted, err := ts.PostText(shareCtx(), textCaller, "1", "Last time.")
		if err == nil || !tc.check(err) {
			t.Errorf("%s: PostText err = %v, not the expected kind", name, err)
		}
		if errors.Is(err, rpc.ErrNotGuildMember) {
			t.Errorf("%s: an undecided check was reported as a non-member: %v", name, err)
		}
		if posted != 0 || len(ts.parts) != 0 {
			t.Errorf("%s: posted %d (seam saw %d) without a passed member check", name, posted, len(ts.parts))
		}
	}
}

// TestDeploymentSharer_PostText_MarksDiscordTransportFailures: a channel list
// or a post that got no answer from Discord (DNS, a reset, the client timeout)
// is ErrDiscordUnreachable, so the RPC answers "Discord could not be reached"
// instead of an internal error. An answer Discord did give is left as it is.
func TestDeploymentSharer_PostText_MarksDiscordTransportFailures(t *testing.T) {
	transport := errors.New("connection reset by peer")

	ts := newTextSharer(t)
	ts.SetShareSeamsForTest(
		func(context.Context, string, string, *slog.Logger) ([]discordshare.Channel, error) {
			return nil, transport
		},
		func(context.Context, string, string, string, string, string, []byte, *slog.Logger) error { return nil },
	)
	if posted, err := ts.PostText(shareCtx(), textCaller, "1", "Last time."); posted != 0 ||
		!errors.Is(err, rpc.ErrDiscordUnreachable) || !errors.Is(err, transport) {
		t.Errorf("list got no answer: posted %d, err = %v, want ErrDiscordUnreachable wrapping the cause", posted, err)
	}

	ts = newTextSharer(t)
	ts.failAt, ts.failWith = 2, transport
	if posted, err := ts.PostText(shareCtx(), textCaller, "1", strings.Repeat("x", 5000)); posted != 1 ||
		!errors.Is(err, rpc.ErrDiscordUnreachable) || !errors.Is(err, transport) {
		t.Errorf("second post got no answer: posted %d, err = %v, want 1 and ErrDiscordUnreachable wrapping the cause", posted, err)
	}

	ts = newTextSharer(t)
	refused := &discordshare.APIError{Op: "post message", Status: 403}
	ts.failAt, ts.failWith = 1, refused
	if _, err := ts.PostText(shareCtx(), textCaller, "1", "Last time."); !errors.Is(err, refused) || errors.Is(err, rpc.ErrDiscordUnreachable) {
		t.Errorf("Discord refused: err = %v, want the *APIError unmarked", err)
	}
}

// TestDeploymentSharer_PostText_SplitsAt2000Runes: a long Recap becomes several
// ordered messages, none over Discord's cap counted in RUNES (a German recap is
// many multi-byte characters), and no rune is lost.
func TestDeploymentSharer_PostText_SplitsAt2000Runes(t *testing.T) {
	ts := newTextSharer(t)
	// 5000 runes with no break at all: the hard cut, 2000 + 2000 + 1000.
	unbroken := strings.Repeat("ä", 5000)
	posted, err := ts.PostText(shareCtx(), textCaller, "1", unbroken)
	if err != nil {
		t.Fatalf("PostText: %v", err)
	}
	if posted != 3 || len(ts.parts) != 3 {
		t.Fatalf("posted %d in %d parts, want 3", posted, len(ts.parts))
	}
	for i, want := range []int{2000, 2000, 1000} {
		if got := utf8.RuneCountInString(ts.parts[i]); got != want {
			t.Errorf("part %d has %d runes, want %d", i, got, want)
		}
	}
	if strings.Join(ts.parts, "") != unbroken {
		t.Error("the parts do not add up to the text")
	}

	// Prose breaks at a paragraph boundary, in order, each part within the cap.
	ts = newTextSharer(t)
	paragraph := strings.TrimSpace(strings.Repeat("Die Gruppe zog weiter über das Moor. ", 40))
	prose := strings.Join([]string{paragraph, paragraph, paragraph}, "\n")
	posted, err = ts.PostText(shareCtx(), textCaller, "1", prose)
	if err != nil {
		t.Fatalf("PostText: %v", err)
	}
	if posted != len(ts.parts) || posted < 2 {
		t.Fatalf("posted %d in %d parts, want several", posted, len(ts.parts))
	}
	for i, part := range ts.parts {
		if n := utf8.RuneCountInString(part); n > 2000 {
			t.Errorf("part %d has %d runes, over Discord's cap", i, n)
		}
		if !strings.HasPrefix(part, "Die Gruppe") || !strings.HasSuffix(part, "Moor.") {
			t.Errorf("part %d was cut inside a sentence: %q … %q", i, part[:20], part[len(part)-20:])
		}
	}
	if strings.Join(ts.parts, "\n") != prose {
		t.Error("the parts, rejoined on the break they were split at, are not the text")
	}
}

// TestDeploymentSharer_PostText_StopsAtTheFirstFailure: the count says how many
// messages are already in the channel, and nothing is sent after the failure.
func TestDeploymentSharer_PostText_StopsAtTheFirstFailure(t *testing.T) {
	long := strings.Repeat("x", 7000) // four messages
	refused := &discordshare.APIError{Op: "post message", Status: 429}

	for failAt, wantPosted := range map[int]int{1: 0, 2: 1, 4: 3} {
		ts := newTextSharer(t)
		ts.failAt, ts.failWith = failAt, refused
		posted, err := ts.PostText(shareCtx(), textCaller, "1", long)
		if !errors.Is(err, refused) {
			t.Fatalf("fail at %d: err = %v, want Discord's refusal", failAt, err)
		}
		if posted != wantPosted || len(ts.parts) != wantPosted {
			t.Errorf("fail at %d: posted %d (seam saw %d), want %d and nothing after the failure", failAt, posted, len(ts.parts), wantPosted)
		}
	}
}

// TestDeploymentSharer_PostText_RefusesForeignChannel pins the destination
// check PostClip makes, for text: with a central Bot token (ADR-0057) the Bot
// can write in every Tenant's server, so a channel id outside THIS Tenant's
// linked guild is refused before anything is posted.
func TestDeploymentSharer_PostText_RefusesForeignChannel(t *testing.T) {
	ts := newTextSharer(t)
	posted, err := ts.PostText(shareCtx(), textCaller, "9999", "Last time.")
	if !errors.Is(err, rpc.ErrChannelNotLinked) {
		t.Fatalf("PostText err = %v, want ErrChannelNotLinked", err)
	}
	if posted != 0 || len(ts.parts) != 0 {
		t.Fatalf("posted %d (seam saw %d) to a channel outside the linked guild", posted, len(ts.parts))
	}
}

// TestDeploymentSharer_PostText_Preconditions: no token and no linked server
// are the sentinels the list paths give, and a failed channel list is returned
// as is. Nothing is posted in any of them.
func TestDeploymentSharer_PostText_Preconditions(t *testing.T) {
	noToken := rpc.NewDeploymentSharer(fakeDeploymentReader{err: storage.ErrNotFound}, testCipher(t), slog.Default())
	if posted, err := noToken.PostText(shareCtx(), textCaller, "1", "Last time."); !errors.Is(err, rpc.ErrNoDiscordToken) || posted != 0 {
		t.Errorf("no token: posted %d, err = %v, want ErrNoDiscordToken", posted, err)
	}

	noGuild := rpc.NewDeploymentSharer(fakeDeploymentReader{dep: storage.DeploymentConfig{}}, testCipher(t), slog.Default())
	noGuild.SetEnvBotToken("central-env-token")
	if posted, err := noGuild.PostText(shareCtx(), textCaller, "1", "Last time."); !errors.Is(err, rpc.ErrNoGuildLinked) || posted != 0 {
		t.Errorf("no guild: posted %d, err = %v, want ErrNoGuildLinked", posted, err)
	}

	ts := newTextSharer(t)
	ts.SetShareSeamsForTest(
		func(context.Context, string, string, *slog.Logger) ([]discordshare.Channel, error) {
			return nil, discordshare.ErrNoAccess
		},
		func(context.Context, string, string, string, string, string, []byte, *slog.Logger) error { return nil },
	)
	if posted, err := ts.PostText(shareCtx(), textCaller, "1", "Last time."); !errors.Is(err, discordshare.ErrNoAccess) || posted != 0 || len(ts.parts) != 0 {
		t.Errorf("list refused: posted %d (seam saw %d), err = %v, want ErrNoAccess and no post", posted, len(ts.parts), err)
	}
}
