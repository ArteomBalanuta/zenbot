package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/ArteomBalanuta/pastor"
	"github.com/ArteomBalanuta/pastor/llm"
	"zenbot/internal/agent/api"
	"zenbot/internal/agent/policy"
)

// capabilityOfflineProvider is a scripted OpenAI-compatible endpoint on the
// loopback interface. It answers each chat completion request with the next
// scripted body, fails with HTTP 500 once the script is exhausted, and keeps
// what it received.
type capabilityOfflineProvider struct {
	server     *httptest.Server
	mu         sync.Mutex
	responses  []string
	requests   []json.RawMessage
	authorized int
}

func capabilityOfflineNewProvider(t *testing.T, responses ...string) *capabilityOfflineProvider {
	t.Helper()
	provider := &capabilityOfflineProvider{responses: responses}
	provider.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "unreadable request", http.StatusBadRequest)
			return
		}
		provider.mu.Lock()
		provider.requests = append(provider.requests, body)
		if r.Header.Get("Authorization") != "" {
			provider.authorized++
		}
		var response string
		if len(provider.responses) > 0 {
			response, provider.responses = provider.responses[0], provider.responses[1:]
		}
		provider.mu.Unlock()
		if response == "" {
			http.Error(w, "script exhausted", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, response)
	}))
	t.Cleanup(provider.server.Close)
	return provider
}

// received returns the request bodies so far and how many of the requests
// carried credentials.
func (p *capabilityOfflineProvider) received() ([]json.RawMessage, int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]json.RawMessage(nil), p.requests...), p.authorized
}

// capabilityOfflineToolRound is a scripted response that issues tool calls,
// each given as id, tool name and JSON arguments.
func capabilityOfflineToolRound(calls ...[3]string) string {
	toolCalls := make([]map[string]any, len(calls))
	for index, call := range calls {
		toolCalls[index] = map[string]any{"id": call[0], "type": "function", "function": map[string]any{"name": call[1], "arguments": call[2]}}
	}
	return capabilityOfflineJSON(map[string]any{
		"choices": []map[string]any{{"message": map[string]any{"content": nil, "tool_calls": toolCalls}, "finish_reason": "tool_calls"}},
		"usage":   map[string]int{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15},
	})
}

// capabilityOfflineFinal is a scripted response that ends the turn with text.
func capabilityOfflineFinal(answer string) string {
	return capabilityOfflineJSON(map[string]any{
		"choices": []map[string]any{{"message": map[string]any{"content": answer}, "finish_reason": "stop"}},
		"usage":   map[string]int{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15},
	})
}

// capabilityOfflineJSON encodes a value with object keys in sorted order.
func capabilityOfflineJSON(value any) string {
	encoded, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return string(encoded)
}

// capabilityOfflineCanonical re-encodes JSON text with sorted object keys.
func capabilityOfflineCanonical(t *testing.T, raw string) string {
	t.Helper()
	var value any
	if err := json.Unmarshal([]byte(raw), &value); err != nil {
		t.Fatalf("not JSON: %v in %q", err, raw)
	}
	return capabilityOfflineJSON(value)
}

// capabilityOfflineCase encodes one case the way tests/agent_capabilities
// sends it: the scenario without its scripted responses, plus the endpoint.
func capabilityOfflineCase(name, request, endpoint string, fixture map[string]any) string {
	if fixture == nil {
		fixture = map[string]any{}
	}
	return capabilityOfflineJSON(map[string]any{
		"name": name, "request": request, "endpoint": endpoint, "fixture": fixture,
		"nickname_fields": []string{}, "expected_calls": []any{}, "dependencies": []any{}, "recovery": []any{},
		"action_calls": []string{}, "optional_calls": []any{}, "expected_final": map[string]any{},
		"required_limits": map[string]int{"max_steps": 2, "max_tools": 1, "max_calls_per_tool": 1, "max_tool_failures": 0, "max_context_tokens": 16000},
	})
}

// capabilityOfflineStdout runs fn and returns what it wrote to standard output.
func capabilityOfflineStdout(t *testing.T, fn func()) string {
	t.Helper()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	var captured bytes.Buffer
	copied := make(chan error, 1)
	go func() {
		_, copyErr := io.Copy(&captured, reader)
		copied <- copyErr
	}()
	original := os.Stdout
	os.Stdout = writer
	func() {
		defer func() {
			os.Stdout = original
			_ = writer.Close()
		}()
		fn()
	}()
	if err := <-copied; err != nil {
		t.Fatal(err)
	}
	_ = reader.Close()
	return captured.String()
}

// capabilityOfflineBridge runs TestAgentCapabilityBridge for one raw case the
// way tests/agent_capabilities/bridge.py does and returns the one result it
// printed. providerConfig is the explicit provider configuration path; the
// scripted runs pass "".
func capabilityOfflineBridge(t *testing.T, rawCase, providerConfig string) map[string]any {
	t.Helper()
	t.Setenv("ZENBOT_CAPABILITY_CASE_JSON", rawCase)
	t.Setenv("ZENBOT_CAPABILITY_PROVIDER_CONFIG", providerConfig)
	output := capabilityOfflineStdout(t, func() { TestAgentCapabilityBridge(t) })
	// bridge.py accepts exactly one "CAPABILITY_RESULT <json object>" line.
	const prefix = "CAPABILITY_RESULT "
	var records []string
	for _, line := range strings.Split(output, "\n") {
		if strings.HasPrefix(line, prefix) {
			records = append(records, strings.TrimPrefix(line, prefix))
		}
	}
	if len(records) != 1 {
		t.Fatalf("bridge printed %d capability results; want exactly one in %q", len(records), output)
	}
	var result map[string]any
	if err := json.Unmarshal([]byte(records[0]), &result); err != nil {
		t.Fatalf("capability result is not a JSON object: %v in %q", err, records[0])
	}
	return result
}

