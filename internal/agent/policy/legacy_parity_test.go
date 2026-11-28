package policy

import (
	"context"
	"reflect"
	"testing"

	"github.com/ArteomBalanuta/pastor"

	"zenbot/internal/agent/assemble"
	"zenbot/internal/agent/prompt"
	"zenbot/internal/agent/runtime"
)

// This file pins the golden files to the assembler they were taken from. It
// goes away together with internal/agent/assemble; the golden files stay.

// legacyInvocation is the assembler's invocation for the same request, using
// the identity mapping room=Scope, nick=Actor, trip=Identity,
// hash=SecondaryIdentity, whisper=Private, moderation target=RestrictedTarget.
func legacyInvocation(request pastor.Request) runtime.Invocation {
	var capabilities []runtime.Capability
	for _, capability := range request.Context.Capabilities {
		capabilities = append(capabilities, runtime.Capability(capability))
	}
	caller := request.Context
	legacy := runtime.NewContextWithCapabilities(caller.Scope, caller.Actor, caller.Identity, caller.SecondaryIdentity, caller.Private, caller.Participants, capabilities, caller.RestrictedTarget)
	return runtime.NewInvocation(request.ID, legacy, request.Prompt, runtime.Mode(request.Mode), request.CurrentMessage, request.Explicit)
}

func legacyAssembler(t *testing.T) (*assemble.SystemPrompt, *assemble.Assembler) {
	t.Helper()
	catalog, err := prompt.NewCatalog(nil)
	if err != nil {
		t.Fatal(err)
	}
	config := assemble.Config{CreatorTrip: goldenCreatorTrip, NoReplyMarker: goldenMarker}
	system, err := assemble.NewSystemPrompt(config, catalog)
	if err != nil {
		t.Fatal(err)
	}
	assembler, err := assemble.New(config, catalog)
	if err != nil {
		t.Fatal(err)
	}
	return system, assembler
}

func TestGoldenFilesEqualLegacyAssemblerOutput(t *testing.T) {
	systemPrompt, assembler := legacyAssembler(t)
	cases := goldenCases()
	if len(cases) != 30 {
		t.Fatalf("case table has %d cases, want 30", len(cases))
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			invocation := legacyInvocation(tc.request)
			rendered, err := systemPrompt.Render(invocation, invocation.RequestID(), "", assemble.Talk, assemble.ToolEvidence{}, "CANDIDATE")
			if err != nil {
				t.Fatal(err)
			}
			prepared, err := assembler.Assemble(context.Background(), invocation, nil, "", nil, assemble.Talk)
			if err != nil {
				t.Fatal(err)
			}
			messages := prepared.Messages()
			if len(messages) != 2 || messages[0].Role() != "system" || messages[1].Role() != "user" {
				t.Fatalf("legacy request is not one system and one user message: %#v", messages)
			}
			goldenSystem := readGolden(t, tc.name, "system")
			if rendered != goldenSystem {
				t.Errorf("legacy system prompt differs from %s\nlegacy: %q\ngolden: %q", goldenPath(tc.name, "system"), rendered, goldenSystem)
			}
			if messages[0].Content() != goldenSystem {
				t.Errorf("legacy assembled system message differs from %s", goldenPath(tc.name, "system"))
			}
			goldenInput := readGolden(t, tc.name, "input")
			if messages[1].Content() != goldenInput {
				t.Errorf("legacy user message differs from %s\nlegacy: %q\ngolden: %q", goldenPath(tc.name, "input"), messages[1].Content(), goldenInput)
			}
			if prepared.ContextualizedPrompt() != goldenInput {
				t.Errorf("legacy contextualized prompt differs from %s", goldenPath(tc.name, "input"))
			}
		})
	}
}

// The assembler never filtered by visibility: whisper requests reached it
// without tools. Parity is therefore stated for the public room.
func TestAllowToolEqualsLegacyAssemblerFilterInPublicRooms(t *testing.T) {
	_, assembler := legacyAssembler(t)
	policy := goldenPolicy(t)
	names := []string{"run_command", "room_users", "user_message_history", "database_sql", "saturn_dbzstr", "saturn_mute", "saturn_kick", "saturn_captcha"}
	definitions := make([]any, len(names))
	for index, name := range names {
		definitions[index] = map[string]any{"type": "function", "function": map[string]any{"name": name}}
	}
	for _, tc := range goldenCases() {
		if tc.request.Context.Private {
			continue
		}
		prepared, err := assembler.Assemble(context.Background(), legacyInvocation(tc.request), nil, "", definitions, assemble.Talk)
		if err != nil {
			t.Fatal(err)
		}
		legacy := []string{}
		for _, definition := range prepared.Tools() {
			legacy = append(legacy, definition.(map[string]any)["function"].(map[string]any)["name"].(string))
		}
		allowed := []string{}
		for _, name := range names {
			if policy.AllowTool(tc.request, name) {
				allowed = append(allowed, name)
			}
		}
		if !reflect.DeepEqual(allowed, legacy) {
			t.Errorf("%s: policy offers %v, legacy assembler offered %v", tc.name, allowed, legacy)
		}
	}
}
