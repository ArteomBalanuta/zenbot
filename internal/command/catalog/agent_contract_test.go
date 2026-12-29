package catalog

import (
	"encoding/json"
	"reflect"
	"sort"
	"strings"
	"testing"

	agentcontract "github.com/ArteomBalanuta/pastor/contract"
)

func TestPrefixContractSupportsMultipleTokensAndInspection(t *testing.T) {
	entry, _ := AgentEntry("prefix")
	for _, test := range []struct{ input, want string }{{`{"prefix":". *"}`, ". *"}, {`{}`, ""}, {`{"prefix":"$"}`, "$"}} {
		tail, err := entry.Agent.Arguments.Encode(json.RawMessage(test.input))
		if err != nil || tail != test.want {
			t.Fatalf("%s: tail=%q err=%v", test.input, tail, err)
		}
	}
}

func TestAgentArgumentContractsEncodeTypedInvocations(t *testing.T) {
	kick, ok := AgentEntry("kick")
	if !ok {
		t.Fatal("kick agent entry is unavailable")
	}
	tests := []struct {
		name     string
		contract AgentArgumentContract
		input    string
		want     string
		wantErr  bool
	}{
		{name: "empty", contract: emptyArguments(), input: `{}`, want: ""},
		{name: "empty rejects values", contract: emptyArguments(), input: `{"value":"x"}`, wantErr: true},
		{name: "required positional", contract: positionalArguments(requiredString("nick", "Target nick.")), input: `{"nick":"@jill"}`, want: "@jill"},
		{name: "optional positional omitted", contract: positionalArguments(optionalString("reason", "AFK reason.")), input: `{}`, want: ""},
		{name: "ordered positional", contract: positionalArguments(requiredString("nick", "Target nick."), requiredString("message", "Message body.")), input: `{"message":"hello there","nick":"jill"}`, want: "jill hello there"},
		{name: "boolean enabled", contract: booleanStateArguments("enabled", "Enable captcha.", "on", "off"), input: `{"enabled":true}`, want: "on"},
		{name: "boolean disabled", contract: booleanStateArguments("enabled", "Enable captcha.", "on", "off"), input: `{"enabled":false}`, want: "off"},
		{name: "comma list", contract: commaListArguments("trips", "Trips.", "role", "Role.", []string{"ADMIN", "MODERATOR"}), input: `{"trips":["one","two"],"role":"MODERATOR"}`, want: "one,two MODERATOR"},
		{name: "kick nick", contract: kick.Agent.Arguments, input: `{"nick":"@jill"}`, want: "@jill"},
		{name: "kick rejects legacy mode", contract: kick.Agent.Arguments, input: `{"mode":"exact","targets":["@jill"]}`, wantErr: true},
		{name: "shadow ban exact", contract: shadowBanArguments(), input: `{"mode":"exact","target":"jill"}`, want: "jill"},
		{name: "shadow ban exact rejects contains selector collision", contract: shadowBanArguments(), input: `{"mode":"exact","target":"-c"}`, wantErr: true},
		{name: "shadow ban contains", contract: shadowBanArguments(), input: `{"mode":"contains","target":"raid"}`, want: "-c raid"},
		{name: "automove enable", contract: automoveArguments(), input: `{"operation":"enable"}`, want: "on"},
		{name: "automove disable", contract: automoveArguments(), input: `{"operation":"disable"}`, want: "off"},
		{name: "automove configure", contract: automoveArguments(), input: `{"operation":"configure","source":"purgatory","destination":"lounge"}`, want: "purgatory lounge"},
		{name: "automove requires rooms", contract: automoveArguments(), input: `{"operation":"configure"}`, wantErr: true},
		{name: "notes list", contract: notesArguments(), input: `{"operation":"list"}`, want: ""},
		{name: "notes purge", contract: notesArguments(), input: `{"operation":"purge"}`, want: "purge"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := test.contract.Encode(json.RawMessage(test.input))
			if test.wantErr {
				if err == nil {
					t.Fatalf("Encode(%s) succeeded with %q; want error", test.input, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("Encode(%s): %v", test.input, err)
			}
			if got != test.want {
				t.Fatalf("Encode(%s) = %q, want %q", test.input, got, test.want)
			}
		})
	}
}

func TestKickAgentArgumentsAcceptOneNickname(t *testing.T) {
	kick, ok := AgentEntry("kick")
	if !ok {
		t.Fatal("kick agent entry is unavailable")
	}
	contract := kick.Agent.Arguments
	raw := json.RawMessage(`{"nick":"tajweed"}`)
	if err := agentcontract.ValidateArguments(contract.Schema(), raw); err != nil {
		t.Fatalf("kick schema rejected one nickname: %v", err)
	}
	got, err := contract.Encode(raw)
	if err != nil {
		t.Fatalf("kick Encode: %v", err)
	}
	if got != "tajweed" {
		t.Fatalf("kick Encode = %q, want %q", got, "tajweed")
	}
}

func TestConditionalAgentSchemaEncoderParity(t *testing.T) {
	kick, ok := AgentEntry("kick")
	if !ok {
		t.Fatal("kick agent entry is unavailable")
	}
	tests := []struct {
		name     string
		contract AgentArgumentContract
		input    string
		want     string
		valid    bool
	}{
		{name: "automove enable", contract: automoveArguments(), input: `{"operation":"enable"}`, want: "on", valid: true},
		{name: "automove enable rejects rooms", contract: automoveArguments(), input: `{"operation":"enable","source":"a","destination":"b"}`},
		{name: "automove configure", contract: automoveArguments(), input: `{"operation":"configure","source":"a","destination":"b"}`, want: "a b", valid: true},
		{name: "automove configure requires both rooms", contract: automoveArguments(), input: `{"operation":"configure","source":"a"}`},
		{name: "kick nick", contract: kick.Agent.Arguments, input: `{"nick":"alice"}`, want: "alice", valid: true},
		{name: "kick requires nick", contract: kick.Agent.Arguments, input: `{}`},
		{name: "kick rejects legacy mode", contract: kick.Agent.Arguments, input: `{"mode":"multiple","targets":["alice","bob"]}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			raw := json.RawMessage(tc.input)
			schemaErr := agentcontract.ValidateArguments(tc.contract.Schema(), raw)
			if !tc.valid {
				if _, err := tc.contract.Encode(raw); err == nil {
					t.Fatalf("encoder accepted invalid arguments %s", raw)
				}
				return
			}
			if schemaErr != nil {
				t.Fatalf("schema rejected valid arguments: %v", schemaErr)
			}
			encoded, err := tc.contract.Encode(raw)
			if err != nil || encoded != tc.want {
				t.Fatalf("encoded=%q err=%v, want %q", encoded, err, tc.want)
			}
		})
	}
}

func TestEveryAgentCommandExposesRootObjectParameters(t *testing.T) {
	for _, definition := range AgentEntries() {
		var schema struct {
			Type       string                     `json:"type"`
			Properties map[string]json.RawMessage `json:"properties"`
		}
		if err := json.Unmarshal(definition.Agent.Arguments.Schema(), &schema); err != nil || schema.Type != "object" || schema.Properties == nil {
			t.Errorf("%s must expose a plain root object: %s (error %v)", definition.Canonical, definition.Agent.Arguments.Schema(), err)
		}
	}
}

func TestAgentArgumentContractSchemaIsDefensivelyCopied(t *testing.T) {
	arguments := positionalArguments(requiredString("nick", "Target nick."))
	first := arguments.Schema()
	first[0] = '['
	if second := arguments.Schema(); len(second) == 0 || second[0] != '{' {
		t.Fatalf("Schema leaked mutable bytes: %q", second)
	}
}

func TestAgentCatalogHasCompleteSingleSourceContracts(t *testing.T) {
	if err := ValidateAgentContracts(); err != nil {
		t.Fatal(err)
	}
	var actionable int
	hidden := make([]string, 0, 5)
	for _, entry := range Entries() {
		if entry.Agent.Actionable {
			actionable++
			if len(entry.Agent.Examples) == 0 {
				t.Fatalf("actionable command %q has no examples", entry.Canonical)
			}
			for _, example := range entry.Agent.Examples {
				if err := agentcontract.ValidateArguments(entry.Agent.Arguments.Schema(), example.Arguments); err != nil {
					t.Fatalf("%s schema rejects catalog example %q: %v", entry.Canonical, example.Prompt, err)
				}
				tail, err := entry.Agent.Arguments.Encode(example.Arguments)
				if err != nil {
					t.Fatalf("%s example %q is invalid: %v", entry.Canonical, example.Prompt, err)
				}
				if len(tail) > maxAgentCommandTailBytes {
					t.Fatalf("%s example encoded to %d bytes", entry.Canonical, len(tail))
				}
			}
		} else {
			hidden = append(hidden, entry.Canonical)
		}
	}
	sort.Strings(hidden)
	if actionable != 59 {
		t.Fatalf("actionable command count = %d, want 59", actionable)
	}
	if want := []string{"g", "l", "mine", "vibe", "whiskey", "ws", "wsa"}; !reflect.DeepEqual(hidden, want) {
		t.Fatalf("hidden commands = %v, want %v", hidden, want)
	}
}

func TestEntriesReturnDefensiveAgentMetadataCopies(t *testing.T) {
	first := Entries()
	first[0].Agent.Targets[0] = "mutated"
	first[0].Agent.Examples[0].Arguments[0] = '['
	second := Entries()
	if second[0].Agent.Targets[0] == "mutated" || strings.HasPrefix(string(second[0].Agent.Examples[0].Arguments), "[") {
		t.Fatalf("Entries leaked agent metadata: %#v", second[0].Agent)
	}
}

func TestAgentCatalogDerivedPoliciesRemainExact(t *testing.T) {
	ban, ok := AgentEntry("ban")
	if !ok || Access(ban) != AgentPermanentBan || !TargetsUser("ban") || !ban.Agent.RunCommandCompatible {
		t.Fatalf("ban policy = %#v", ban.Agent)
	}
	prefix, ok := AgentEntry("prefix")
	if !ok || Access(prefix) != AgentAdmin || TargetsUser("prefix") || prefix.Agent.RunCommandCompatible {
		t.Fatalf("prefix policy = %#v", prefix.Agent)
	}
	nuke, ok := AgentEntry("nuke")
	nukeDescription := strings.ToLower(nuke.Agent.Description)
	if !ok || Access(nuke) != AgentPermanentBan || !strings.Contains(nukeDescription, "ban request") || !strings.Contains(nukeDescription, "lock request") || !strings.Contains(nukeDescription, "not server application") {
		t.Fatalf("nuke policy = %#v", nuke.Agent)
	}
	if _, ok := AgentEntry("l"); ok {
		t.Fatal("hidden recursive command l was exposed")
	}
}

func TestRemoteModerationCatalogDescriptionsDefineRequestBoundary(t *testing.T) {
	for _, name := range []string{"authorize", "deauthorize", "ban", "unban", "unbanall", "captcha", "lock", "mute", "unmute", "color", "flair", "kick", "overflow"} {
		definition, ok := AgentEntry(name)
		description := strings.ToLower(definition.Agent.Description)
		if !ok || !strings.Contains(description, "request") || !strings.Contains(description, "server application is not confirmed") {
			t.Errorf("%s description does not define its request boundary: %q", name, definition.Agent.Description)
		}
	}

	resurrect, ok := AgentEntry("resurrect")
	if !ok || !strings.Contains(strings.ToLower(resurrect.Agent.Description), "kick-to-destination request") || !strings.Contains(strings.ToLower(resurrect.Agent.Description), "not the move") {
		t.Errorf("resurrect description does not distinguish submission from a completed move: %q", resurrect.Agent.Description)
	}
	shadowBan, ok := AgentEntry("shadowban")
	if !ok || !strings.Contains(strings.ToLower(shadowBan.Agent.Description), "save local shadow-ban") || !strings.Contains(strings.ToLower(shadowBan.Agent.Description), "kick request") || !strings.Contains(strings.ToLower(shadowBan.Agent.Description), "local persistence is confirmed") {
		t.Errorf("shadowban description does not distinguish local persistence from remote application: %q", shadowBan.Agent.Description)
	}
}

func TestAgentCatalogDeclaresAuthoritativePrimaryIntents(t *testing.T) {
	list, ok := AgentEntry("list")
	if !ok || list.Agent.PrimaryIntent != "remote_room_presence" || list.Agent.InternalFallback {
		t.Fatalf("list routing policy = %#v", list.Agent)
	}
	nicks, ok := AgentEntry("nicks")
	if !ok || nicks.Agent.PrimaryIntent != "trip_nicknames" || nicks.Agent.InternalFallback {
		t.Fatalf("nicks routing policy = %#v", nicks.Agent)
	}
	messages, ok := AgentEntry("messages")
	if !ok || messages.Agent.PrimaryIntent != "trip_public_message_history" || messages.Agent.InternalFallback {
		t.Fatalf("messages routing policy = %#v", messages.Agent)
	}
	seen := map[string]string{}
	for _, entry := range AgentEntries() {
		intent := entry.Agent.PrimaryIntent
		if intent == "" {
			t.Fatalf("command %q has no primary intent", entry.Canonical)
		}
		if entry.Agent.InternalFallback {
			continue
		}
		if owner, duplicate := seen[intent]; duplicate {
			t.Fatalf("intent %q is owned by %q and %q", intent, owner, entry.Canonical)
		}
		seen[intent] = entry.Canonical
	}
}

func TestActiveAgentContractDescribesExactTripWithCompatibilityKey(t *testing.T) {
	active, ok := AgentEntry("active")
	if !ok {
		t.Fatal("active agent entry missing")
	}
	schema := string(active.Agent.Arguments.Schema())
	if active.Agent.Description != "Display activity statistics for one exact trip." || !strings.Contains(schema, `"identity"`) || !strings.Contains(schema, "Exact trip value; nicknames are not accepted.") || strings.Contains(schema, `"trip":`) {
		t.Fatalf("active contract description=%q schema=%s", active.Agent.Description, schema)
	}
}