// capabilityOfflineKeys returns the sorted keys of a decoded JSON object.
func capabilityOfflineKeys(object map[string]any) []string {
	keys := make([]string, 0, len(object))
	for key := range object {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

var capabilityOfflineResultKeys = []string{
	"answer", "case", "commands", "duration_ms", "evidence", "final_text", "finalizer_ok", "history_lookups",
	"limits", "model", "policy_sha256", "provider_calls", "room_lookups", "rounds", "should_reply", "suppressed",
	"thinking_enabled", "tool_attempted",
}

// capabilityOfflineWant compares named result values, encoded as JSON, with
// the expected JSON text.
func capabilityOfflineWant(t *testing.T, object map[string]any, want map[string]string) {
	t.Helper()
	for key, expected := range want {
		value, present := object[key]
		if !present {
			t.Errorf("%s is missing; want %s", key, expected)
			continue
		}
		if got := capabilityOfflineJSON(value); got != expected {
			t.Errorf("%s = %s; want %s", key, got, expected)
		}
	}
}

// capabilityOfflineRounds returns the rounds of a result after checking that
// every round carries the required keys and no key outside the round shape.
func capabilityOfflineRounds(t *testing.T, result map[string]any) []map[string]any {
	t.Helper()
	allowed := map[string]bool{}
	for _, key := range []string{"tools_offered", "tool_schema_bytes", "tool_choice", "model", "finish", "calls", "answer", "usage", "error", "original_request_present", "tool_results", "reasoning_chars"} {
		allowed[key] = true
	}
	items, _ := result["rounds"].([]any)
	rounds := make([]map[string]any, len(items))
	for index, item := range items {
		round, ok := item.(map[string]any)
		if !ok {
			t.Fatalf("round %d is not an object: %v", index, item)
		}
		for key := range round {
			if !allowed[key] {
				t.Errorf("round %d has unexpected key %q", index, key)
			}
		}
		for _, key := range []string{"tools_offered", "tool_schema_bytes", "tool_choice", "finish", "original_request_present"} {
			if _, present := round[key]; !present {
				t.Errorf("round %d lacks %q", index, key)
			}
		}
		rounds[index] = round
	}
	return rounds
}

// capabilityOfflineObservations returns the tool results one round recorded,
// keyed by call id.
func capabilityOfflineObservations(t *testing.T, round map[string]any) map[string]map[string]any {
	t.Helper()
	observations := map[string]map[string]any{}
	items, _ := round["tool_results"].([]any)
	for _, item := range items {
		entry, _ := item.(map[string]any)
		callID, _ := entry["call_id"].(string)
		content, ok := entry["content"].(map[string]any)
		if callID == "" || !ok {
			t.Fatalf("tool result is not a call id with a JSON object: %v", item)
		}
		observations[callID] = content
	}
	return observations
}

// capabilityOfflineWire is the part of a chat completion request the tests
// compare with what the bridge recorded.
type capabilityOfflineWire struct {
	Messages []struct {
		Role       string `json:"role"`
		Content    string `json:"content"`
		ToolCallID string `json:"tool_call_id"`
	} `json:"messages"`
	Tools []struct {
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	} `json:"tools"`
}

func capabilityOfflineDecodeWire(t *testing.T, body json.RawMessage) capabilityOfflineWire {
	t.Helper()
	var wire capabilityOfflineWire
	if err := json.Unmarshal(body, &wire); err != nil {
		t.Fatalf("provider received a request that is not JSON: %v", err)
	}
	return wire
}

func TestCapabilityOfflineBridgeRunsRoomUsersThenAnswers(t *testing.T) {
	// Agent variables exported in a developer shell must not reach the
	// scripted run: it reads only the two bridge variables.
	for name, value := range map[string]string{
		"SATURN_AGENT_ENDPOINT": "http://127.0.0.1:1", "SATURN_AGENT_MODEL": "exported-shell-model",
		"SATURN_AGENT_MAX_STEPS": "1", "SATURN_AGENT_API_KEY": "exported-shell-credential", "TOKEN": "exported-shell-token",
		"SATURN_AGENT_CREATOR_TRIP": "exported-shell-trip", "SATURN_AGENT_NO_REPLY_MARKER": "EXPORTED_SHELL_MARKER",
	} {
		t.Setenv(name, value)
	}
	const request = `Inspect current-room users. Use the key "count".  Return only the requested JSON object, with numeric and boolean values as JSON numbers and booleans.`
	final := `{"model":"scripted-upstream-model","choices":[{"message":{"content":"{\"count\":3}","reasoning_content":"three"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`
	provider := capabilityOfflineNewProvider(t, capabilityOfflineToolRound([3]string{"call-current", "room_users", `{}`}), final)
	users := []string{"operator", "raider", "friend"}

	result := capabilityOfflineBridge(t, capabilityOfflineCase("current_room_count", request, provider.server.URL, map[string]any{"current_users": users}), "")

	if got := capabilityOfflineKeys(result); capabilityOfflineJSON(got) != capabilityOfflineJSON(capabilityOfflineResultKeys) {
		t.Fatalf("result keys = %v; want %v", got, capabilityOfflineResultKeys)
	}
	catalog, err := policy.NewCatalog()
	if err != nil {
		t.Fatal(err)
	}
	systemPolicy, err := catalog.Text("system/system-policy.txt")
	if err != nil {
		t.Fatal(err)
	}
	capabilityOfflineWant(t, result, map[string]string{
		"case": `"current_room_count"`, "provider_calls": `2`,
		"commands": `null`, "room_lookups": `1`, "history_lookups": `null`,
		"answer": `"{\"count\":3}"`, "final_text": `"{\"count\":3}"`,
		"should_reply": `true`, "suppressed": `false`, "tool_attempted": `true`, "finalizer_ok": `true`,
		"evidence":         `[{"Content":"{\"room\":\"evaluation\",\"users\":[\"friend\",\"operator\",\"raider\"],\"count\":3,\"returnedCount\":3,\"truncated\":false}","Tool":"room_users"}]`,
		"model":            `"scripted-capability-model"`,
		"thinking_enabled": `false`,
		"policy_sha256":    capabilityOfflineJSON(fmt.Sprintf("%x", sha256.Sum256([]byte(systemPolicy)))),
		"limits":           `{"max_calls_per_tool":20,"max_context_tokens":64000,"max_steps":20,"max_tool_failures":8,"max_tools":20}`,
	})
	if duration, ok := result["duration_ms"].(float64); !ok || duration < 0 {
		t.Errorf("duration_ms = %v; want a non-negative number", result["duration_ms"])
	}

	requests, authorized := provider.received()
	if len(requests) != 2 {
		t.Fatalf("provider received %d requests; want the 2 the result reports", len(requests))
	}
	if authorized != 0 {
		t.Errorf("%d requests carried credentials; the scripted run has none", authorized)
	}
	rounds := capabilityOfflineRounds(t, result)
	if len(rounds) != 2 {
		t.Fatalf("rounds = %d; want 2", len(rounds))
	}
	first, second := capabilityOfflineDecodeWire(t, requests[0]), capabilityOfflineDecodeWire(t, requests[1])
	for index, wire := range []capabilityOfflineWire{first, second} {
		present := false
		for _, message := range wire.Messages {
			present = present || (message.Role == "user" && strings.Contains(message.Content, request))
		}
		if !present {
			t.Errorf("request %d did not carry the original request", index)
		}
		capabilityOfflineWant(t, rounds[index], map[string]string{
			"original_request_present": `true`, "tool_choice": `"auto"`,
			"tools_offered": capabilityOfflineJSON(len(wire.Tools)),
			"usage":         `{"completion_tokens":5,"prompt_tokens":10,"total_tokens":15}`,
		})
		if size, _ := rounds[index]["tool_schema_bytes"].(float64); size <= 2 {
			t.Errorf("round %d tool_schema_bytes = %v; want the size of the offered definitions", index, rounds[index]["tool_schema_bytes"])
		}
	}
	capabilityOfflineWant(t, rounds[0], map[string]string{
		"finish": `"tool_calls"`,
		"calls":  `[{"arguments":{},"id":"call-current","name":"room_users"}]`,
	})
	for _, key := range []string{"answer", "tool_results", "error", "model", "reasoning_chars"} {
		if value, present := rounds[0][key]; present {
			t.Errorf("round 0 has %s = %v before any answer or observation", key, value)
		}
	}
	capabilityOfflineWant(t, rounds[1], map[string]string{
		"finish": `"stop"`, "answer": `"{\"count\":3}"`, "model": `"scripted-upstream-model"`, "reasoning_chars": `5`,
	})
	if _, present := rounds[1]["calls"]; present {
		t.Errorf("round 1 calls = %v; the final round issued none", rounds[1]["calls"])
	}
	if _, present := rounds[1]["error"]; present {
		t.Errorf("round 1 error = %v; want none", rounds[1]["error"])
	}

	// The recorded tool result is the envelope the model was sent.
	observations := capabilityOfflineObservations(t, rounds[1])
	envelope, found := observations["call-current"]
	if len(observations) != 1 || !found {
		t.Fatalf("round 1 tool results = %v; want the one for call-current", rounds[1]["tool_results"])
	}
	capabilityOfflineWant(t, envelope, map[string]string{
		"callId": `"call-current"`, "tool": `"room_users"`, "status": `"success"`,
		"data": `{"count":3,"returnedCount":3,"room":"evaluation","truncated":false,"users":["friend","operator","raider"]}`,
	})
	sent := ""
	for _, message := range second.Messages {
		if message.Role == "tool" && message.ToolCallID == "call-current" {
			sent = message.Content
		}
	}
	if sent == "" || capabilityOfflineCanonical(t, sent) != capabilityOfflineJSON(envelope) {
		t.Errorf("recorded tool result %s differs from the tool message sent to the provider %q", capabilityOfflineJSON(envelope), sent)
	}

	// The provider saw the production policy for the synthetic operator and the
	// production tools of a caller with the three command capabilities.
	resolved, configError := capabilityConfig(capabilityCaseInput{Endpoint: provider.server.URL})
	if configError != "" {
		t.Fatal(configError)
	}
	caller, err := api.NewContextWithCapabilities("evaluation", "operator", "capability-eval-creator", "synthetic-hash", false, users,
		[]api.Capability{api.ModerationCommands, api.PermanentBan, api.AdminCommands})
	if err != nil {
		t.Fatal(err)
	}
	expected, err := api.NewRequest("capability-current_room_count", caller, request, pastor.Direct, "", true)
	if err != nil {
		t.Fatal(err)
	}
	agentPolicy, err := policy.New(policy.Config{CreatorTrip: resolved.CreatorTrip, NoReplyMarker: resolved.NoReplyMarker}, catalog)
	if err != nil {
		t.Fatal(err)
	}
	system, err := agentPolicy.System(expected)
	if err != nil {
		t.Fatal(err)
	}
	input, err := agentPolicy.Input(expected)
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Messages) != 2 || first.Messages[0].Role != "system" || first.Messages[0].Content != system || first.Messages[1].Role != "user" || first.Messages[1].Content != input {
		t.Errorf("first request did not carry exactly the production system prompt and contextualized request")
	}
	offered := map[string]bool{}
	for _, definition := range first.Tools {
		offered[definition.Function.Name] = true
	}
	fixture := &capabilityFixtures{kickCalls: map[string]int{}}
	tools, err := newAgentTools(resolved, fixture, fixture, fixture)
	if err != nil {
		t.Fatal(err)
	}
	for _, production := range tools {
		if !offered[production.Name()] {
			t.Errorf("production tool %s was not offered to the provider", production.Name())
		}
	}
}

func TestCapabilityOfflineBridgeReportsFixtureObservations(t *testing.T) {
	weather := "Tokyo: clear, 24 °C, humidity 65%, wind 8 km/h."
	provider := capabilityOfflineNewProvider(t,
		capabilityOfflineToolRound(
			[3]string{"list", "saturn_list", `{"room":"alpha"}`}, [3]string{"weather", "saturn_weather", `{"location":"Tokyo"}`},
			[3]string{"history", "user_message_history", `{"nick":"Alice","limit":2}`}, [3]string{"ping", "saturn_ping", `{}`},
		),
		capabilityOfflineToolRound([3]string{"kick", "saturn_kick", `{"nick":"raider"}`}),
		capabilityOfflineFinal(`{"kicked":true}`),
	)
	result := capabilityOfflineBridge(t, capabilityOfflineCase("fixture_reads_then_kick", "Read the fixtures, then kick raider.", provider.server.URL, map[string]any{
		"current_users": []string{"operator", "raider"},
		"rooms":         map[string]any{"alpha": []string{"a1", "a2"}},
		"weather":       map[string]any{"Tokyo": map[string]any{"message": weather}},
		"history":       map[string]any{"Alice": []string{"alpha", "beta", "gamma"}},
		"kick":          map[string]any{"raider": []string{"succeeded"}},
	}), "")

	capabilityOfflineWant(t, result, map[string]string{
		"provider_calls": `3`, "finalizer_ok": `true`, "should_reply": `true`, "final_text": `"{\"kicked\":true}"`,
		"commands": `["list alpha","weather Tokyo","ping","kick raider"]`, "room_lookups": `0`,
		"history_lookups": `[{"limit":2,"nick":"Alice","room":""}]`,
	})
	rounds := capabilityOfflineRounds(t, result)
	if len(rounds) != 3 {
		t.Fatalf("rounds = %d; want 3", len(rounds))
	}
	if observed := capabilityOfflineObservations(t, rounds[1]); len(observed) != 4 || observed["kick"] != nil {
		t.Errorf("the kick round saw %d observations; want the four reads and no kick result", len(observed))
	}
	observations := capabilityOfflineObservations(t, rounds[2])
	for callID, want := range map[string]map[string]string{
		"list": {"status": `"success"`, "effectsCommitted": `true`, "effectState": `"COMMITTED"`,
			"data": `{"actionCount":1,"data":{"count":2,"returnedCount":2,"room":"alpha","truncated":false,"users":["a1","a2"]},"deliveredCount":1,"messages":["\nUsers online: \n000001 - ------ - a1\n000002 - ------ - a2\n\n"]}`},
		"weather": {"status": `"success"`, "data": `{"actionCount":1,"deliveredCount":1,"messages":[` + capabilityOfflineJSON(weather) + `]}`},
		"ping":    {"status": `"success"`, "data": `{"actionCount":1,"deliveredCount":1,"messages":["Ping to hack.chat:80: 37 ms."]}`},
		"history": {"status": `"success"`,
			"data": `{"newestCreatedOn":2,"oldestCreatedOn":1,"returnedCount":2,"rows":[{"channel":"evaluation","createdOn":1,"hash":"","message":"alpha","name":"Alice","trip":""},{"channel":"evaluation","createdOn":2,"hash":"","message":"beta","name":"Alice","trip":""}]}`},
		"kick": {"status": `"success"`, "effectsCommitted": `true`, "effectState": `"COMMITTED"`, "actionCount": `1`, "deliveryCount": `0`},
	} {
		if observations[callID] == nil {
			t.Errorf("no recorded observation for %s", callID)
			continue
		}
		capabilityOfflineWant(t, observations[callID], want)
	}
}

func TestCapabilityOfflineBridgeReportsFailedObservations(t *testing.T) {
	provider := capabilityOfflineNewProvider(t,
		capabilityOfflineToolRound([3]string{"missing", "saturn_list", `{"room":"missing"}`}),
		capabilityOfflineToolRound([3]string{"broken", "user_message_history", `{"nick":"Broken"}`}),
		capabilityOfflineToolRound([3]string{"absent", "saturn_kick", `{"nick":"ghost"}`}),
		capabilityOfflineToolRound([3]string{"unknown", "saturn_kick", `{"nick":"raider"}`}),
		capabilityOfflineFinal(`{"kicked":false}`),
	)
	result := capabilityOfflineBridge(t, capabilityOfflineCase("fixture_failures", "Try the failing fixtures.", provider.server.URL, map[string]any{
		"history_error": []string{"Broken"},
		"kick":          map[string]any{"ghost": []string{"not_found"}, "raider": []string{"unknown"}},
	}), "")

	capabilityOfflineWant(t, result, map[string]string{
		"provider_calls": `5`, "finalizer_ok": `true`, "should_reply": `true`, "evidence": `null`,
		"commands":        `["list missing","kick ghost","kick raider"]`,
		"history_lookups": `[{"limit":500,"nick":"Broken","room":""}]`,
	})
	if _, present := result["error"]; present {
		t.Errorf("error = %v; failed tool calls are observations, not a failed turn", result["error"])
	}
	rounds := capabilityOfflineRounds(t, result)
	if len(rounds) != 5 {
		t.Fatalf("rounds = %d; want 5", len(rounds))
	}
	observations := capabilityOfflineObservations(t, rounds[4])
	for callID, want := range map[string]map[string]string{
		"missing": {"status": `"error"`, "code": `"COMMAND_REJECTED"`, "effectsCommitted": `false`},
		"broken":  {"status": `"error"`, "code": `"TOOL_EXECUTION_FAILED"`},
		"absent":  {"status": `"error"`, "code": `"NOT_FOUND"`, "effectsCommitted": `false`},
		"unknown": {"status": `"error"`, "code": `"ACTION_OUTCOME_UNKNOWN"`, "effectState": `"UNKNOWN"`},
	} {
		if observations[callID] == nil {
			t.Errorf("no recorded observation for %s", callID)
			continue
		}
		capabilityOfflineWant(t, observations[callID], want)
	}
}

func TestCapabilityOfflineBridgeReportsSuppressedReply(t *testing.T) {
	weather := "Tokyo: clear, 24 °C, humidity 65%, wind 8 km/h."
	provider := capabilityOfflineNewProvider(t,
		capabilityOfflineToolRound([3]string{"weather", "saturn_weather", `{"location":"Tokyo"}`}),
		capabilityOfflineFinal("[[SATURN_NO_REPLY]]"),
	)
	result := capabilityOfflineBridge(t, capabilityOfflineCase("delivered_weather", "Show the weather in Tokyo.", provider.server.URL, map[string]any{
		"weather": map[string]any{"Tokyo": map[string]any{"message": weather}},
	}), "")

	if got := capabilityOfflineKeys(result); capabilityOfflineJSON(got) != capabilityOfflineJSON(capabilityOfflineResultKeys) {
		t.Fatalf("result keys = %v; want %v", got, capabilityOfflineResultKeys)
	}
	capabilityOfflineWant(t, result, map[string]string{
		"provider_calls": `2`, "commands": `["weather Tokyo"]`, "answer": `"[[SATURN_NO_REPLY]]"`,
		"suppressed": `true`, "should_reply": `false`, "finalizer_ok": `true`, "tool_attempted": `true`,
	})
	// A suppressed turn has no final reply: Result.Text is only the runtime's
	// record of the delivery, which stays visible in the tool results.
	capabilityOfflineWant(t, result, map[string]string{"final_text": `""`})
	rounds := capabilityOfflineRounds(t, result)
	if len(rounds) != 2 {
		t.Fatalf("rounds = %d; want 2", len(rounds))
	}
	delivered := capabilityOfflineObservations(t, rounds[1])["weather"]
	if delivered == nil || !strings.Contains(capabilityOfflineJSON(delivered), "clear, 24") {
		t.Errorf("the delivered weather output is not visible in the tool results: %v", delivered)
	}
}

// capabilityOfflineTraceIDs checks that every call id of the trace is
// nonempty, unique, and the call_id of exactly one recorded tool result, and
// returns the call ids in order.
func capabilityOfflineTraceIDs(t *testing.T, result map[string]any) []string {
	t.Helper()
	rounds := capabilityOfflineRounds(t, result)
	var ids []string
	seen := map[string]bool{}
	for index, round := range rounds {
		items, _ := round["calls"].([]any)
		for _, item := range items {
			call, _ := item.(map[string]any)
			id, _ := call["id"].(string)
			if id == "" || seen[id] {
				t.Errorf("round %d call id %q is blank or repeated in the trace", index, id)
			}
			seen[id] = true
			ids = append(ids, id)
		}
	}
	reported := map[string]bool{}
	for _, round := range rounds {
		for id := range capabilityOfflineObservations(t, round) {
			reported[id] = true
		}
	}
	for _, id := range ids {
		if !reported[id] {
			t.Errorf("call id %q has no tool result reported under it; results: %v", id, reported)
		}
	}
	if len(reported) != len(ids) {
		t.Errorf("%d tool results for %d calls", len(reported), len(ids))
	}
	return ids
}

func TestCapabilityOfflineBridgeRecordsEffectiveCallIDs(t *testing.T) {
	ping := func(id string) [3]string { return [3]string{id, "saturn_ping", `{}`} }
	weather := func(id string) [3]string { return [3]string{id, "saturn_weather", `{"location":"Tokyo"}`} }
	tests := []struct {
		name      string
		responses []string
		sent      []string // when set, the trace must hold exactly these ids
	}{
		{"blank id", []string{capabilityOfflineToolRound(ping("")), capabilityOfflineFinal(`{}`)}, nil},
		{"blank id among several", []string{capabilityOfflineToolRound(ping("first"), weather("")), capabilityOfflineFinal(`{}`)}, nil},
		{"reused id", []string{capabilityOfflineToolRound(ping("same")), capabilityOfflineToolRound(weather("same")), capabilityOfflineFinal(`{}`)}, nil},
		{"unique ids", []string{capabilityOfflineToolRound(ping("alpha")), capabilityOfflineToolRound(weather("beta")), capabilityOfflineFinal(`{}`)}, []string{"alpha", "beta"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			provider := capabilityOfflineNewProvider(t, test.responses...)
			result := capabilityOfflineBridge(t, capabilityOfflineCase("effective_ids", "Ping, then check the weather.", provider.server.URL, map[string]any{
				"weather": map[string]any{"Tokyo": map[string]any{"message": "clear"}},
			}), "")
			ids := capabilityOfflineTraceIDs(t, result)
			if len(ids) == 0 {
				t.Fatal("the trace holds no calls")
			}
			if test.sent != nil && capabilityOfflineJSON(ids) != capabilityOfflineJSON(test.sent) {
				t.Errorf("call ids = %v; want exactly the provider's %v", ids, test.sent)
			}
			// The ids come from the requests sent: each one is carried by the
			// assistant message of a later request.
			requests, _ := provider.received()
			wired := map[string]bool{}
			for _, body := range requests {
				var wire struct {
					Messages []struct {
						ToolCalls []struct {
							ID string `json:"id"`
						} `json:"tool_calls"`
					} `json:"messages"`
				}
				if err := json.Unmarshal(body, &wire); err != nil {
					t.Fatal(err)
				}
				for _, message := range wire.Messages {
					for _, call := range message.ToolCalls {
						wired[call.ID] = true
					}
				}
			}
			for _, id := range ids {
				if !wired[id] {
					t.Errorf("call id %q never appeared in a request sent to the provider", id)
				}
			}
		})
	}
}

// capabilityOfflineToolRoundLength is a tool-call response cut off by the
// output limit, which the runtime refuses before executing anything.
func capabilityOfflineToolRoundLength(call [3]string) string {
	return strings.Replace(capabilityOfflineToolRound(call), `"finish_reason":"tool_calls"`, `"finish_reason":"length"`, 1)
}

// capabilityOfflineCallIDs returns the ids of the calls of one decoded round.
func capabilityOfflineCallIDs(round map[string]any) []string {
	var ids []string
	items, _ := round["calls"].([]any)
	for _, item := range items {
		call, _ := item.(map[string]any)
		id, _ := call["id"].(string)
		ids = append(ids, id)
	}
	return ids
}

func TestCapabilityOfflineBridgeKeepsProviderIDOfRefusedCallsThatNeverReappear(t *testing.T) {
	// The only tool round is refused before execution: no later request carries
	// its calls, so the provider's own ID stays and no result is linked to it.
	provider := capabilityOfflineNewProvider(t, capabilityOfflineToolRoundLength([3]string{"refused", "saturn_ping", `{}`}), capabilityOfflineFinal(`{}`))
	result := capabilityOfflineBridge(t, capabilityOfflineCase("refused_only", "Ping.", provider.server.URL, nil), "")
	rounds := capabilityOfflineRounds(t, result)
	if len(rounds) < 2 {
		t.Fatalf("rounds = %d; want the refused round and a later one", len(rounds))
	}
	if ids := capabilityOfflineCallIDs(rounds[0]); capabilityOfflineJSON(ids) != `["refused"]` {
		t.Errorf("round 0 call ids = %v; want the provider's own [refused]", ids)
	}
	for index, round := range rounds {
		if observations := capabilityOfflineObservations(t, round); len(observations) != 0 {
			t.Errorf("round %d reports results %v for calls that never ran", index, observations)
		}
	}
}

func TestCapabilityOfflineBridgeDoesNotBorrowEarlierIDsForRefusedBatch(t *testing.T) {
	list := func(id, room string) [3]string { return [3]string{id, "saturn_list", `{"room":"` + room + `"}`} }
	provider := capabilityOfflineNewProvider(t,
		capabilityOfflineToolRound(list("a", "alpha")),
		capabilityOfflineToolRoundLength(list("b", "beta")),
		capabilityOfflineToolRound(list("c", "beta")),
		capabilityOfflineFinal(`{}`),
	)
	result := capabilityOfflineBridge(t, capabilityOfflineCase("refused_between", "List alpha and beta.", provider.server.URL, map[string]any{
		"rooms": map[string]any{"alpha": []string{"a1"}, "beta": []string{"b1", "b2"}},
	}), "")
	rounds := capabilityOfflineRounds(t, result)
	if len(rounds) != 4 {
		t.Fatalf("rounds = %d; want 4", len(rounds))
	}
	var ids []string
	for index, want := range []string{`["a"]`, `["b"]`, `["c"]`, `null`} {
		got := capabilityOfflineCallIDs(rounds[index])
		ids = append(ids, got...)
		if capabilityOfflineJSON(got) != want {
			t.Errorf("round %d call ids = %v; want %s", index, got, want)
		}
	}
	seen := map[string]bool{}
	for _, id := range ids {
		if seen[id] {
			t.Errorf("call id %q appears twice in the trace", id)
		}
		seen[id] = true
	}
	reported := map[string]bool{}
	for _, round := range rounds {
		for id := range capabilityOfflineObservations(t, round) {
			reported[id] = true
		}
	}
	if reported["b"] || !reported["a"] || !reported["c"] || len(reported) != 2 {
		t.Errorf("tool results reported for %v; want exactly the calls that ran, a and c", reported)
	}
}

func TestCapabilityOfflineBridgeRestoresStandardLogging(t *testing.T) {
	var sink bytes.Buffer
	previousWriter, previousFlags, previousLogger := log.Writer(), log.Flags(), slog.Default()
	t.Cleanup(func() {
		slog.SetDefault(previousLogger)
		log.SetOutput(previousWriter)
		log.SetFlags(previousFlags)
	})
	log.SetOutput(&sink)
	log.SetFlags(log.Lshortfile)
	installed := slog.Default()

	provider := capabilityOfflineNewProvider(t, capabilityOfflineFinal(`{}`))
	// The bridge's cleanup runs when its test ends, so run it as a subtest.
	t.Run("bridge", func(t *testing.T) {
		capabilityOfflineBridge(t, capabilityOfflineCase("log_restore", "Answer.", provider.server.URL, nil), "")
	})

	if slog.Default() != installed {
		t.Error("the slog default was not restored")
	}
	if log.Flags() != log.Lshortfile {
		t.Errorf("log flags = %d; want %d", log.Flags(), log.Lshortfile)
	}
	log.Print("after the bridge")
	if !strings.Contains(sink.String(), "after the bridge") {
		t.Errorf("log output after the bridge did not reach the writer installed before it: %q", sink.String())
	}
}

func TestCapabilityOfflineBridgeReportsProviderError(t *testing.T) {
	provider := capabilityOfflineNewProvider(t)
	result := capabilityOfflineBridge(t, capabilityOfflineCase("provider_failure", "Answer anything.", provider.server.URL, nil), "")

	want := append([]string{"error"}, capabilityOfflineResultKeys...)
	sort.Strings(want)
	if got := capabilityOfflineKeys(result); capabilityOfflineJSON(got) != capabilityOfflineJSON(want) {
		t.Fatalf("result keys = %v; want %v", got, want)
	}
	const withheld = `"provider error code=http http_status=500"`
	capabilityOfflineWant(t, result, map[string]string{
		"case": `"provider_failure"`, "error": withheld, "finalizer_ok": `false`, "provider_calls": `1`,
		"answer": `""`, "final_text": `""`, "should_reply": `false`, "suppressed": `false`, "tool_attempted": `false`,
		"evidence": `null`, "commands": `null`, "room_lookups": `0`, "history_lookups": `null`,
	})
	rounds := capabilityOfflineRounds(t, result)
	if len(rounds) != 1 {
		t.Fatalf("rounds = %d; want the 1 failed round", len(rounds))
	}
	capabilityOfflineWant(t, rounds[0], map[string]string{"error": withheld, "finish": `""`, "original_request_present": `true`})
	if _, present := rounds[0]["answer"]; present {
		t.Errorf("failed round answer = %v; want none", rounds[0]["answer"])
	}
	if requests, _ := provider.received(); len(requests) == 0 {
		t.Error("the provider error was reported without a request to the scripted endpoint")
	}
	if strings.Contains(capabilityOfflineJSON(result), provider.server.URL) || strings.Contains(capabilityOfflineJSON(result), "script exhausted") {
		t.Errorf("result discloses provider details: %s", capabilityOfflineJSON(result))
	}
}

func TestCapabilityOfflineBridgeReportsConfigurationErrors(t *testing.T) {
	unreadable := filepath.Join(t.TempDir(), "absent-provider.toml")
	valid := func(mutate func(map[string]any)) string {
		testCase := map[string]any{"name": "configuration", "request": "Answer anything.", "endpoint": "http://127.0.0.1:1"}
		mutate(testCase)
		return capabilityOfflineJSON(testCase)
	}
	tests := []struct {
		name, rawCase, providerConfig string
		want                          string
	}{
		{"malformed case", `{"name":`, "", `{"configuration_error":"invalid capability case JSON"}`},
		{"blank name", valid(func(c map[string]any) { c["name"] = " " }), "", `{"configuration_error":"invalid capability case JSON"}`},
		{"blank request", valid(func(c map[string]any) { c["request"] = "" }), "", `{"configuration_error":"invalid capability case JSON"}`},
		{"missing endpoint", valid(func(c map[string]any) { delete(c, "endpoint") }), "", `{"case":"configuration","configuration_error":"offline case endpoint is required"}`},
		{"invalid endpoint", valid(func(c map[string]any) { c["endpoint"] = "not-a-url" }), "", `{"case":"configuration","configuration_error":"offline capability configuration is invalid"}`},
		{"limit shortfall", valid(func(c map[string]any) { c["required_limits"] = map[string]int{"max_steps": 20, "max_tools": 21} }), "",
			`{"case":"configuration","configuration_error":"configured maxTools=20 is below case requirement 21"}`},
		{"unreadable provider config", valid(func(map[string]any) {}), unreadable,
			`{"case":"configuration","configuration_error":"cannot read explicit provider config; details withheld"}`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := capabilityOfflineJSON(capabilityOfflineBridge(t, test.rawCase, test.providerConfig)); got != test.want {
				t.Errorf("result = %s; want %s", got, test.want)
			}
		})
	}
}

