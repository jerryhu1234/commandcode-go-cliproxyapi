package responses

import (
	"encoding/json"
	"testing"
)

// The sanitizer's pairing and orphan policy mirrors the host's own pair
// normalization (NormalizeResponsesToolCallOutputs + the orphan-output
// sanitizers of both the codex native leg and the chat/claude legs):
// sequentially, an output claims the nearest preceding unclaimed call with
// the same call_id; an output that claims nothing is rewritten into a user
// message ("Tool output from <name|tool>:\n<text>", non-text parts kept as
// raw content parts, "(empty)" when blank) instead of being forwarded to a
// validator that requires pairing; freeform custom calls are mapped to the
// function_call shape. Bodies that already satisfy the allowlist are
// returned byte-exact.

const allowlistBody = `{"model":"up-model","input":[` +
	`{"type":"message","role":"user","content":[{"type":"input_text","text":"q"}]},` +
	`{"type":"reasoning","summary":[{"type":"summary_text","text":"thought"}]},` +
	`{"type":"function_call","call_id":"fc1","name":"get_weather","arguments":"{\"city\":\"x\"}"},` +
	`{"type":"function_call_output","call_id":"fc1","output":"sunny"},` +
	`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"a"}]}` +
	`],"tools":[{"type":"custom","name":"apply_patch"}]}`

func TestPassthroughAllowlistBodyUnchanged(t *testing.T) {
	out, eErr := BuildRequest("up-model", "openai-response", []byte(allowlistBody), nil)
	if eErr != nil {
		t.Fatalf("unexpected error: %v", eErr)
	}
	if string(out) != string(allowlistBody) {
		t.Fatalf("allowlist body mutated: %s", out)
	}
}

func TestPassthroughMapsCustomToolCallPair(t *testing.T) {
	body := `{"model":"m","input":[` +
		`{"type":"message","role":"user","content":"q"},` +
		`{"type":"custom_tool_call","id":"ctc_1","call_id":"c1","name":"apply_patch","status":"completed","input":"*** Begin Patch\n*** Add File: a.txt"},` +
		`{"type":"custom_tool_call_output","call_id":"c1","output":"patched"},` +
		`{"type":"message","role":"assistant","content":"a"}]}`
	out, eErr := BuildRequest("m", "openai-response", []byte(body), nil)
	if eErr != nil {
		t.Fatalf("unexpected error: %v", eErr)
	}
	items := inputItems(t, decodeReq(t, out))
	if len(items) != 4 {
		t.Fatalf("input = %d items, want 4: %v", len(items), items)
	}
	call := itemMap(t, items, 1)
	if call["type"] != "function_call" {
		t.Fatalf("mapped call type = %v, want function_call: %v", call["type"], call)
	}
	if call["call_id"] != "c1" || call["name"] != "apply_patch" {
		t.Fatalf("mapped call lost identity: %v", call)
	}
	args, ok := call["arguments"].(string)
	if !ok {
		t.Fatalf("arguments = %v, want string", call["arguments"])
	}
	var wrapper map[string]any
	if err := json.Unmarshal([]byte(args), &wrapper); err != nil {
		t.Fatalf("arguments not JSON object: %v", args)
	}
	if wrapper["input"] != "*** Begin Patch\n*** Add File: a.txt" {
		t.Fatalf("freeform input not wrapped: %v", wrapper)
	}
	if _, stray := call["input"]; stray {
		t.Fatalf("mapped call still carries input field: %v", call)
	}
	if call["id"] != "ctc_1" {
		t.Fatalf("mapped call lost id: %v", call)
	}
	outItem := itemMap(t, items, 2)
	if outItem["type"] != "function_call_output" {
		t.Fatalf("mapped output type = %v, want function_call_output: %v", outItem["type"], outItem)
	}
	if outItem["call_id"] != "c1" || outItem["output"] != "patched" {
		t.Fatalf("mapped output lost identity: %v", outItem)
	}
}

