package responses

import (
	"encoding/json"
	"strings"

	"commandcode-go-cliproxyapi/internal/adapter/shared"
	"commandcode-go-cliproxyapi/internal/errclass"
)

// The native Responses passthrough sanitizer operates against the input
// allowlist CommandCode's validator states outright: input items may be
// messages, function calls, function call outputs and reasoning ("Item
// references need stored responses, which are not kept").
//
// The pairing and orphan policy below mirrors the host's own handling of
// native Responses requests (translatorcommon.NormalizeResponsesToolCallOutputs
// plus SanitizeOrphanResponsesToolOutputsInputDoc):
//
//   - Sequentially, a tool output claims the nearest preceding unclaimed
//     call with the same call_id; an output that claims nothing is an
//     orphan and is rewritten into a user message — "Tool output from
//     <name|tool>:\n<text>", non-text parts kept as raw content parts,
//     "(empty)" when blank — never forwarded to a validator that requires
//     pairing. Freeform custom calls that claim no output are dropped the
//     same way (an unpaired call would merely trade the current 400 for
//     the tool-pairing one).
//   - Codex's freeform custom pair (apply_patch and friends) is rewritten
//     one-for-one into the function_call pair the allowlist accepts, with
//     the freeform input wrapped into {"input":...} arguments exactly as
//     the Chat Completions transport leg wraps it; namespace-qualified
//     calls keep their ns__name identity; content parts (e.g. a
//     view_image result) are carried through as the raw output array.
//   - Codex's client-executed tool_search pair: the upstream accepts a
//     persisted tool_search_call only as execution:"server" paired with
//     one tool_search_output, while Codex persists client-executed calls
//     (Codex runs the search locally); client calls — and the outputs
//     their drops orphan — are removed; a paired server call passes
//     through.
//   - Everything else (item_reference, web_search_call, computer_call,
//     file_search_call, and any future private item type): dropped, the
//     host translator's policy for unmapped item types.
//
// Bodies whose input already satisfies the allowlist are returned
// untouched. Only the input array is rewritten; tools and every other field
// pass through.

const (
	passthroughItemToolSearchCall   = "tool_search_call"
	passthroughItemToolSearchOutput = "tool_search_output"
	passthroughItemToolSearchServer = "server"
)

// sanitizeItem is the minimal per-item view the sanitizer needs. Items that
// fail to decode carry an empty type and fall into the drop branch.
type sanitizeItem struct {
	Type      string          `json:"type"`
	Execution string          `json:"execution"`
	ID        string          `json:"id"`
	CallID    string          `json:"call_id"`
	Name      string          `json:"name"`
	Namespace string          `json:"namespace"`
	Input     json.RawMessage `json:"input"`
	Output    json.RawMessage `json:"output"`
}

// The per-item outcomes decided by the pairing pass.
const (
	passthroughKeepRaw       = iota // allowlist-native, byte-exact
	passthroughDrop                 // unmapped or unpairable
	passthroughMapCall              // custom_tool_call → function_call
	passthroughMapOutput            // custom_tool_call_output → function_call_output
	passthroughOrphanMessage        // stray tool output → user message
)