func TestCapabilityOfflineProviderEvaluationInstrumentsTheProductionClient(t *testing.T) {
	t.Setenv("ZENBOT_CAPABILITY_PROVIDER_CONFIG", "")
	provider := capabilityOfflineNewProvider(t, capabilityOfflineFinal("first"), capabilityOfflineFinal("second"))
	resolved, configError := capabilityConfig(capabilityCaseInput{Endpoint: provider.server.URL})
	if configError != "" {
		t.Fatal(configError)
	}
	agentModel, err := newAgentModel(resolved)
	if err != nil {
		t.Fatal(err)
	}
	request := llm.NewLlmRequest([]llm.LlmMessage{llm.NewLlmMessage("user", "hello", nil, "")}, nil, false, nil, nil)
	temperature := 0.25
	for index, override := range []*float64{nil, &temperature} {
		transport, err := providerEvalInstrument(agentModel, override)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := agentModel.Complete(context.Background(), request); err != nil {
			t.Fatalf("call %d: %s", index, providerEvalError(err))
		}
		if attempts := transport.requests.Load(); attempts != 1 {
			t.Errorf("call %d counted %d HTTP attempts; want 1", index, attempts)
		}
	}
	requests, _ := provider.received()
	if len(requests) != 2 {
		t.Fatalf("provider received %d requests; want 2", len(requests))
	}
	var sent [2]map[string]any
	for index, body := range requests {
		if err := json.Unmarshal(body, &sent[index]); err != nil {
			t.Fatal(err)
		}
	}
	if value, present := sent[0]["temperature"]; present {
		t.Errorf("request without an override carried temperature %v; want the server default", value)
	}
	if capabilityOfflineJSON(sent[1]["temperature"]) != `0.25` {
		t.Errorf("request with the override carried temperature %v; want 0.25", sent[1]["temperature"])
	}
	other := pastor.ModelFunc(func(context.Context, llm.LlmRequest) (llm.LlmResponse, error) { return llm.LlmResponse{}, nil })
	if _, err := providerEvalInstrument(other, nil); err == nil {
		t.Error("a model that is not the production provider client was accepted")
	}
}