// Mapped custom outputs carry their content parts (e.g. a view_image result)
// through as the raw output array — the native Responses shape — rather than
// being dropped or stringified; the host legs preserve image parts too.
func TestPassthroughPreservesImagePartsOnMappedOutput(t *testing.T) {
	body := `{"model":"m","input":[` +
		`{"type":"custom_tool_call","call_id":"c1","name":"view_image","input":"{}"},` +
		`{"type":"custom_tool_call_output","call_id":"c1","output":[{"type":"input_text","text":"page"},{"type":"input_image","image_url":"data:image/png;base64,A"}]},` +
		`{"type":"message","role":"assistant","content":"a"}]}`
	out, eErr := BuildRequest("m", "openai-response", []byte(body), nil)
	if eErr != nil {
		t.Fatalf("unexpected error: %v", eErr)
	}
	items := inputItems(t, decodeReq(t, out))
	if len(items) != 3 {
		t.Fatalf("input = %d items, want 3: %v", len(items), items)
	}
	outItem := itemMap(t, items, 1)
	if outItem["type"] != "function_call_output" || outItem["call_id"] != "c1" {
		t.Fatalf("mapped output = %v", outItem)
	}
	parts, ok := outItem["output"].([]any)
	if !ok || len(parts) != 2 {
		t.Fatalf("output parts = %v, want the raw array", outItem["output"])
	}
	if mapOf(parts[1])["type"] != "input_image" {
		t.Fatalf("image part = %v, want preserved", parts[1])
	}
}

// A custom call whose output never landed (interrupted turn) cannot become a
// paired function_call — replaying it would only trade the old 400 for the
// tool-pairing 400 — so the lone call is dropped.
func TestPassthroughDropsLoneCustomToolCall(t *testing.T) {
	body := `{"model":"m","input":[` +
		`{"type":"custom_tool_call","call_id":"c1","name":"apply_patch","input":"p"},` +
		`{"type":"message","role":"user","content":"hi"}]}`
	out, eErr := BuildRequest("m", "openai-response", []byte(body), nil)
	if eErr != nil {
		t.Fatalf("unexpected error: %v", eErr)
	}
	items := inputItems(t, decodeReq(t, out))
	if len(items) != 1 || itemMap(t, items, 0)["type"] != "message" {
		t.Fatalf("items = %v, want only the message", items)
	}
}

// An output that claims no call (no matching call, or call_id missing) is
// rewritten into the host's orphan shape: a user message carrying the
// flattened text and any non-text parts — not dropped and not forwarded
// (strict upstreams reject unpaired function_call_output outright).
func TestPassthroughOrphanCustomToolCallOutputBecomesUserMessage(t *testing.T) {
	body := `{"model":"m","input":[` +
		`{"type":"message","role":"user","content":"q"},` +
		`{"type":"custom_tool_call_output","call_id":"ghost","name":"custom_ctx","output":[{"type":"input_text","text":"part one"},{"type":"input_text","text":"part two"},{"type":"input_image","image_url":"data:image/png;base64,A"}]},` +
		`{"type":"message","role":"assistant","content":"a"}]}`
	out, eErr := BuildRequest("m", "openai-response", []byte(body), nil)
	if eErr != nil {
		t.Fatalf("unexpected error: %v", eErr)
	}
	items := inputItems(t, decodeReq(t, out))
	if len(items) != 3 {
		t.Fatalf("items = %d, want 3 (orphan became message): %v", len(items), items)
	}
	orphan := itemMap(t, items, 1)
	if orphan["type"] != "message" || orphan["role"] != "user" {
		t.Fatalf("orphan = %v, want a user message", orphan)
	}
	content, ok := orphan["content"].([]any)
	if !ok || len(content) != 2 {
		t.Fatalf("orphan content = %v, want text part + image part", orphan["content"])
	}
	text := mapOf(content[0])
	if text["type"] != "input_text" {
		t.Fatalf("orphan text part = %v, want input_text", text)
	}
	wantText := "Tool output from custom_ctx:\npart one\npart two"
	if text["text"] != wantText {
		t.Fatalf("orphan text = %q, want %q", text["text"], wantText)
	}
	if mapOf(content[1])["type"] != "input_image" {
		t.Fatalf("orphan extras = %v, want the raw image part", content[1])
	}
}

