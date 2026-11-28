package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

var updateFirstRequest = flag.Bool("update-first-request", false, "rewrite the first model request golden files")

// firstRequestCase describes one caller and mode whose first model request is pinned.
type firstRequestCase struct {
	Name, Mode, Nick, Trip, ModerationTarget string
	Whisper, SQLEnabled                      bool
	Capabilities                             []string
}

type firstRequestMessage struct{ Role, Content string }

// firstRequest is the model-visible first request: messages and offered tools.
type firstRequest struct {
	Messages []firstRequestMessage
	Tools    []json.RawMessage // json.Marshal of each offered definition
}

const (
	firstRequestRoom        = "programming"
	firstRequestBotNick     = "zenbot"
	firstRequestCreatorTrip = "CrEaToR"
	firstRequestNoReply     = "[[SATURN_NO_REPLY]]"
	firstRequestPrompt      = "who is around and what did bob say?"
	firstRequestCurrent     = "@zenbot who is around and what did bob say?"
)

var firstRequestRoomUsers = []string{"alice", "bob", "carol", "dave"}

var firstRequestAllCapabilities = []string{"DYNAMIC_SQL", "MODERATION_COMMANDS", "PERMANENT_BAN", "ADMIN_COMMANDS"}

var firstRequestCases = []firstRequestCase{
	{Name: "direct-creator", Mode: "DIRECT", Nick: "carol", Trip: firstRequestCreatorTrip, SQLEnabled: true, Capabilities: firstRequestAllCapabilities},
	{Name: "direct-user", Mode: "DIRECT", Nick: "alice", Trip: "UsEr01"},
	{Name: "mention-moderator", Mode: "MENTION", Nick: "dave", Trip: "ModTrp", Capabilities: []string{"MODERATION_COMMANDS"}},
	{Name: "ambient-user", Mode: "AMBIENT", Nick: "alice", Trip: "UsEr01"},
	{Name: "moderation-review", Mode: "MODERATION", Nick: firstRequestBotNick, Trip: "BotTrp", ModerationTarget: "bob", Capabilities: []string{"MODERATION_COMMANDS"}},
	{Name: "vibe-user", Mode: "VIBE", Nick: "alice", Trip: "UsEr01"},
	{Name: "whisper-moderator", Mode: "DIRECT", Nick: "dave", Trip: "ModTrp", Whisper: true, Capabilities: []string{"MODERATION_COMMANDS"}},
}

var firstRequestAgeMinutes = regexp.MustCompile(`"ageMinutes":[0-9]+`)

// firstRequestNormalize replaces the clock-dependent ageMinutes value, the only
// normalization the comparison performs.
func firstRequestNormalize(s string) string {
	return firstRequestAgeMinutes.ReplaceAllString(s, `"ageMinutes":0`)
}

func firstRequestGoldenPath(name string) string {
	return filepath.Join("testdata", "first_request", name+".json")
}

func TestFirstRequestGolden(t *testing.T) {
	for _, c := range firstRequestCases {
		t.Run(c.Name, func(t *testing.T) {
			got := captureFirstRequest(t, c)
			path := firstRequestGoldenPath(c.Name)
			if *updateFirstRequest {
				stored := firstRequest{Messages: append([]firstRequestMessage(nil), got.Messages...), Tools: append([]json.RawMessage(nil), got.Tools...)}
				for i := range stored.Messages {
					stored.Messages[i].Content = firstRequestNormalize(stored.Messages[i].Content)
				}
				for i := range stored.Tools {
					stored.Tools[i] = json.RawMessage(firstRequestNormalize(string(stored.Tools[i])))
				}
				encoded, err := json.MarshalIndent(stored, "", "  ")
				if err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, append(encoded, '\n'), 0o644); err != nil {
					t.Fatal(err)
				}
				return
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("case %s: read golden: %v", c.Name, err)
			}
			var want firstRequest
			if err := json.Unmarshal(raw, &want); err != nil {
				t.Fatalf("case %s: decode golden: %v", c.Name, err)
			}
			firstRequestCompare(t, c.Name, want, got)
		})
	}
}

func firstRequestCompare(t *testing.T, name string, want, got firstRequest) {
	t.Helper()
	if len(want.Messages) != len(got.Messages) {
		t.Errorf("case %s: message count = %d, want %d", name, len(got.Messages), len(want.Messages))
	}
	for i := 0; i < len(want.Messages) && i < len(got.Messages); i++ {
		w, g := want.Messages[i], got.Messages[i]
		if w.Role != g.Role {
			t.Errorf("case %s: message %d role = %q, want %q", name, i, g.Role, w.Role)
		}
		if wc, gc := firstRequestNormalize(w.Content), firstRequestNormalize(g.Content); wc != gc {
			t.Errorf("case %s: message %d (%s) content differs\n got: %q\nwant: %q", name, i, g.Role, gc, wc)
		}
	}
	if len(want.Tools) != len(got.Tools) {
		t.Errorf("case %s: tool count = %d, want %d", name, len(got.Tools), len(want.Tools))
	}
	for i := 0; i < len(want.Tools) && i < len(got.Tools); i++ {
		// The golden file is indented for review; json.Compact only drops the
		// insignificant whitespace outside strings.
		var compact bytes.Buffer
		if err := json.Compact(&compact, want.Tools[i]); err != nil {
			t.Fatalf("case %s: golden tool %d is not valid JSON: %v", name, i, err)
		}
		if w, g := firstRequestNormalize(compact.String()), firstRequestNormalize(string(got.Tools[i])); w != g {
			t.Errorf("case %s: tool %d differs\n got: %s\nwant: %s", name, i, g, w)
		}
	}
}