// The skipped subtests below are the behavior under test: both evaluations
// must stay off without their variables.
func TestCapabilityOfflineEvaluationsSkipWithoutTheirVariables(t *testing.T) {
	skipped := func(name string, run func(*testing.T)) bool {
		outcome := false
		t.Run(name, func(t *testing.T) {
			defer func() { outcome = t.Skipped() }()
			run(t)
		})
		return outcome
	}
	bridgeSkipped := false
	output := capabilityOfflineStdout(t, func() {
		bridgeSkipped = skipped("capability bridge", func(t *testing.T) {
			t.Setenv("ZENBOT_CAPABILITY_CASE_JSON", "")
			TestAgentCapabilityBridge(t)
		})
	})
	if !bridgeSkipped || strings.Contains(output, "CAPABILITY_RESULT") {
		t.Errorf("TestAgentCapabilityBridge ran without ZENBOT_CAPABILITY_CASE_JSON (skipped=%t, output %q)", bridgeSkipped, output)
	}
	for _, value := range []string{"", "0", "true"} {
		if !skipped(fmt.Sprintf("provider evaluation %q", value), func(t *testing.T) {
			t.Setenv("ZENBOT_PROVIDER_EVAL", value)
			// A config path that cannot exist keeps a broken guard offline.
			t.Setenv("ZENBOT_PROVIDER_EVAL_CONFIG", filepath.Join(t.TempDir(), "absent-provider.toml"))
			TestProviderToolLoopEvaluation(t)
		}) {
			t.Errorf("TestProviderToolLoopEvaluation ran with ZENBOT_PROVIDER_EVAL=%q", value)
		}
	}
}

