package discordguild_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/MrWong99/Glyphoxa/internal/discordguild"
	"github.com/MrWong99/Glyphoxa/internal/discordrest"
)

// fakeGuildAPI is a scripted Discord REST fake for the two CheckAdmin reads:
// GET /guilds/{id} and GET /guilds/{id}/members/{userID}. It counts requests so
// tests can assert short-circuits (owner never fetches the member).
type fakeGuildAPI struct {
	guildStatus  int
	guild        map[string]any
	memberStatus int
	member       map[string]any

	guildCalls  atomic.Int64
	memberCalls atomic.Int64
}

func (f *fakeGuildAPI) server(t *testing.T, guildID, userID string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/guilds/"+guildID+"/members/"+userID, func(w http.ResponseWriter, _ *http.Request) {
		f.memberCalls.Add(1)
		w.WriteHeader(f.memberStatus)
		if f.memberStatus == http.StatusOK {
			_ = json.NewEncoder(w).Encode(f.member)
		}
	})
	mux.HandleFunc("/guilds/"+guildID, func(w http.ResponseWriter, _ *http.Request) {
		f.guildCalls.Add(1)
		w.WriteHeader(f.guildStatus)
		if f.guildStatus == http.StatusOK {
			_ = json.NewEncoder(w).Encode(f.guild)
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

const (
	testGuildID = "472093001100000000"
	testUserID  = "555000000000000000"
)

// TestCheckAdmin_OwnerShortCircuits: the guild owner passes on the guild read
// alone — the member endpoint is never called (owners may hold no explicit role).
func TestCheckAdmin_OwnerShortCircuits(t *testing.T) {
	t.Parallel()
	fake := &fakeGuildAPI{
		guildStatus: http.StatusOK,
		guild: map[string]any{
			"id": testGuildID, "owner_id": testUserID,
			"roles": []map[string]any{},
		},
		memberStatus: http.StatusOK,
	}
	srv := fake.server(t, testGuildID, testUserID)

	err := discordguild.CheckAdminAt(context.Background(), "tok", testGuildID, testUserID, srv.URL, nil)
	if err != nil {
		t.Fatalf("CheckAdmin(owner) = %v, want nil", err)
	}
	if got := fake.memberCalls.Load(); got != 0 {
		t.Errorf("member endpoint called %d times for the owner, want 0", got)
	}
}

// TestCheckAdmin_RoleBits: a member passes when any held role — the implicit
// @everyone role (id == guild id) included — carries MANAGE_GUILD (0x20) or
// ADMINISTRATOR (0x8); without either bit the proof fails with ErrNoPermission.
// The permissions field is a decimal STRING per the Discord API.
func TestCheckAdmin_RoleBits(t *testing.T) {
	t.Parallel()

	roleID := "600000000000000001"
	for name, tc := range map[string]struct {
		roles       []map[string]any // guild role table
		memberRoles []string
		wantErr     error
	}{
		"manage guild bit": {
			roles:       []map[string]any{{"id": roleID, "permissions": "32"}},
			memberRoles: []string{roleID},
		},
		"administrator bit": {
			roles:       []map[string]any{{"id": roleID, "permissions": "8"}},
			memberRoles: []string{roleID},
		},
		"everyone role grants": {
			// @everyone's id equals the guild id and is held implicitly: empty
			// member roles still pass.
			roles:       []map[string]any{{"id": testGuildID, "permissions": "32"}},
			memberRoles: []string{},
		},
		"no bits": {
			roles: []map[string]any{
				{"id": testGuildID, "permissions": "1049600"}, // speak/view, no manage
				{"id": roleID, "permissions": "3146752"},
			},
			memberRoles: []string{roleID},
			wantErr:     discordguild.ErrNoPermission,
		},
		"unheld admin role does not grant": {
			roles:       []map[string]any{{"id": roleID, "permissions": "8"}},
			memberRoles: []string{},
			wantErr:     discordguild.ErrNoPermission,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fake := &fakeGuildAPI{
				guildStatus: http.StatusOK,
				guild: map[string]any{
					"id": testGuildID, "owner_id": "othr0000000000000000",
					"roles": tc.roles,
				},
				memberStatus: http.StatusOK,
				member:       map[string]any{"roles": tc.memberRoles},
			}
			srv := fake.server(t, testGuildID, testUserID)
			err := discordguild.CheckAdminAt(context.Background(), "tok", testGuildID, testUserID, srv.URL, nil)
			if !errors.Is(err, tc.wantErr) {
				t.Errorf("CheckAdmin = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

// TestCheckAdmin_GuildReadDenied: the guild read failing 403 OR 404 means the
// Bot is not a member of that guild (Discord is inconsistent about which code) —
// both collapse to ErrBotNotInGuild, and the member endpoint is never reached.
func TestCheckAdmin_GuildReadDenied(t *testing.T) {
	t.Parallel()
	for _, status := range []int{http.StatusForbidden, http.StatusNotFound} {
		fake := &fakeGuildAPI{guildStatus: status, memberStatus: http.StatusOK}
		srv := fake.server(t, testGuildID, testUserID)
		err := discordguild.CheckAdminAt(context.Background(), "tok", testGuildID, testUserID, srv.URL, nil)
		if !errors.Is(err, discordguild.ErrBotNotInGuild) {
			t.Errorf("guild read %d: err = %v, want ErrBotNotInGuild", status, err)
		}
		if got := fake.memberCalls.Load(); got != 0 {
			t.Errorf("guild read %d: member endpoint called %d times, want 0", status, got)
		}
	}
}

// TestCheckAdmin_MemberRead: member 404 = the user is not in the (resolvable)
// guild → ErrUserNotInGuild; member 403 = the Bot lost access → ErrBotNotInGuild.
func TestCheckAdmin_MemberRead(t *testing.T) {
	t.Parallel()
	for status, want := range map[int]error{
		http.StatusNotFound:  discordguild.ErrUserNotInGuild,
		http.StatusForbidden: discordguild.ErrBotNotInGuild,
	} {
		fake := &fakeGuildAPI{
			guildStatus: http.StatusOK,
			guild: map[string]any{
				"id": testGuildID, "owner_id": "othr0000000000000000",
				"roles": []map[string]any{},
			},
			memberStatus: status,
		}
		srv := fake.server(t, testGuildID, testUserID)
		err := discordguild.CheckAdminAt(context.Background(), "tok", testGuildID, testUserID, srv.URL, nil)
		if !errors.Is(err, want) {
			t.Errorf("member read %d: err = %v, want %v", status, err, want)
		}
	}
}

// TestCheckAdmin_EmptyTokenFailsFast: no token, no dial — zero HTTP requests.
func TestCheckAdmin_EmptyTokenFailsFast(t *testing.T) {
	t.Parallel()
	fake := &fakeGuildAPI{guildStatus: http.StatusOK, memberStatus: http.StatusOK}
	srv := fake.server(t, testGuildID, testUserID)

	err := discordguild.CheckAdminAt(context.Background(), "", testGuildID, testUserID, srv.URL, nil)
	if err == nil {
		t.Fatal("CheckAdmin with empty token = nil, want error")
	}
	if got := fake.guildCalls.Load() + fake.memberCalls.Load(); got != 0 {
		t.Errorf("empty token dialed %d times, want 0", got)
	}
}

// TestCheckAdmin_UnexpectedStatusIsGenericError: a 500 from either read is a
// plain error, never one of the sentinels (the RPC layer maps it to Internal).
func TestCheckAdmin_UnexpectedStatusIsGenericError(t *testing.T) {
	t.Parallel()
	for name, fake := range map[string]*fakeGuildAPI{
		"guild 500": {guildStatus: http.StatusInternalServerError, memberStatus: http.StatusOK},
		"member 500": {
			guildStatus: http.StatusOK,
			guild: map[string]any{
				"id": testGuildID, "owner_id": "othr0000000000000000",
				"roles": []map[string]any{},
			},
			memberStatus: http.StatusInternalServerError,
		},
	} {
		srv := fake.server(t, testGuildID, testUserID)
		err := discordguild.CheckAdminAt(context.Background(), "tok", testGuildID, testUserID, srv.URL, nil)
		if err == nil {
			t.Errorf("%s: err = nil, want generic error", name)
			continue
		}
		for _, sentinel := range []error{
			discordguild.ErrBotNotInGuild, discordguild.ErrUserNotInGuild, discordguild.ErrNoPermission,
		} {
			if errors.Is(err, sentinel) {
				t.Errorf("%s: err = %v, must not be sentinel %v", name, err, sentinel)
			}
		}
	}
}

// TestCheckAdminGuild_ReturnsName: a passing proof hands back the guild name
// from the same guild read (owner and role paths alike), so the link can be
// stored by name; a failing proof returns no name.
func TestCheckAdminGuild_ReturnsName(t *testing.T) {
	t.Parallel()
	const member = "777000000000000000"
	fake := &fakeGuildAPI{
		guildStatus: http.StatusOK,
		guild: map[string]any{
			"id": testGuildID, "name": "Tides over Saltmarsh", "owner_id": testUserID,
			"roles": []map[string]any{{"id": "900", "permissions": "32"}},
		},
		memberStatus: http.StatusOK,
		member:       map[string]any{"roles": []string{"900"}},
	}
	owner := fake.server(t, testGuildID, testUserID)
	name, err := discordguild.CheckAdminGuildAt(context.Background(), "tok", testGuildID, testUserID, owner.URL, nil)
	if err != nil || name != "Tides over Saltmarsh" {
		t.Fatalf("owner = (%q, %v), want the guild name", name, err)
	}

	byRole := fake.server(t, testGuildID, member)
	name, err = discordguild.CheckAdminGuildAt(context.Background(), "tok", testGuildID, member, byRole.URL, nil)
	if err != nil || name != "Tides over Saltmarsh" {
		t.Fatalf("manage-guild role = (%q, %v), want the guild name", name, err)
	}

	denied := &fakeGuildAPI{
		guildStatus:  http.StatusOK,
		guild:        map[string]any{"id": testGuildID, "name": "Tides over Saltmarsh", "owner_id": "1", "roles": []map[string]any{}},
		memberStatus: http.StatusOK,
		member:       map[string]any{"roles": []string{}},
	}
	srv := denied.server(t, testGuildID, member)
	name, err = discordguild.CheckAdminGuildAt(context.Background(), "tok", testGuildID, member, srv.URL, nil)
	if !errors.Is(err, discordguild.ErrNoPermission) || name != "" {
		t.Fatalf("no permission = (%q, %v), want (\"\", ErrNoPermission)", name, err)
	}
}

// TestCheckMember: the member read alone decides. 200 is a current member;
// 404 is a user who is not (or no longer) in the guild; 403 is a Bot that
// cannot read the guild; any other status is carried as data, never as one of
// the sentinels. The guild itself is never read: membership needs no role
// table.
func TestCheckMember(t *testing.T) {
	t.Parallel()
	for status, want := range map[int]error{
		http.StatusOK:        nil,
		http.StatusNotFound:  discordguild.ErrUserNotInGuild,
		http.StatusForbidden: discordguild.ErrBotNotInGuild,
	} {
		fake := &fakeGuildAPI{guildStatus: http.StatusOK, memberStatus: status, member: map[string]any{"roles": []string{}}}
		srv := fake.server(t, testGuildID, testUserID)
		err := discordguild.CheckMemberAt(context.Background(), "tok", testGuildID, testUserID, srv.URL, nil)
		if !errors.Is(err, want) {
			t.Errorf("member read %d: err = %v, want %v", status, err, want)
		}
		if fake.memberCalls.Load() != 1 || fake.guildCalls.Load() != 0 {
			t.Errorf("member read %d: %d member and %d guild reads, want 1 and 0",
				status, fake.memberCalls.Load(), fake.guildCalls.Load())
		}
	}

	fake := &fakeGuildAPI{memberStatus: http.StatusTooManyRequests}
	srv := fake.server(t, testGuildID, testUserID)
	err := discordguild.CheckMemberAt(context.Background(), "tok", testGuildID, testUserID, srv.URL, nil)
	var se *discordrest.StatusError
	if !errors.As(err, &se) || se.Status != http.StatusTooManyRequests {
		t.Fatalf("member read 429: err = %v, want a *discordrest.StatusError carrying 429", err)
	}
	if errors.Is(err, discordguild.ErrUserNotInGuild) || errors.Is(err, discordguild.ErrBotNotInGuild) {
		t.Errorf("member read 429: err = %v matches a sentinel", err)
	}
}

// TestCheckMember_RefusesWithoutDialing: no token is an error, and a user id
// that is not a Discord id is "not a member", both with zero requests. The
// user id guard is load-bearing: an empty id would turn the path into the
// guild's member LIST, whose 200 must never read as membership.
func TestCheckMember_RefusesWithoutDialing(t *testing.T) {
	t.Parallel()
	var dialed atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		dialed.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`[]`))
	}))
	t.Cleanup(srv.Close)

	if err := discordguild.CheckMemberAt(context.Background(), "", testGuildID, testUserID, srv.URL, nil); err == nil ||
		errors.Is(err, discordguild.ErrUserNotInGuild) {
		t.Errorf("empty token: err = %v, want a plain error", err)
	}
	for _, userID := range []string{"", "dev-operator", "../" + testUserID, "12 34", "123456789012345678901"} {
		err := discordguild.CheckMemberAt(context.Background(), "tok", testGuildID, userID, srv.URL, nil)
		if !errors.Is(err, discordguild.ErrUserNotInGuild) {
			t.Errorf("user id %q: err = %v, want ErrUserNotInGuild", userID, err)
		}
	}
	if err := discordguild.CheckMemberAt(context.Background(), "tok", "", testUserID, srv.URL, nil); err == nil {
		t.Error("empty guild id: no error")
	}
	if got := dialed.Load(); got != 0 {
		t.Errorf("refused checks dialed %d times, want 0", got)
	}
}
