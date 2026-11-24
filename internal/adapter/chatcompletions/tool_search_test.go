package chatcompletions

import (
	"encoding/json"
	"testing"
)

// Codex persists client-executed tool_search items that the upstream
// Responses validator rejects on every replay ("tool_search_call must be a
// server call paired with one output"). The Chat Completions route cannot
// express them, so they are ignored (the same unmapped-item policy as the
// host translator) instead of failing the whole request.
func TestResponsesToolSearchItemsIgnored(t *testing.T) {
	body := `{"model":"x","input":[` +
		`{"type":"message","role":"user","content":"q"},` +
		`{"type":"tool_search_call","call_id":"ts1","status":"completed","execution":"client","arguments":""},` +
		`{"type":"tool_search_output","call_id":"ts1","status":"completed","tools":[]},` +
		`{"type":"message","role":"assistant","content":"a"}]}`
	out, eErr := BuildRequest("m", "openai-response", []byte(body), nil)
	if eErr != nil {
		t.Fatalf("unexpected error: %v", eErr)
	}
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("not JSON: %v", err)
	}
	msgs := m["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("messages = %d, want 2 (tool_search items ignored): %v", len(msgs), msgs)
	}
}

// Item references need stored responses the upstream does not keep (the
// unsupported_input_item allowlist); the Chat Completions route has no
// equivalent, so the item is ignored like the other unmapped item types.
func TestResponsesItemReferenceIgnored(t *testing.T) {
	body := `{"model":"x","input":[` +
		`{"type":"message","role":"user","content":"q"},` +
		`{"type":"item_reference","id":"msg_9"},` +
		`{"type":"message","role":"assistant","content":"a"}]}`
	out, eErr := BuildRequest("m", "openai-response", []byte(body), nil)
	if eErr != nil {
		t.Fatalf("unexpected error: %v", eErr)
	}
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("not JSON: %v", err)
	}
	msgs := m["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("messages = %d, want 2 (item_reference ignored): %v", len(msgs), msgs)
	}
}