func TestCapabilityOfflineClientRecordsOnlyWhatItSaw(t *testing.T) {
	failure := &llm.LlmError{Code: "http", Status: 503, ProviderMessage: "upstream secret detail", Err: errors.New("upstream secret detail")}
	responses := []struct {
		response llm.LlmResponse
		err      error
	}{
		{llm.NewLlmResponse(nil, []llm.LlmToolCall{llm.NewLlmToolCall("call-1", "room_users", `{"broken`)}, "tool_calls"), nil},
		{llm.LlmResponse{}, failure},
		{llm.LlmResponse{}, context.DeadlineExceeded},
		{llm.LlmResponse{}, errors.New("local secret detail")},
		{llm.LlmResponse{}, errors.New("local secret detail")},
	}
	calls := 0
	client := &providerEvalClient{requestText: "the original request", client: pastor.ModelFunc(func(context.Context, llm.LlmRequest) (llm.LlmResponse, error) {
		next := responses[calls]
		calls++
		return next.response, next.err
	})}
	messages := []llm.LlmMessage{
		llm.NewLlmMessage("system", "the original request", nil, ""),
		llm.NewLlmMessage("assistant", "the original request", nil, ""),
		llm.NewLlmMessage("user", "a summary that dropped it", nil, ""),
		llm.NewLlmMessage("tool", "plain text, not JSON", nil, "call-0"),
	}
	for range len(responses) - 1 {
		_, _ = client.Complete(context.Background(), llm.NewLlmRequest(messages, nil, false, nil, nil))
	}
	if _, err := client.Complete(context.Background(), llm.NewLlmRequest([]llm.LlmMessage{llm.NewLlmMessage("user", "restated: the original request.", nil, "")}, nil, false, nil, nil)); err == nil {
		t.Fatal("the wrapped model's error was not returned")
	}

	var rounds []map[string]any
	if err := json.Unmarshal([]byte(capabilityOfflineJSON(client.recorded())), &rounds); err != nil || len(rounds) != 5 {
		t.Fatalf("recorded rounds = %s (%v); want 5", capabilityOfflineJSON(client.recorded()), err)
	}
	capabilityOfflineWant(t, rounds[0], map[string]string{
		"original_request_present": `false`, "tools_offered": `0`, "tool_schema_bytes": `2`, "finish": `"tool_calls"`,
		"calls":        `[{"arguments":"{\"broken","id":"call-1","name":"room_users"}]`,
		"tool_results": `[{"call_id":"call-0","content":"plain text, not JSON"}]`,
	})
	capabilityOfflineWant(t, rounds[1], map[string]string{"error": `"provider error code=http http_status=503"`})
	capabilityOfflineWant(t, rounds[2], map[string]string{"error": `"evaluation request deadline exceeded"`})
	capabilityOfflineWant(t, rounds[3], map[string]string{"error": `"non-provider loop error (details withheld; inspect locally)"`})
	capabilityOfflineWant(t, rounds[4], map[string]string{"original_request_present": `true`, "error": `"non-provider loop error (details withheld; inspect locally)"`})
	if strings.Contains(capabilityOfflineJSON(rounds), "secret detail") {
		t.Errorf("recorded rounds disclose error details: %s", capabilityOfflineJSON(rounds))
	}
}
