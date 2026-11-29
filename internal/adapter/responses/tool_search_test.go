package responses

import (
	"encoding/json"
	"strings"
	"testing"
)

// CommandCode's Responses validator accepts persisted tool_search_call
// history only as execution:"server" paired with one tool_search_output.
// Codex persists client-executed calls (Codex runs the search locally), and
// every later replay of the thread is rejected whole ("tool_search_call must
// be a server call paired with one output"). The passthrough route must
// sanitize those private history items: drop client-executed calls (and any
// tool_search output left unpaired by the drops) while keeping the rest of
// the input byte-exact — the host-translator policy for unmapped item types.

const toolSearchBody = `{"model":"client-model","instructions":"be nice","input":[` +
	`{"type":"message","role":"user","content":[{"type":"input_text","text":"q"}]},` +
	`{"type":"tool_search_call","call_id":"ts1","status":"completed","execution":"client","arguments":{"query":"docs"}},` +
	`{"type":"tool_search_output","call_id":"ts1","status":"completed","execution":"client","tools":[{"type":"namespace","name":"mcp__x__"}]},` +
	`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"a"}]}` +
	`],"tools":[{"type":"function","name":"f","parameters":{"type":"object"}}]}`

func TestPassthroughDropsClientToolSearchItems(t *testing.T) {
	out, eErr := BuildRequest("up-model", "openai-response", []byte(toolSearchBody), nil)
	if eErr != nil {
		t.Fatalf("unexpected error: %v", eErr)
	}
	m := decodeReq(t, out)
	if m["model"] != "up-model" {
		t.Fatalf("model not rewritten: %v", m["model"])
	}
	items := inputItems(t, m)
	if len(items) != 2 {
		t.Fatalf("input = %d items, want 2 (client call+output dropped): %v", len(items), items)
	}
	first := itemMap(t, items, 0)
	if first["type"] != "message" || first["role"] != "user" {
		t.Fatalf("first item = %v, want the user message", first)
	}
	second := itemMap(t, items, 1)
	if second["role"] != "assistant" {
		t.Fatalf("second item = %v, want the assistant message", second)
	}
	for i, item := range items {
		if mapOf(item)["type"] == "tool_search_call" || mapOf(item)["type"] == "tool_search_output" {
			t.Fatalf("item %d survived: %v", i, item)
		}
	}
	// The tool_search tool declaration rides in tools[] and is untouched.
	if tools, ok := m["tools"].([]any); !ok || len(tools) != 1 {
		t.Fatalf("tools must pass through untouched: %v", m["tools"])
	}
	// Non-sanitized fields stay intact.
	if m["instructions"] != "be nice" {
		t.Fatalf("instructions lost: %v", m["instructions"])
	}
}

// The unpaired variant: a client tool_search_call whose output never landed
// (interrupted turn). Both may be absent; the call itself is still enough to
// reject the request, so the lone call is dropped too.
func TestPassthroughDropsLoneClientToolSearchCall(t *testing.T) {
	out, eErr := BuildRequest("up-model", "openai-response",
		[]byte(`{"model":"m","input":[`+
			`{"type":"tool_search_call","call_id":"ts1","execution":"client","arguments":{"query":"x"}},`+
			`{"type":"message","role":"user","content":"hi"}]}`), nil)
	if eErr != nil {
		t.Fatalf("unexpected error: %v", eErr)
	}
	items := inputItems(t, decodeReq(t, out))
	if len(items) != 1 || itemMap(t, items, 0)["type"] != "message" {
		t.Fatalf("items = %v, want only the message", items)
	}
}

// Server-executed calls are the shape CommandCode accepts: a server call
// paired with its output must survive untouched.
func TestPassthroughKeepsPairedServerToolSearch(t *testing.T) {
	out, eErr := BuildRequest("m", "openai-response",
		[]byte(`{"model":"m","input":[`+
			`{"type":"tool_search_call","call_id":"ts1","execution":"server","status":"completed"},`+
			`{"type":"tool_search_output","call_id":"ts1","execution":"server","tools":[]}]}`), nil)
	if eErr != nil {
		t.Fatalf("unexpected error: %v", eErr)
	}
	items := inputItems(t, decodeReq(t, out))
	if len(items) != 2 {
		t.Fatalf("server pair dropped: %v", items)
	}
}

// An output whose call was dropped (or never existed) cannot satisfy the
// pairing validator alone; it is dropped with its call.
func TestPassthroughDropsOrphanToolSearchOutput(t *testing.T) {
	out, eErr := BuildRequest("m", "openai-response",
		[]byte(`{"model":"m","input":[`+
			`{"type":"tool_search_output","call_id":"ghost","tools":[]},`+
			`{"type":"message","role":"user","content":"hi"}]}`), nil)
	if eErr != nil {
		t.Fatalf("unexpected error: %v", eErr)
	}
	items := inputItems(t, decodeReq(t, out))
	if len(items) != 1 || itemMap(t, items, 0)["type"] != "message" {
		t.Fatalf("items = %v, want only the message", items)
	}
}

// Requests without tool_search items must be returned byte-exact by the
// sanitizer (the model rewrite alone may remarshal; no input churn allowed).
func TestPassthroughWithoutToolSearchUnchanged(t *testing.T) {
	body := []byte(`{"model":"up-model","input":[{"type":"message","role":"user","content":"hi"}],"stream":true}`)
	out, eErr := BuildRequest("up-model", "openai-response", body, nil)
	if eErr != nil {
		t.Fatalf("unexpected error: %v", eErr)
	}
	if string(out) != string(body) {
		t.Fatalf("body mutated: %s", out)
	}
}

// A string input carries no items; the sanitizer must leave it alone.
func TestPassthroughStringInputUnchanged(t *testing.T) {
	body := []byte(`{"model":"up-model","input":"hello"}`)
	out, eErr := BuildRequest("up-model", "openai-response", body, nil)
	if eErr != nil {
		t.Fatalf("unexpected error: %v", eErr)
	}
	if !strings.Contains(string(out), `"input":"hello"`) {
		t.Fatalf("string input damaged: %s", out)
	}
}

func mapOf(item any) map[string]any {
	m, _ := item.(map[string]any)
	if m == nil {
		return map[string]any{}
	}
	return m
}

var _ = json.Marshal // keep json import for assertions in future edits