// SanitizePassthroughInput holds the upstream input allowlist for a native
// Responses request body; see the package comment above for the item-class
// policy. The model rewrite has already run by the time this is called, so
// the decoded top-level shape is trusted only as far as the input array.
func SanitizePassthroughInput(body []byte) ([]byte, *errclass.Error) {
	var req map[string]json.RawMessage
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, errclass.Translation("malformed openai-response request JSON: " + err.Error())
	}
	if req == nil {
		return nil, errclass.Translation("malformed request body: JSON null is not a valid request")
	}
	rawInput, ok := req["input"]
	if !ok || len(rawInput) == 0 || rawInput[0] != '[' {
		// Absent, empty, null, or string-valued input carries no items.
		return body, nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(rawInput, &items); err != nil {
		// Not a decodable array of values after all; leave the body for the
		// upstream validator to judge.
		return body, nil
	}
	parsed := make([]sanitizeItem, len(items))
	for i, raw := range items {
		_ = json.Unmarshal(raw, &parsed[i])
	}

	// Sequential pairing — the host normalization's semantics: each output
	// pops the nearest preceding unclaimed call with the same call_id. An
	// unclaimed function_call still rides byte-exact (calls are the
	// allowlist's own shape; only strict validators pair them, and Codex
	// threads normally pair), while everything claiming nothing on the
	// freeform leg is decided below.
	pendingFn := make(map[string][]int)
	pendingCustom := make(map[string][]int)
	decisions := make([]int, len(items))
	for i, it := range parsed {
		// Unmapped or unknown item natures default to the drop branch.
		decisions[i] = passthroughDrop
		switch it.Type {
		case "message", "reasoning", "function_call":
			decisions[i] = passthroughKeepRaw
			if it.Type == "function_call" && it.CallID != "" {
				pendingFn[it.CallID] = append(pendingFn[it.CallID], i)
			}
		case "custom_tool_call":
			if it.CallID != "" {
				pendingCustom[it.CallID] = append(pendingCustom[it.CallID], i)
			}
		case "custom_tool_call_output":
			if idx, claimed := popPassthroughCall(pendingCustom, it.CallID); claimed {
				// The paired freeform output can be re-expressed as a
				// function_call_output, so its call can be mapped too.
				decisions[idx] = passthroughMapCall
				decisions[i] = passthroughMapOutput
			} else {
				decisions[i] = passthroughOrphanMessage
			}
		case "function_call_output":
			if _, claimed := popPassthroughCall(pendingFn, it.CallID); claimed {
				decisions[i] = passthroughKeepRaw
			} else {
				// Orphan — no calling item ahead of it. The host rewrites
				// such outputs to user messages (SanitizeOrphanResponses…
				// for missing call_ids, the chat legs' standalone-output
				// rule for unmatched ones), never forwarding them to a
				// validator that requires pairing.
				decisions[i] = passthroughOrphanMessage
			}
		case passthroughItemToolSearchCall:
			// Decided after all outputs are known (two-pass below).
		case passthroughItemToolSearchOutput:
			// Decided after all calls are known (two-pass below).
		}
	}

	// tool_search bookkeeping: only an execution:"server" call paired with
	// one output survives. Runs after the sequential pass so a tool_search
	// output never gets claimed by, or claims, the wrong call family.
	toolSearchOutputs := make(map[string]struct{})
	for _, it := range parsed {
		if it.Type == passthroughItemToolSearchOutput && it.CallID != "" {
			toolSearchOutputs[it.CallID] = struct{}{}
		}
	}
	toolSearchKeptCalls := make(map[string]struct{})
	toolSearchCallKept := make([]bool, len(items))
	for i, it := range parsed {
		if it.Type == passthroughItemToolSearchCall &&
			it.Execution == passthroughItemToolSearchServer && it.CallID != "" {
			if _, paired := toolSearchOutputs[it.CallID]; paired {
				toolSearchCallKept[i] = true
				toolSearchKeptCalls[it.CallID] = struct{}{}
			}
		}
	}

	filtered := make([]json.RawMessage, 0, len(items))
	changed := false
	for i, it := range parsed {
		decision := decisions[i]
		switch it.Type {
		case passthroughItemToolSearchCall:
			// The default drop verdict only lifts for a paired server call.
			if toolSearchCallKept[i] {
				decision = passthroughKeepRaw
			}
		case passthroughItemToolSearchOutput:
			if _, kept := toolSearchKeptCalls[it.CallID]; kept {
				decision = passthroughKeepRaw
			}
		}
		switch decision {
		case passthroughKeepRaw:
			filtered = append(filtered, items[i])
		case passthroughDrop:
			changed = true
		case passthroughMapCall:
			rewritten, okRewrite := rewritePassthroughCustomCall(items[i], parsed[i])
			if !okRewrite {
				changed = true
				continue
			}
			filtered = append(filtered, rewritten)
			changed = true
		case passthroughMapOutput:
			rewritten, okRewrite := rewritePassthroughCustomCallOutput(parsed[i])
			if !okRewrite {
				changed = true
				continue
			}
			filtered = append(filtered, rewritten)
			changed = true
		case passthroughOrphanMessage:
			rewritten, okRewrite := rewritePassthroughOrphanOutput(parsed[i])
			if !okRewrite {
				changed = true
				continue
			}
			filtered = append(filtered, rewritten)
			changed = true
		}
	}
	if !changed {
		return body, nil
	}
	rawFiltered, err := json.Marshal(filtered)
	if err != nil {
		return nil, errclass.Translation("sanitized input cannot be encoded: " + err.Error())
	}
	req["input"] = rawFiltered
	b, err := json.Marshal(req)
	if err != nil {
		return nil, errclass.Translation("sanitized request cannot be encoded: " + err.Error())
	}
	return b, nil
}

// popPassthroughCall claims the nearest preceding unclaimed call with the
// given call_id (the host pairing's LIFO discipline) and reports whether
// one existed.
func popPassthroughCall(pending map[string][]int, callID string) (int, bool) {
	indices := pending[callID]
	if len(indices) == 0 {
		return 0, false
	}
	last := indices[len(indices)-1]
	if len(indices) == 1 {
		delete(pending, callID)
	} else {
		pending[callID] = indices[:len(indices)-1]
	}
	return last, true
}

// rewritePassthroughCustomCall turns a persisted custom_tool_call into the
// function_call shape the allowlist carries. Every other field (id, status,
// anything a future client attaches) survives untouched; only the freeform
// input becomes wrapped arguments, the identity becomes the namespace-
// qualified call name, and the private fields come off.
func rewritePassthroughCustomCall(raw json.RawMessage, it sanitizeItem) (json.RawMessage, bool) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return nil, false
	}
	name := it.Name
	if it.Namespace != "" && name != "" {
		name = it.Namespace + "__" + name
	}
	quotedName, err := json.Marshal(name)
	if err != nil {
		return nil, false
	}
	var input string
	if len(it.Input) > 0 {
		if err := json.Unmarshal(it.Input, &input); err != nil {
			// A non-string input carries its raw JSON text through the
			// wrapper — lossless in content, string-shaped on the wire.
			input = string(it.Input)
		}
	}
	quotedArguments, err := json.Marshal(shared.WrapCustomToolInput(input))
	if err != nil {
		return nil, false
	}
	fields["type"] = json.RawMessage(`"function_call"`)
	fields["name"] = quotedName
	fields["arguments"] = quotedArguments
	delete(fields, "input")
	delete(fields, "namespace")
	b, err := json.Marshal(fields)
	if err != nil {
		return nil, false
	}
	return b, true
}

