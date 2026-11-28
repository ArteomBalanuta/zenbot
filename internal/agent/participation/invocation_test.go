package participation

import (
	"reflect"
	"strings"
	"testing"

	"zenbot/internal/agent/api"
	"zenbot/internal/model"
)

func TestFactoryGrantsCapabilitiesByTrustedRoleAndMode(t *testing.T) {
	snapshot := TrustedSnapshot{
		Room:        "room",
		Users:       []string{"alice", "bob"},
		CreatorTrip: "creator-trip",
		AdminTrips:  []string{"admin-trip"},
		Roles:       map[string]Role{"role-admin-trip": RoleAdmin, "moderator-trip": RoleModerator},
	}
	none := []string{}
	sqlAndModeration := []string{api.DynamicSQL, api.ModerationCommands}
	moderation := []string{api.ModerationCommands}
	everything := []string{api.DynamicSQL, api.ModerationCommands, api.PermanentBan, api.AdminCommands}
	for _, tc := range []struct {
		role, trip string
		want       map[api.InvocationMode][]string
	}{
		{"creator", "creator-trip", map[api.InvocationMode][]string{api.DIRECT: everything, api.VIBE: sqlAndModeration, api.MENTION: sqlAndModeration, api.AMBIENT: sqlAndModeration, api.MODERATION: sqlAndModeration}},
		{"configured admin", "admin-trip", map[api.InvocationMode][]string{api.DIRECT: sqlAndModeration, api.VIBE: sqlAndModeration, api.MENTION: sqlAndModeration, api.AMBIENT: none, api.MODERATION: none}},
		{"role admin", "role-admin-trip", map[api.InvocationMode][]string{api.DIRECT: sqlAndModeration, api.VIBE: sqlAndModeration, api.MENTION: sqlAndModeration, api.AMBIENT: none, api.MODERATION: none}},
		{"moderator", "moderator-trip", map[api.InvocationMode][]string{api.DIRECT: moderation, api.VIBE: moderation, api.MENTION: moderation, api.AMBIENT: none, api.MODERATION: none}},
		{"user", "user-trip", map[api.InvocationMode][]string{api.DIRECT: none, api.VIBE: none, api.MENTION: none, api.AMBIENT: none, api.MODERATION: none}},
		{"user without trip", "", map[api.InvocationMode][]string{api.DIRECT: none, api.VIBE: none, api.MENTION: none, api.AMBIENT: none, api.MODERATION: none}},
	} {
		for _, mode := range []api.InvocationMode{api.DIRECT, api.VIBE, api.MENTION, api.AMBIENT, api.MODERATION} {
			t.Run(tc.role+"/"+string(mode), func(t *testing.T) {
				message := model.ChatMessage{Name: "alice", Trip: tc.trip, Hash: "hash", Text: "inbound text"}
				request, err := NewInvocationFactory(nil).Create(snapshot, message, "prompt", mode, true)
				if err != nil {
					t.Fatal(err)
				}
				if got := request.Context.Capabilities; got == nil || !reflect.DeepEqual(got, tc.want[mode]) {
					t.Fatalf("capabilities = %#v, want %#v", got, tc.want[mode])
				}
				if request.Mode != mode || request.Prompt != "prompt" || request.CurrentMessage != "inbound text" || !request.Explicit || strings.TrimSpace(request.ID) == "" {
					t.Fatalf("request = %#v", request)
				}
				c := request.Context
				if c.Scope != "room" || c.Actor != "alice" || c.Identity != tc.trip || c.SecondaryIdentity != "hash" || c.Private || c.RestrictedTarget != "" || !reflect.DeepEqual(c.Participants, []string{"alice", "bob"}) {
					t.Fatalf("context = %#v", c)
				}
			})
		}
	}
}

func TestFactoryWithoutCreatorTripNeverTreatsBlankTripAsCreator(t *testing.T) {
	request, err := NewInvocationFactory(nil).Create(TrustedSnapshot{Room: "room", Users: []string{}}, model.ChatMessage{Name: "alice", Text: "hi"}, "hi", api.DIRECT, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(request.Context.Capabilities) != 0 {
		t.Fatalf("capabilities = %v", request.Context.Capabilities)
	}
}

func TestFactoryMarksWhispersPrivateAndCopiesUsers(t *testing.T) {
	users := []string{"alice"}
	for _, message := range []model.ChatMessage{
		{Name: "alice", Trip: "trip", Text: "hi", Whisper: true},
		{Name: "alice", Trip: "trip", Text: "hi", IsWhisper: true},
	} {
		request, err := NewInvocationFactory(nil).Create(TrustedSnapshot{Room: "room", Users: users}, message, "hi", api.DIRECT, false)
		if err != nil {
			t.Fatal(err)
		}
		if !request.Context.Private || request.Explicit || request.Context.MemoryKey() != "4:room|whisper|trip:trip" {
			t.Fatalf("request = %#v", request)
		}
		users[0] = "mutated"
		if request.Context.Participants[0] != "alice" {
			t.Fatal("request retained mutable trusted users")
		}
		users[0] = "alice"
	}
}

func TestFactoryCreateModerationBuildsBotRequestBoundToTarget(t *testing.T) {
	users := []string{"author", "other"}
	snapshot := TrustedSnapshot{Room: "room", Users: users, CreatorTrip: "creator", AdminTrips: []string{"author-trip"}, Roles: map[string]Role{"author-trip": RoleAdmin}}
	message := model.ChatMessage{Name: "author", Trip: "author-trip", Hash: "author-hash", Text: "reviewed text", Whisper: true}
	factory := NewInvocationFactory(nil)
	request, err := factory.CreateModeration(snapshot, "bot", "author", message, "prompt")
	if err != nil {
		t.Fatal(err)
	}
	if request.Mode != api.MODERATION || request.Prompt != "prompt" || request.CurrentMessage != "reviewed text" || request.Explicit || strings.TrimSpace(request.ID) == "" {
		t.Fatalf("request = %#v", request)
	}
	c := request.Context
	if c.Scope != "room" || c.Actor != "bot" || c.Identity != "creator" || c.SecondaryIdentity != "" || c.Private || c.RestrictedTarget != "author" {
		t.Fatalf("context = %#v", c)
	}
	if !reflect.DeepEqual(c.Capabilities, []string{api.ModerationCommands}) {
		t.Fatalf("capabilities = %v", c.Capabilities)
	}
	users[0] = "mutated"
	if !reflect.DeepEqual(c.Participants, []string{"author", "other"}) {
		t.Fatalf("participants = %v", c.Participants)
	}
	second, err := factory.CreateModeration(snapshot, "bot", "author", message, "prompt")
	if err != nil || second.ID == request.ID {
		t.Fatalf("request IDs must differ: %q %q %v", request.ID, second.ID, err)
	}
	for _, tc := range []struct{ name, bot, target, prompt string }{
		{"blank bot nick", " ", "author", "prompt"},
		{"blank target", "bot", " \t", "prompt"},
		{"blank prompt", "bot", "author", " "},
	} {
		if got, err := factory.CreateModeration(snapshot, tc.bot, tc.target, message, tc.prompt); err == nil {
			t.Fatalf("%s accepted: %#v", tc.name, got)
		}
	}
}