// A blank orphan output flattens to the host's "(empty)" fallback rather
// than producing an empty message text.
func TestPassthroughOrphanBlankOutputUsesEmptyFallback(t *testing.T) {
	body := `{"model":"m","input":[` +
		`{"type":"function_call_output","call_id":"ghost","output":""},` +
		`{"type":"message","role":"user","content":"hi"}]}`
	out, eErr := BuildRequest("m", "openai-response", []byte(body), nil)
	if eErr != nil {
		t.Fatalf("unexpected error: %v", eErr)
	}
	items := inputItems(t, decodeReq(t, out))
	orphan := itemMap(t, items, 0)
	content := orphan["content"].([]any)
	text := mapOf(content[0])["text"]
	if text != "Tool output from tool:\n(empty)" {
		t.Fatalf("orphan text = %q, want the (empty) fallback", text)
	}
	if orphan["type"] != "message" {
		t.Fatalf("orphan = %v, want a user message", orphan)
	}
}

// Duplicate outputs cannot both pair with one call: the first claims it,
// the second is an orphan by the sequential pairing rule.
func TestPassthroughDuplicateCustomOutputsPairSequentially(t *testing.T) {
	body := `{"model":"m","input":[` +
		`{"type":"custom_tool_call","call_id":"c1","name":"apply_patch","input":"p"},` +
		`{"type":"custom_tool_call_output","call_id":"c1","output":"first"},` +
		`{"type":"custom_tool_call_output","call_id":"c1","output":"second"},` +
		`{"type":"message","role":"assistant","content":"a"}]}`
	out, eErr := BuildRequest("m", "openai-response", []byte(body), nil)
	if eErr != nil {
		t.Fatalf("unexpected error: %v", eErr)
	}
	items := inputItems(t, decodeReq(t, out))
	if len(items) != 4 {
		t.Fatalf("items = %d, want 4: %v", len(items), items)
	}
	if itemMap(t, items, 1)["output"] != "first" {
		t.Fatalf("first output = %v, want claimed by the call", items[1])
	}
	orphan := itemMap(t, items, 2)
	if orphan["type"] != "message" || mapOf(orphan["content"].([]any)[0])["text"] != "Tool output from tool:\nsecond" {
		t.Fatalf("duplicate output = %v, want orphan message", items[2])
	}
}

// Item references need stored responses the upstream does not keep; the
// reference is dropped with the rest of the out-of-allowlist item types.
func TestPassthroughDropsItemReference(t *testing.T) {
	body := `{"model":"m","input":[` +
		`{"type":"message","role":"user","content":"q"},` +
		`{"type":"item_reference","id":"msg_9"},` +
		`{"type":"web_search_call","status":"completed"},` +
		`{"type":"computer_call","call_id":"cc1","status":"completed"},` +
		`{"type":"file_search_call","status":"completed"},` +
		`{"type":"message","role":"assistant","content":"a"}]}`
	out, eErr := BuildRequest("m", "openai-response", []byte(body), nil)
	if eErr != nil {
		t.Fatalf("unexpected error: %v", eErr)
	}
	items := inputItems(t, decodeReq(t, out))
	if len(items) != 2 {
		t.Fatalf("items = %d, want 2 (out-of-allowlist dropped): %v", len(items), items)
	}
	if itemMap(t, items, 0)["role"] != "user" || itemMap(t, items, 1)["role"] != "assistant" {
		t.Fatalf("items = %v, want the two messages", items)
	}
}

