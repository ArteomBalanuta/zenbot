package api

import (
	"reflect"
	"testing"

	"github.com/ArteomBalanuta/pastor"
)

func context(t *testing.T) Context {
	t.Helper()
	c, err := NewContextWithCapabilities("room", " Alice ", " Trip ", " Hash ", false, []string{"a"}, []Capability{DynamicSQL})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestModeAndCapabilityWireValues(t *testing.T) {
	for mode, want := range map[InvocationMode]string{DIRECT: "DIRECT", VIBE: "VIBE", MENTION: "MENTION", AMBIENT: "AMBIENT", MODERATION: "MODERATION"} {
		if string(mode) != want {
			t.Fatalf("mode %q, want %q", mode, want)
		}
	}
	if DIRECT != pastor.Direct || VIBE != pastor.Analysis || MENTION != pastor.RequiredReply || AMBIENT != pastor.Background || MODERATION != pastor.Silent {
		t.Fatal("modes do not map onto the library modes")
	}
	for capability, want := range map[Capability]string{DynamicSQL: "DYNAMIC_SQL", ModerationCommands: "MODERATION_COMMANDS", PermanentBan: "PERMANENT_BAN", AdminCommands: "ADMIN_COMMANDS"} {
		if capability != want {
			t.Fatalf("capability %q, want %q", capability, want)
		}
	}
}

func TestContextMapsIdentityOntoLibraryFields(t *testing.T) {
	c, err := NewContextWithModerationTarget("room", "nick", "trip", "hash", true, []string{"a", "b"}, []Capability{ModerationCommands}, "target")
	if err != nil {
		t.Fatal(err)
	}
	want := pastor.Context{Scope: "room", Actor: "nick", Identity: "trip", SecondaryIdentity: "hash", Private: true,
		Participants: []string{"a", "b"}, Capabilities: []string{"MODERATION_COMMANDS"}, RestrictedTarget: "target"}
	if !reflect.DeepEqual(c, want) {
		t.Fatalf("context = %#v, want %#v", c, want)
	}
	plain, err := NewContext("room", "nick", "", "", false, []string{})
	if err != nil {
		t.Fatal(err)
	}
	if plain.Identity != "" || plain.SecondaryIdentity != "" || plain.Private || plain.RestrictedTarget != "" || plain.Capabilities == nil || len(plain.Capabilities) != 0 {
		t.Fatalf("plain context = %#v", plain)
	}
}

func TestContextCopiesCapabilitiesAndMemoryKey(t *testing.T) {
	users := []string{"a"}
	caps := []Capability{DynamicSQL}
	c, err := NewContextWithCapabilities("r", "n", " trip ", "hash", true, users, caps)
	if err != nil {
		t.Fatal(err)
	}
	users[0] = "x"
	caps[0] = PermanentBan
	if c.Participants[0] != "a" || !c.HasCapability(DynamicSQL) || c.HasCapability(PermanentBan) || c.MemoryKey() != "1:r|whisper|trip: trip " {
		t.Fatal(c.MemoryKey())
	}
	if _, err := NewContext("r", "n", "", "", false, nil); err == nil {
		t.Fatal("nil users accepted")
	}
}

func TestContextConstructorsRejectInvalidInput(t *testing.T) {
	if _, err := NewContext("r", "n", "", "", false, nil); err == nil {
		t.Fatal("NewContext accepted nil room users")
	}
	if _, err := NewContextWithCapabilities("r", "n", "", "", false, nil, []Capability{}); err == nil {
		t.Fatal("NewContextWithCapabilities accepted nil room users")
	}
	if _, err := NewContextWithCapabilities("r", "n", "", "", false, []string{}, nil); err == nil {
		t.Fatal("NewContextWithCapabilities accepted nil capabilities")
	}
	if _, err := NewContextWithCapabilities("r", "n", "", "", false, []string{}, []Capability{}, "a", "b"); err == nil {
		t.Fatal("NewContextWithCapabilities accepted two moderation targets")
	}
	if _, err := NewContextWithModerationTarget("r", "n", "", "", false, nil, []Capability{}, "target"); err == nil {
		t.Fatal("NewContextWithModerationTarget accepted nil room users")
	}
	if _, err := NewContextWithModerationTarget("r", "n", "", "", false, []string{}, nil, "target"); err == nil {
		t.Fatal("NewContextWithModerationTarget accepted nil capabilities")
	}
	for _, target := range []string{"", " ", "\t\n"} {
		if _, err := NewContextWithModerationTarget("r", "n", "", "", false, []string{}, []Capability{}, target); err == nil {
			t.Fatalf("NewContextWithModerationTarget accepted blank target %q", target)
		}
	}
}

func TestContextDropsDuplicateCapabilitiesInFirstOrder(t *testing.T) {
	c, err := NewContextWithCapabilities("r", "n", "", "", false, []string{}, []Capability{PermanentBan, DynamicSQL, PermanentBan, AdminCommands, DynamicSQL})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{PermanentBan, DynamicSQL, AdminCommands}; !reflect.DeepEqual(c.Capabilities, want) {
		t.Fatalf("capabilities = %v, want %v", c.Capabilities, want)
	}
	targeted, err := NewContextWithModerationTarget("r", "n", "", "", false, []string{}, []Capability{ModerationCommands, ModerationCommands}, "target")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{ModerationCommands}; !reflect.DeepEqual(targeted.Capabilities, want) {
		t.Fatalf("targeted capabilities = %v, want %v", targeted.Capabilities, want)
	}
}

func TestContextConstructorsCopyTheirInputs(t *testing.T) {
	users := []string{"a", "b"}
	caps := []Capability{DynamicSQL, ModerationCommands}
	plain, err := NewContext("r", "n", "", "", false, users)
	if err != nil {
		t.Fatal(err)
	}
	withCaps, err := NewContextWithCapabilities("r", "n", "", "", false, users, caps)
	if err != nil {
		t.Fatal(err)
	}
	targeted, err := NewContextWithModerationTarget("r", "n", "", "", false, users, caps, "target")
	if err != nil {
		t.Fatal(err)
	}
	users[0], users[1] = "x", "y"
	caps[0], caps[1] = PermanentBan, AdminCommands
	for name, c := range map[string]Context{"NewContext": plain, "NewContextWithCapabilities": withCaps, "NewContextWithModerationTarget": targeted} {
		if !reflect.DeepEqual(c.Participants, []string{"a", "b"}) {
			t.Fatalf("%s retained caller's room users: %v", name, c.Participants)
		}
	}
	for name, c := range map[string]Context{"NewContextWithCapabilities": withCaps, "NewContextWithModerationTarget": targeted} {
		if !reflect.DeepEqual(c.Capabilities, []string{DynamicSQL, ModerationCommands}) {
			t.Fatalf("%s retained caller's capabilities: %v", name, c.Capabilities)
		}
	}
}

func TestContextTreatsBlankOptionalModerationTargetAsAbsent(t *testing.T) {
	for _, target := range []string{"", " ", "\t"} {
		c, err := NewContextWithCapabilities("room", "moderator", "trip", "hash", false, []string{}, []Capability{ModerationCommands}, target)
		if err != nil {
			t.Fatal(err)
		}
		if c.RestrictedTarget != "" {
			t.Fatalf("blank optional moderation target became present: %q", c.RestrictedTarget)
		}
	}
	c, err := NewContextWithCapabilities("room", "moderator", "trip", "hash", false, []string{}, []Capability{ModerationCommands}, "author")
	if err != nil || c.RestrictedTarget != "author" {
		t.Fatalf("optional moderation target = %q, %v", c.RestrictedTarget, err)
	}
}

func TestContextPreservesEmptyCollections(t *testing.T) {
	c, err := NewContextWithCapabilities("r", "n", "", "", false, []string{}, []Capability{})
	if err != nil || c.Participants == nil || c.Capabilities == nil {
		t.Fatalf("empty collections must remain non-nil: %#v %v", c, err)
	}
	plain, err := NewContext("r", "n", "", "", false, []string{})
	if err != nil || plain.Participants == nil || plain.Capabilities == nil {
		t.Fatalf("empty collections must remain non-nil: %#v %v", plain, err)
	}
}

func TestMemoryKeyBytes(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		room, nick, trip, hash string
		whisper                bool
		want                   string
	}{
		{name: "public", room: "room", nick: "Alice", trip: "trip", hash: "hash", want: "4:room|public"},
		{name: "public ignores identity", room: "room", nick: "Bob", want: "4:room|public"},
		{name: "whisper with trip", room: "room", nick: "Alice", trip: "AbC123", hash: "hash", whisper: true, want: "4:room|whisper|trip:AbC123"},
		{name: "whisper keeps trip bytes", room: "r", nick: "n", trip: " trip ", hash: "hash", whisper: true, want: "1:r|whisper|trip: trip "},
		{name: "whisper with only hash", room: "room", nick: "Alice", hash: "HaSh/+=", whisper: true, want: "4:room|whisper|hash:HaSh/+="},
		{name: "whisper with blank trip uses hash", room: "room", nick: "Alice", trip: " \t", hash: "hash", whisper: true, want: "4:room|whisper|hash:hash"},
		{name: "whisper with only nick", room: "room", nick: " Alice ", whisper: true, want: "4:room|whisper|nick: Alice "},
		{name: "whisper with blank trip and hash uses nick", room: "room", nick: "Alice", trip: " ", hash: " ", whisper: true, want: "4:room|whisper|nick:Alice"},
		{name: "non-BMP room public", room: "a\U0001F600b", nick: "Alice", want: "4:a\U0001F600b|public"},
		{name: "non-BMP room whisper", room: "\U0001F600", nick: "Alice", trip: "trip", whisper: true, want: "2:\U0001F600|whisper|trip:trip"},
		{name: "non-ASCII BMP room", room: "café", nick: "Alice", want: "4:café|public"},
		{name: "empty room", room: "", nick: "Alice", want: "0:|public"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := NewContext(tc.room, tc.nick, tc.trip, tc.hash, tc.whisper, []string{})
			if err != nil {
				t.Fatal(err)
			}
			if got := c.MemoryKey(); got != tc.want {
				t.Fatalf("memory key = %q (% x), want %q (% x)", got, got, tc.want, tc.want)
			}
			withCaps, err := NewContextWithCapabilities(tc.room, tc.nick, tc.trip, tc.hash, tc.whisper, []string{"x"}, []Capability{DynamicSQL})
			if err != nil {
				t.Fatal(err)
			}
			if got := withCaps.MemoryKey(); got != tc.want {
				t.Fatalf("memory key with capabilities = %q, want %q", got, tc.want)
			}
			targeted, err := NewContextWithModerationTarget(tc.room, tc.nick, tc.trip, tc.hash, tc.whisper, []string{}, []Capability{ModerationCommands}, "target")
			if err != nil {
				t.Fatal(err)
			}
			if got := targeted.MemoryKey(); got != tc.want {
				t.Fatalf("memory key with moderation target = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRequestConstructorValidationAndMapping(t *testing.T) {
	c := context(t)
	r, err := NewRequest("req", c, "hello", MENTION, "current", true)
	if err != nil {
		t.Fatal(err)
	}
	want := pastor.Request{ID: "req", Context: c, Prompt: "hello", Mode: pastor.RequiredReply, CurrentMessage: "current", Explicit: true}
	if !reflect.DeepEqual(r, want) {
		t.Fatalf("request = %#v, want %#v", r, want)
	}
	r, err = NewRequest("req", c, " hello ", DIRECT, "", false)
	if err != nil || r.Mode != DIRECT || r.CurrentMessage != "" || r.Explicit || r.Prompt != " hello " || r.TaskID != "" || r.Output.Schema != nil {
		t.Fatalf("defaults: %#v %v", r, err)
	}
	for _, mode := range []InvocationMode{DIRECT, VIBE, MENTION, AMBIENT, MODERATION} {
		r, err := NewRequest("req", c, "hello", mode, "text", false)
		if err != nil || r.Mode != mode {
			t.Fatalf("mode %q: %#v %v", mode, r, err)
		}
	}
	roomless, err := NewContextWithCapabilities("", "n", "", "", false, []string{}, []Capability{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewRequest("roomless", roomless, "hello", DIRECT, "", false); err != nil {
		t.Fatalf("blank room is valid in a request context: %v", err)
	}
	for _, tc := range []struct {
		name, id, prompt string
		mode             InvocationMode
	}{
		{"empty request ID", "", "x", DIRECT},
		{"blank request ID", " ", "x", DIRECT},
		{"control-separator request ID", "\t\n\u001c\u001f", "x", DIRECT},
		{"empty prompt", "id", "", DIRECT},
		{"blank prompt", "id", " ", DIRECT},
		{"whitespace prompt", "id", " \t\r\n ", DIRECT},
		{"unknown mode", "id", "x", InvocationMode("BAD")},
		{"empty mode", "id", "x", InvocationMode("")},
		{"lower-case mode", "id", "x", InvocationMode("direct")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if r, err := NewRequest(tc.id, c, tc.prompt, tc.mode, "", false); err == nil {
				t.Fatalf("expected validation, got %#v", r)
			} else if !reflect.DeepEqual(r, pastor.Request{}) {
				t.Fatalf("rejected request was not zero: %#v", r)
			}
		})
	}
	// A no-break space is not blank under the prompt's blank rule.
	if _, err := NewRequest("id", c, " ", DIRECT, "", false); err != nil {
		t.Fatalf("no-break space prompt rejected: %v", err)
	}
}

func TestIdentityPrecedenceAndNormalization(t *testing.T) {
	v, err := FromValues(" TRIP ", "hash", "Nick")
	if err != nil || v.Value() != "trip:trip" {
		t.Fatal(v, err)
	}
	v, err = FromValues(" ", " HASH ", "Nick")
	if err != nil || v.Value() != "hash:hash" {
		t.Fatal(v, err)
	}
	v, err = FromValues("", "", " NICK ")
	if err != nil || v.Value() != "nick:nick" {
		t.Fatal(v, err)
	}
	v, err = FromValues("", "", "a	b")
	if err != nil || v.Value() != "nick:a	b" {
		t.Fatalf("internal whitespace changed: %q %v", v.Value(), err)
	}
	if _, err := FromValues("", "", " "); err == nil {
		t.Fatal("blank nick accepted")
	}
}

func TestIdentityFromContextUsesTripThenHashThenNick(t *testing.T) {
	for _, tc := range []struct{ trip, hash, nick, want string }{
		{" TRIP ", "hash", "Nick", "trip:trip"},
		{"", " HASH ", "Nick", "hash:hash"},
		{" ", "", " NICK ", "nick:nick"},
	} {
		c, err := NewContext("room", tc.nick, tc.trip, tc.hash, false, []string{})
		if err != nil {
			t.Fatal(err)
		}
		v, err := FromContext(&c)
		if err != nil || v.Value() != tc.want {
			t.Fatalf("FromContext(%q,%q,%q) = %q, %v; want %q", tc.trip, tc.hash, tc.nick, v.Value(), err, tc.want)
		}
	}
	if _, err := FromContext(nil); err == nil {
		t.Fatal("nil context accepted")
	}
	blank, err := NewContext("room", " ", "", "", false, []string{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := FromContext(&blank); err == nil {
		t.Fatal("context without any identity accepted")
	}
}
