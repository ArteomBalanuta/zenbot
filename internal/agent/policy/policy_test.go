package policy

import (
	"encoding/json"
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/ArteomBalanuta/pastor"
	prompts "github.com/ArteomBalanuta/pastor/prompts"

	"zenbot/internal/agent/api"
)

var updateGolden = flag.Bool("update", false, "rewrite testdata golden files from the policy's current output")

const (
	goldenCreatorTrip = "Cr8tor"
	goldenMarker      = "[[SATURN_NO_REPLY]]"
	goldenRoom        = "lounge"
	goldenTarget      = "mallory"
	goldenPrompt      = "is 100% of the \"deploy\" done?\n  second line, kept as typed <&>"
	metadataLabel     = "TRUSTED_RUNTIME_METADATA="
)

// goldenCase is one rendered request. Its name is the golden file stem.
type goldenCase struct {
	name    string
	request pastor.Request
}

// goldenCases is the full table: every mode for every caller, in the public
// room and in a whisper. MODERATION carries the reviewed author as its target.
func goldenCases() []goldenCase {
	modes := []struct {
		name string
		mode pastor.Mode
	}{
		{"direct", pastor.Direct},
		{"mention", pastor.RequiredReply},
		{"ambient", pastor.Background},
		{"moderation", pastor.Silent},
		{"vibe", pastor.Analysis},
	}
	callers := []struct {
		name, nick, trip, hash string
		capabilities           []string
	}{
		{"creator", "ada", goldenCreatorTrip, "hashA", []string{api.DynamicSQL, api.ModerationCommands, api.PermanentBan, api.AdminCommands}},
		{"moderator", "grace", "ModTrp", "hashG", []string{api.ModerationCommands}},
		// Pastor hands a policy an empty, non-nil list for a caller without capabilities.
		{"user", "linus", "", "hashL", []string{}},
	}
	var cases []goldenCase
	for _, mode := range modes {
		for _, caller := range callers {
			for _, private := range []bool{false, true} {
				visibility := "public"
				if private {
					visibility = "whisper"
				}
				target := ""
				if mode.mode == pastor.Silent {
					target = goldenTarget
				}
				name := mode.name + "-" + caller.name + "-" + visibility
				cases = append(cases, goldenCase{name: name, request: pastor.Request{
					ID: "request-" + name,
					Context: pastor.Context{
						Scope: goldenRoom, Actor: caller.nick, Identity: caller.trip, SecondaryIdentity: caller.hash,
						Private:          private,
						Participants:     []string{"ada", "grace", "linus", goldenTarget},
						Capabilities:     append([]string{}, caller.capabilities...),
						RestrictedTarget: target,
					},
					Prompt:         goldenPrompt,
					Mode:           mode.mode,
					CurrentMessage: goldenPrompt,
				}})
			}
		}
	}
	return cases
}

func goldenPath(name, kind string) string {
	return filepath.Join("testdata", name+"."+kind+".golden")
}

func readGolden(t *testing.T, name, kind string) string {
	t.Helper()
	contents, err := os.ReadFile(goldenPath(name, kind))
	if err != nil {
		t.Fatalf("read golden file: %v", err)
	}
	return string(contents)
}

func goldenPolicy(t *testing.T) *Policy {
	t.Helper()
	catalog, err := NewCatalog()
	if err != nil {
		t.Fatal(err)
	}
	policy, err := New(Config{CreatorTrip: goldenCreatorTrip, NoReplyMarker: goldenMarker}, catalog)
	if err != nil {
		t.Fatal(err)
	}
	return policy
}

func publicRequest(mode pastor.Mode, capabilities ...string) pastor.Request {
	return pastor.Request{
		ID: "unique-request-id-not-for-the-model",
		Context: pastor.Context{
			Scope: "room", Actor: "alice", Identity: "trip", SecondaryIdentity: "hash",
			Participants: []string{"alice", "jill"},
			Capabilities: append([]string{}, capabilities...),
		},
		Prompt: "hello",
		Mode:   mode,
	}
}