// A namespace-qualified custom call keeps its namespace prefix under the
// function call's name — the only identity the allowlist shape carries.
func TestPassthroughRewritesNamespacedCustomCall(t *testing.T) {
	body := `{"model":"m","input":[` +
		`{"type":"custom_tool_call","call_id":"c1","namespace":"editor","name":"apply_patch","input":"p"},` +
		`{"type":"custom_tool_call_output","call_id":"c1","output":"done"}]}`
	out, eErr := BuildRequest("m", "openai-response", []byte(body), nil)
	if eErr != nil {
		t.Fatalf("unexpected error: %v", eErr)
	}
	items := inputItems(t, decodeReq(t, out))
	call := itemMap(t, items, 0)
	if call["type"] != "function_call" || call["name"] != "editor__apply_patch" {
		t.Fatalf("namespaced call = %v, want function_call editor__apply_patch", call)
	}
	if _, stray := call["namespace"]; stray {
		t.Fatalf("mapped call still carries namespace: %v", call)
	}
}

// An output ahead of its call claims nothing — pairing is preceding-only,
// the host normalization's discipline — so the output becomes an orphan
// message and the call rides byte-exact.
func TestPassthroughOutputBeforeItsCallStaysUnclaimed(t *testing.T) {
	body := `{"model":"m","input":[` +
		`{"type":"function_call_output","call_id":"fc1","output":"early"},` +
		`{"type":"function_call","call_id":"fc1","name":"f","arguments":"{}"},` +
		`{"type":"message","role":"user","content":"hi"}]}`
	out, eErr := BuildRequest("m", "openai-response", []byte(body), nil)
	if eErr != nil {
		t.Fatalf("unexpected error: %v", eErr)
	}
	items := inputItems(t, decodeReq(t, out))
	if len(items) != 3 {
		t.Fatalf("items = %d, want 3: %v", len(items), items)
	}
	orphan := itemMap(t, items, 0)
	if orphan["type"] != "message" {
		t.Fatalf("early output not orphaned: %v", orphan)
	}
	if itemMap(t, items, 1)["type"] != "function_call" || itemMap(t, items, 1)["name"] != "f" {
		t.Fatalf("call not kept byte-exact: %v", items[1])
	}
}

// A null output is not a payload the function_call_output shape carries;
// the mapped pair falls back to a blank output.
func TestPassthroughNullCustomOutputMapsToBlank(t *testing.T) {
	body := `{"model":"m","input":[` +
		`{"type":"custom_tool_call","call_id":"c1","name":"apply_patch","input":"p"},` +
		`{"type":"custom_tool_call_output","call_id":"c1","output":null},` +
		`{"type":"message","role":"user","content":"hi"}]}`
	out, eErr := BuildRequest("m", "openai-response", []byte(body), nil)
	if eErr != nil {
		t.Fatalf("unexpected error: %v", eErr)
	}
	items := inputItems(t, decodeReq(t, out))
	if len(items) != 3 {
		t.Fatalf("items = %d, want 3: %v", len(items), items)
	}
	if outItem := itemMap(t, items, 1); outItem["output"] != "" {
		t.Fatalf("mapped output = %v, want blank fallback", outItem["output"])
	}
}

// A string-typed text part counts as matched even when blank — no stray
// empty part rides along, and an array that yields neither text nor extras
// falls back to its raw JSON as the message text, exactly the host's part
// extraction corner (extractOrphanResponsesToolOutputParts).
func TestPassthroughOrphanBlankTextPartIsMatched(t *testing.T) {
	body := `{"model":"m","input":[` +
		`{"type":"function_call_output","call_id":"ghost","output":[{"type":"output_text","text":""}]},` +
		`{"type":"message","role":"user","content":"hi"}]}`
	out, eErr := BuildRequest("m", "openai-response", []byte(body), nil)
	if eErr != nil {
		t.Fatalf("unexpected error: %v", eErr)
	}
	items := inputItems(t, decodeReq(t, out))
	orphan := itemMap(t, items, 0)
	content, ok := orphan["content"].([]any)
	if !ok || len(content) != 1 {
		t.Fatalf("orphan content = %v, want exactly one text part", orphan["content"])
	}
	want := "Tool output from tool:\n[{\"type\":\"output_text\",\"text\":\"\"}]"
	if text := mapOf(content[0])["text"]; text != want {
		t.Fatalf("orphan text = %v, want the raw fallback %q", text, want)
	}
}