// rewritePassthroughCustomCallOutput turns a persisted custom_tool_call_output
// into the function_call_output shape, carrying only the identity fields the
// allowlist shape holds (a bare name or other private fields do not belong).
// The output payload rides through: a JSON string or the raw content-part
// array it already is, mirroring the native legs' part preservation.
func rewritePassthroughCustomCallOutput(it sanitizeItem) (json.RawMessage, bool) {
	quotedCallID, err := json.Marshal(it.CallID)
	if err != nil {
		return nil, false
	}
	fields := map[string]json.RawMessage{
		"type":    json.RawMessage(`"function_call_output"`),
		"call_id": quotedCallID,
		"output":  passthroughBlankOutput(),
	}
	if output, usable := passthroughRawOutput(it.Output); usable {
		fields["output"] = output
	}
	if it.ID != "" {
		quotedID, err := json.Marshal(it.ID)
		if err != nil {
			return nil, false
		}
		fields["id"] = quotedID
	}
	b, err := json.Marshal(fields)
	if err != nil {
		return nil, false
	}
	return b, true
}

// rewritePassthroughOrphanOutput reproduces the host's orphan tool-output
// shape: a user message whose first content part states the origin ("Tool
// output from <name|tool>:\n<text>", "(empty)" when blank) followed by any
// non-text parts as raw content parts.
func rewritePassthroughOrphanOutput(it sanitizeItem) (json.RawMessage, bool) {
	name := it.Name
	if strings.TrimSpace(name) == "" {
		name = "tool"
	}
	text, extras := passthroughOutputParts(it.Output)
	if text == "" {
		text = "(empty)"
	}
	textPart, err := json.Marshal(struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}{Type: "input_text", Text: "Tool output from " + name + ":\n" + text})
	if err != nil {
		return nil, false
	}
	content := make([]json.RawMessage, 0, 1+len(extras))
	content = append(content, textPart)
	content = append(content, extras...)
	raw, err := json.Marshal(struct {
		Type    string            `json:"type"`
		Role    string            `json:"role"`
		Content []json.RawMessage `json:"content"`
	}{Type: "message", Role: "user", Content: content})
	if err != nil {
		return nil, false
	}
	return raw, true
}

// passthroughRawOutput reports whether the output payload is directly
// expressible on the function_call_output shape and returns its raw bytes.
// JSON null is not a payload the upstream shape carries — the blank-output
// fallback is used instead.
func passthroughRawOutput(raw json.RawMessage) (json.RawMessage, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return raw, true
	}
	var parts []json.RawMessage
	if err := json.Unmarshal(raw, &parts); err == nil {
		return raw, true
	}
	return nil, false
}

// passthroughBlankOutput is the fallback for an absent output payload.
func passthroughBlankOutput() json.RawMessage {
	return json.RawMessage(`""`)
}

// passthroughOutputParts flattens an output payload the way the host's
// orphan builder does: a trimmed string, or text-ish parts joined with a
// newline plus the raw non-text parts for structured payloads, or the raw
// JSON for anything else.
func passthroughOutputParts(raw json.RawMessage) (string, []json.RawMessage) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return strings.TrimSpace(s), nil
	}
	var parts []json.RawMessage
	if err := json.Unmarshal(raw, &parts); err != nil {
		return strings.TrimSpace(string(raw)), nil
	}
	texts := make([]string, 0, len(parts))
	var extras []json.RawMessage
	for i, part := range parts {
		var sVal string
		if err := json.Unmarshal(part, &sVal); err == nil {
			if trimmed := strings.TrimSpace(sVal); trimmed != "" {
				texts = append(texts, trimmed)
			}
			continue
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(part, &fields); err != nil {
			continue
		}
		matchedText := false
		for _, key := range []string{"text", "input_text", "output_text"} {
			var sVal string
			if err := json.Unmarshal(fields[key], &sVal); err == nil {
				// A string-typed key counts as a matched text part even
				// when blank, exactly as the host's part extraction rules
				// — no stray empty part rides along.
				matchedText = true
				if trimmed := strings.TrimSpace(sVal); trimmed != "" {
					texts = append(texts, trimmed)
				}
				break
			}
		}
		if matchedText {
			continue
		}
		if len(parts[i]) > 0 && strings.TrimSpace(string(parts[i])) != "" {
			extras = append(extras, json.RawMessage(parts[i]))
		}
	}
	if len(texts) > 0 || len(extras) > 0 {
		return strings.Join(texts, "\n"), extras
	}
	return strings.TrimSpace(string(raw)), nil
}