// metadataOf decodes the trusted metadata object that ends a system prompt.
func metadataOf(t *testing.T, system string) (string, map[string]any) {
	t.Helper()
	index := strings.LastIndex(system, metadataLabel)
	if index < 0 {
		t.Fatalf("system prompt has no %s section: %s", metadataLabel, system)
	}
	raw := system[index+len(metadataLabel):]
	var decoded map[string]any
	if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
		t.Fatalf("metadata is not one JSON object: %v: %s", err, raw)
	}
	return raw, decoded
}

func TestPolicyRendersGoldenFiles(t *testing.T) {
	policy := goldenPolicy(t)
	expected := map[string]bool{}
	for _, tc := range goldenCases() {
		t.Run(tc.name, func(t *testing.T) {
			system, err := policy.System(tc.request)
			if err != nil {
				t.Fatal(err)
			}
			input, err := policy.Input(tc.request)
			if err != nil {
				t.Fatal(err)
			}
			for kind, rendered := range map[string]string{"system": system, "input": input} {
				if *updateGolden {
					if err := os.MkdirAll("testdata", 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(goldenPath(tc.name, kind), []byte(rendered), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				if golden := readGolden(t, tc.name, kind); rendered != golden {
					t.Errorf("%s differs from %s\n got: %q\nwant: %q", kind, goldenPath(tc.name, kind), rendered, golden)
				}
			}
		})
		expected[filepath.Base(goldenPath(tc.name, "system"))] = true
		expected[filepath.Base(goldenPath(tc.name, "input"))] = true
	}
	if len(expected) != 60 {
		t.Fatalf("case table names %d golden files, want 60", len(expected))
	}
	entries, err := os.ReadDir("testdata")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".golden") && !expected[entry.Name()] {
			t.Errorf("testdata/%s belongs to no case of the table", entry.Name())
		}
	}
}

func TestSystemMetadataDescribesTheTrustedCaller(t *testing.T) {
	policy := goldenPolicy(t)
	byName := map[string]pastor.Request{}
	for _, tc := range goldenCases() {
		byName[tc.name] = tc.request
	}
	render := func(request pastor.Request) (string, map[string]any) {
		t.Helper()
		system, err := policy.System(request)
		if err != nil {
			t.Fatal(err)
		}
		return metadataOf(t, system)
	}

	raw, _ := render(byName["direct-creator-public"])
	want := `{"caller":{"canAdminister":true,"canModerate":true,"canPermanentlyBan":true,` +
		`"capabilities":["DYNAMIC_SQL","MODERATION_COMMANDS","PERMANENT_BAN","ADMIN_COMMANDS"],"isCreator":true,"nick":"ada"},` +
		`"invocationMode":"DIRECT","noReplyMarker":"[[SATURN_NO_REPLY]]","requestKind":"TALK","room":"lounge","whisper":false}`
	if raw != want {
		t.Fatalf("creator metadata\n got: %s\nwant: %s", raw, want)
	}

	raw, _ = render(byName["moderation-moderator-whisper"])
	want = `{"caller":{"canAdminister":false,"canModerate":true,"canPermanentlyBan":false,` +
		`"capabilities":["MODERATION_COMMANDS"],"isCreator":false,"nick":"grace"},` +
		`"invocationMode":"MODERATION","moderationTarget":"mallory","noReplyMarker":"[[SATURN_NO_REPLY]]",` +
		`"requestKind":"TALK","room":"lounge","whisper":true}`
	if raw != want {
		t.Fatalf("moderation metadata\n got: %s\nwant: %s", raw, want)
	}

	for _, tc := range goldenCases() {
		if tc.request.Mode == pastor.Analysis {
			continue
		}
		raw, decoded := render(tc.request)
		if decoded["requestKind"] != "TALK" || decoded["invocationMode"] != string(tc.request.Mode) {
			t.Errorf("%s: request kind or mode is wrong: %s", tc.name, raw)
		}
		_, hasTarget := decoded["moderationTarget"]
		if wantTarget := tc.request.Context.RestrictedTarget != ""; hasTarget != wantTarget {
			t.Errorf("%s: moderationTarget present = %v, want %v: %s", tc.name, hasTarget, wantTarget, raw)
		}
		noCapabilities := len(tc.request.Context.Capabilities) == 0
		if strings.Contains(raw, `"capabilities":null`) != noCapabilities {
			t.Errorf("%s: capabilities are null only for a caller without any: %s", tc.name, raw)
		}
	}
}

func TestSystemRendersNullCapabilitiesForNilAndEmptyLists(t *testing.T) {
	policy := goldenPolicy(t)
	for name, capabilities := range map[string][]string{"nil": nil, "empty": {}} {
		request := publicRequest(pastor.Direct)
		request.Context.Capabilities = capabilities
		system, err := policy.System(request)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := metadataOf(t, system)
		if !strings.Contains(raw, `"capabilities":null`) || strings.Contains(raw, `"capabilities":[]`) {
			t.Errorf("%s capability list did not render as null: %s", name, raw)
		}
		if strings.Contains(raw, "moderationTarget") {
			t.Errorf("%s: moderationTarget rendered without a restricted target: %s", name, raw)
		}
	}
}

func TestSystemMarksOnlyTheConfiguredCreatorTrip(t *testing.T) {
	catalog, err := NewCatalog()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, creatorTrip, callerTrip string
		want                          bool
	}{
		{"matching trip", "trip", "trip", true},
		{"other trip", "creator", "trip", false},
		{"no creator configured and no caller trip", "", "", false},
	} {
		policy, err := New(Config{CreatorTrip: tc.creatorTrip}, catalog)
		if err != nil {
			t.Fatal(err)
		}
		request := publicRequest(pastor.Direct)
		request.Context.Identity = tc.callerTrip
		system, err := policy.System(request)
		if err != nil {
			t.Fatal(err)
		}
		_, decoded := metadataOf(t, system)
		if got := decoded["caller"].(map[string]any)["isCreator"]; got != tc.want {
			t.Errorf("%s: isCreator = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestSystemSelectsParticipationAndDatabasePolicies(t *testing.T) {
	policy := goldenPolicy(t)
	openings := map[pastor.Mode]string{
		pastor.Direct:        "This is DIRECT: complete the caller's request.",
		pastor.RequiredReply: "This is MENTION: the bot was addressed directly.",
		pastor.Background:    "This is AMBIENT: answer only when the message is relevant",
		pastor.Silent:        "This is a silent ambient moderation review, not a conversation.",
	}
	for _, mode := range []pastor.Mode{pastor.Direct, pastor.RequiredReply, pastor.Background, pastor.Silent} {
		system, err := policy.System(publicRequest(mode))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(system, `"invocationMode":"`+string(mode)+`"`) {
			t.Errorf("%s prompt omits its mode metadata: %s", mode, system)
		}
		for other, opening := range openings {
			if strings.Contains(system, opening) != (other == mode) {
				t.Errorf("%s prompt has the wrong participation section (%s opening)", mode, other)
			}
		}
		if strings.Contains(system, "%!") {
			t.Errorf("%s prompt has a formatting defect: %s", mode, system)
		}
		// AMBIENT and MODERATION spell the marker out twice; metadata names it once more.
		wantMarkers := 1
		if mode == pastor.Background || mode == pastor.Silent {
			wantMarkers = 3
		}
		if got := strings.Count(system, goldenMarker); got != wantMarkers {
			t.Errorf("%s prompt names the no-reply marker %d times, want %d", mode, got, wantMarkers)
		}
	}
	plain, err := policy.System(publicRequest(pastor.Direct))
	if err != nil {
		t.Fatal(err)
	}
	dynamic, err := policy.System(publicRequest(pastor.Direct, api.DynamicSQL))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(plain, "database_sql") {
		t.Fatal("disabled database policy exposed database_sql")
	}
	if !strings.Contains(dynamic, "database_sql") {
		t.Fatal("enabled database policy omitted database_sql")
	}
	shared, private := publicRequest(pastor.Direct), publicRequest(pastor.Direct)
	private.Context.Private = true
	sharedSystem, err := policy.System(shared)
	if err != nil {
		t.Fatal(err)
	}
	privateSystem, err := policy.System(private)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sharedSystem, "shared room") || !strings.Contains(privateSystem, "private whisper") || !strings.Contains(privateSystem, `"whisper":true`) {
		t.Fatal("system prompt does not name the place the request came from")
	}
}

func TestSystemPromptContent(t *testing.T) {
	policy := goldenPolicy(t)
	for _, tc := range []struct {
		name      string
		request   pastor.Request
		lowercase bool
		required  []string
		forbidden []string
	}{
		{
			name:    "moderation receipts are defined at their producing boundary",
			request: publicRequest(pastor.Direct, api.ModerationCommands),
			required: []string{
				"documented boundary",
				"outbound moderation",
				"request transmission",
				"never server application",
				"local command acknowledgment is not independent remote server evidence",
				"roster snapshot is selection evidence only",
				"silent request action, such as kick",
				"request was sent",
			},
		},
		{
			name:      "request-local, identity and roster data stay out of the system role",
			request:   publicRequest(pastor.Direct),
			required:  []string{`"invocationMode":"DIRECT"`, `"requestKind":"TALK"`, `"room":"room"`, `"nick":"alice"`},
			forbidden: []string{"unique-request-id-not-for-the-model", `"correlationId"`, `"requestKindPhase"`, `"toolEvidence"`, `"attemptedCount"`, `"trip"`, `"hash"`, "roomUsersSnapshot", "jill", "hello"},
		},
		{
			name:    "trusted moderator authority is carried",
			request: publicRequest(pastor.Direct, api.ModerationCommands),
			required: []string{
				`"capabilities":["MODERATION_COMMANDS"]`,
				`"canModerate":true`,
				`"canPermanentlyBan":false`,
				`"canAdminister":false`,
				"They have already been filtered for this caller",
				"Only trusted runtime metadata and current tool availability describe permissions",
			},
		},
		{
			name:      "regular questions are answered directly without a quote-only persona",
			request:   publicRequest(pastor.Direct),
			lowercase: true,
			required:  []string{"ordinary conversation and explanations can be answered directly"},
			forbidden: []string{"precise literary quotation engine", "emit exactly one attributed quote", "your sole task is to output a single"},
		},
		{
			name:      "terse option replies continue the prior exchange",
			request:   publicRequest(pastor.Direct),
			lowercase: true,
			required:  []string{"short approval or numbered selection", "recent matching proposal"},
		},
		{
			name:      "production command tool names are used",
			request:   publicRequest(pastor.Direct),
			required:  []string{"current provider tool definitions", "saturn_weather", "saturn_time"},
			forbidden: []string{"Only commands exposed by run_command exist", "call run_command before answering", "for a run_command tool call"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			system, err := policy.System(tc.request)
			if err != nil {
				t.Fatal(err)
			}
			if tc.lowercase {
				system = strings.ToLower(system)
			}
			for _, required := range tc.required {
				if !strings.Contains(system, required) {
					t.Errorf("system prompt omits %q", required)
				}
			}
			for _, forbidden := range tc.forbidden {
				if strings.Contains(system, forbidden) {
					t.Errorf("system prompt contains %q", forbidden)
				}
			}
		})
	}
}

func TestVibeSystemPromptIsTheDedicatedResourceUnchanged(t *testing.T) {
	want, err := os.ReadFile(filepath.Join("..", "..", "..", "resources", "agent", "system", "room-vibe.txt"))
	if err != nil {
		t.Fatal(err)
	}
	request := publicRequest(pastor.Analysis, api.DynamicSQL, api.ModerationCommands)
	request.Context.RestrictedTarget = goldenTarget
	system, err := goldenPolicy(t).System(request)
	if err != nil {
		t.Fatal(err)
	}
	if system != string(want) {
		t.Fatalf("VIBE system prompt is not room-vibe.txt byte for byte: %q", system)
	}
	if strings.Contains(system, metadataLabel) {
		t.Fatal("VIBE system prompt carries runtime metadata")
	}
}

func TestInputContextualizesTheNewestRequest(t *testing.T) {
	policy := goldenPolicy(t)
	request := publicRequest(pastor.Direct)
	request.Prompt = "50% off?\n%s stays literal"
	public, err := policy.Input(request)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(public, "CURRENT REQUEST:") || !strings.HasSuffix(public, "\nPublic Saturn message from @alice in #room:\n"+request.Prompt) {
		t.Fatalf("public input = %q", public)
	}
	request.Context.Private = true
	private, err := policy.Input(request)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(private, "\nPrivate Saturn whisper from @alice in #room:\n"+request.Prompt) {
		t.Fatalf("whisper input = %q", private)
	}
	if strings.Replace(public, "Public Saturn message", "Private Saturn whisper", 1) != private {
		t.Fatal("public and whisper inputs differ beyond their label")
	}
}

func TestAllowToolFollowsModeAndVisibility(t *testing.T) {
	policy := goldenPolicy(t)
	tools := []string{
		"saturn_mute", "saturn_kick", "saturn_weather", "saturn_list", "saturn_captcha",
		"user_message_history", "room_users", "database_sql", "run_command", "",
	}
	allowed := func(mode pastor.Mode, private bool, name string) bool {
		request := publicRequest(mode, api.DynamicSQL, api.ModerationCommands, api.PermanentBan, api.AdminCommands)
		request.Context.Private = private
		return policy.AllowTool(request, name)
	}
	modes := []pastor.Mode{pastor.Direct, pastor.RequiredReply, pastor.Background, pastor.Silent, pastor.Analysis}
	for _, mode := range modes {
		for _, name := range tools {
			if allowed(mode, true, name) {
				t.Errorf("%s offers %q in a private context", mode, name)
			}
		}
	}
	for _, name := range tools {
		if allowed(pastor.Analysis, false, name) {
			t.Errorf("VIBE offers %q", name)
		}
		if got, want := allowed(pastor.Silent, false, name), name == "saturn_mute"; got != want {
			t.Errorf("MODERATION offers %q = %v, want %v", name, got, want)
		}
		if got, want := allowed(pastor.Background, false, name), !strings.HasPrefix(name, "saturn_"); got != want {
			t.Errorf("AMBIENT offers %q = %v, want %v", name, got, want)
		}
		if !allowed(pastor.Direct, false, name) || !allowed(pastor.RequiredReply, false, name) {
			t.Errorf("DIRECT or MENTION withholds %q", name)
		}
	}
	if !allowed(pastor.Background, false, "user_message_history") || !allowed(pastor.Background, false, "room_users") {
		t.Fatal("AMBIENT withholds its read tools")
	}
	if !allowed(pastor.Silent, false, "saturn_mute") {
		t.Fatal("MODERATION withholds saturn_mute")
	}
}

type stubCatalog struct{ err error }

func (c stubCatalog) Text(name string) (string, error) { return name, c.err }
func (c stubCatalog) Formatted(name string, _ ...any) (string, error) {
	return name, c.err
}

func TestNewRejectsNilCatalogAndDefaultsTheMarker(t *testing.T) {
	if policy, err := New(Config{}, nil); err == nil || policy != nil {
		t.Fatalf("nil catalog: policy = %v, error = %v", policy, err)
	}
	// A catalog that failed to load is a nil pointer, not a usable catalog.
	if policy, err := New(Config{}, (*prompts.Catalog)(nil)); err == nil || policy != nil {
		t.Fatalf("nil loaded catalog: policy = %v, error = %v", policy, err)
	}
	catalog, err := NewCatalog()
	if err != nil {
		t.Fatal(err)
	}
	policy, err := New(Config{}, catalog)
	if err != nil {
		t.Fatal(err)
	}
	system, err := policy.System(publicRequest(pastor.Background))
	if err != nil {
		t.Fatal(err)
	}
	if _, decoded := metadataOf(t, system); decoded["noReplyMarker"] != "NO_REPLY" {
		t.Fatalf("default marker = %v, want NO_REPLY", decoded["noReplyMarker"])
	}
	if !strings.Contains(system, "return exactly NO_REPLY and remain silent") || !strings.Contains(system, "return exactly NO_REPLY. Return no other text") {
		t.Fatalf("ambient participation does not spell out the default marker: %s", system)
	}
	custom, err := New(Config{NoReplyMarker: "<quiet>"}, catalog)
	if err != nil {
		t.Fatal(err)
	}
	system, err = custom.System(publicRequest(pastor.Silent))
	if err != nil {
		t.Fatal(err)
	}
	if _, decoded := metadataOf(t, system); decoded["noReplyMarker"] != "<quiet>" || strings.Count(system, "<quiet>") != 2 {
		t.Fatalf("configured marker is not rendered: %s", system)
	}
}

func TestInvalidModeAndCatalogErrorsPropagate(t *testing.T) {
	policy := goldenPolicy(t)
	for _, mode := range []pastor.Mode{"BAD", ""} {
		system, err := policy.System(publicRequest(mode))
		if err == nil || err.Error() != "invalid invocation mode: "+string(mode) || system != "" {
			t.Fatalf("mode %q: system = %q, error = %v", mode, system, err)
		}
	}
	cause := errors.New("catalog boom")
	failing, err := New(Config{}, stubCatalog{err: cause})
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []pastor.Mode{pastor.Direct, pastor.RequiredReply, pastor.Background, pastor.Silent, pastor.Analysis} {
		if _, err := failing.System(publicRequest(mode)); err != cause {
			t.Errorf("%s system error = %v, want the catalog error unchanged", mode, err)
		}
		if _, err := failing.Input(publicRequest(mode)); err != cause {
			t.Errorf("%s input error = %v, want the catalog error unchanged", mode, err)
		}
	}
}

func TestSystemLoadsResourcesInPolicyOrder(t *testing.T) {
	recording := &recordingCatalog{}
	policy, err := New(Config{NoReplyMarker: "quiet"}, recording)
	if err != nil {
		t.Fatal(err)
	}
	request := publicRequest(pastor.Background, api.DynamicSQL)
	request.Context.Private = true
	if _, err := policy.System(request); err != nil {
		t.Fatal(err)
	}
	if _, err := policy.Input(request); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"text system/database-policy-enabled.txt",
		"format system/participation-ambient.txt [quiet quiet]",
		"text persona/vaelen-system-prompt.txt",
		`format system/system-policy.txt [private whisper database ambient persona {"caller":{"canAdminister":false,"canModerate":false,"canPermanentlyBan":false,"capabilities":["DYNAMIC_SQL"],"isCreator":false,"nick":"alice"},"invocationMode":"AMBIENT","noReplyMarker":"quiet","requestKind":"TALK","room":"room","whisper":true}]`,
		"format input/router-contextualized-prompt.txt [Private Saturn whisper alice room hello]",
	}
	if strings.Join(recording.calls, "\n") != strings.Join(want, "\n") {
		t.Fatalf("catalog calls\n got: %s\nwant: %s", strings.Join(recording.calls, "\n"), strings.Join(want, "\n"))
	}
}

// recordingCatalog returns padded section names so trimming is observable.
type recordingCatalog struct{ calls []string }

func (c *recordingCatalog) Text(name string) (string, error) {
	c.calls = append(c.calls, "text "+name)
	switch {
	case strings.Contains(name, "database"):
		return "\n database \n", nil
	case strings.Contains(name, "persona"):
		return "\tpersona\n\n", nil
	}
	return name, nil
}

func (c *recordingCatalog) Formatted(name string, args ...any) (string, error) {
	values := make([]string, len(args))
	for index, arg := range args {
		values[index] = arg.(string)
	}
	c.calls = append(c.calls, "format "+name+" ["+strings.Join(values, " ")+"]")
	if strings.Contains(name, "participation") {
		return "ambient", nil
	}
	return name, nil
}

func TestNewCatalogLoadsResourcesFromDisk(t *testing.T) {
	working, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(working, "resources")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the package directory must not hold its own resources: %v", err)
	}
	resources := filepath.Join(working, "..", "..", "..", "resources", "agent")
	catalog, err := NewCatalog()
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, pattern := range []string{"system/*.txt", "input/*.txt", "persona/*.txt"} {
		matches, err := filepath.Glob(filepath.Join(resources, filepath.FromSlash(pattern)))
		if err != nil {
			t.Fatal(err)
		}
		for _, match := range matches {
			relative, err := filepath.Rel(resources, match)
			if err != nil {
				t.Fatal(err)
			}
			names = append(names, filepath.ToSlash(relative))
		}
	}
	sort.Strings(names)
	if len(names) < 10 {
		t.Fatalf("found only %d prompt resources below %s", len(names), resources)
	}
	for _, name := range names {
		want, err := os.ReadFile(filepath.Join(resources, filepath.FromSlash(name)))
		if err != nil {
			t.Fatal(err)
		}
		got, err := catalog.Text(name)
		if err != nil {
			t.Fatal(err)
		}
		if got != string(want) {
			t.Errorf("catalog text for %s is not the file on disk", name)
		}
	}
	if _, err := catalog.ToolDescription("room_users"); err != nil {
		t.Fatalf("tool copy was not loaded from disk: %v", err)
	}
}

func TestOpenResourceReportsMissingResourcesAsNil(t *testing.T) {
	for _, name := range []string{"system/no-such-resource.txt", "no-such-directory/file.txt"} {
		reader, err := OpenResource(name)
		if reader != nil || err != nil {
			t.Fatalf("missing resource %q: reader = %v, error = %v", name, reader, err)
		}
	}
	catalog, err := NewCatalog()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := catalog.Text("system/no-such-resource.txt"); err == nil || !strings.Contains(err.Error(), "Missing agent prompt resource: /agent/system/no-such-resource.txt") {
		t.Fatalf("missing resource error = %v", err)
	}
	if reader, err := OpenResource("system/bad\x00name.txt"); reader != nil || err == nil {
		t.Fatalf("unreadable resource name: reader = %v, error = %v", reader, err)
	}
}

func TestOpenResourcePrefersTheWorkingDirectory(t *testing.T) {
	directory := t.TempDir()
	local := filepath.Join(directory, "resources", "agent", "system")
	if err := os.MkdirAll(local, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(local, "room-vibe.txt"), []byte("working directory copy"), 0o644); err != nil {
		t.Fatal(err)
	}
	toolCopy := `{"only_in_working_directory":{"description":"local copy"}}`
	if err := os.WriteFile(filepath.Join(directory, "resources", "agent", "tool-copy.json"), []byte(toolCopy), 0o644); err != nil {
		t.Fatal(err)
	}
	fromRepository := readResource(t, "system/room-vibe.txt")
	t.Chdir(directory)
	catalog, err := NewCatalog()
	if err != nil {
		t.Fatal(err)
	}
	if description, err := catalog.ToolDescription("only_in_working_directory"); err != nil || description != "local copy" {
		t.Fatalf("catalog did not load the working directory's tool copy: %q, %v", description, err)
	}
	if got := readResource(t, "system/room-vibe.txt"); got != "working directory copy" {
		t.Fatalf("working directory resource = %q", got)
	}
	// A name the working directory lacks still resolves below the repository root.
	if got := readResource(t, "system/participation-direct.txt"); !strings.HasPrefix(got, "This is DIRECT") {
		t.Fatalf("repository fallback = %q", got)
	}
	if fromRepository == "working directory copy" || fromRepository == "" {
		t.Fatalf("repository resource = %q", fromRepository)
	}
}

func readResource(t *testing.T, name string) string {
	t.Helper()
	reader, err := OpenResource(name)
	if err != nil {
		t.Fatal(err)
	}
	if reader == nil {
		t.Fatalf("resource %s is missing", name)
	}
	defer reader.Close()
	contents, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	return string(contents)
}
