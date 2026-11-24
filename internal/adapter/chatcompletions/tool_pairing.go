package chatcompletions

// repairChatToolPairing enforces the OpenAI-order contract that an assistant
// message with tool_calls is immediately followed by tool messages responding
// to every tool_call_id, and that role:"tool" messages only ever answer the
// assistant message right before them. Histories break this in practice when
// a session dies while a tool runs (a call whose output never arrives), when
// other items land between the call and its delayed output, or when an
// output's call_id matches nothing. The upstream rejects the whole request in
// those shapes ("Invalid request: an assistant message with 'tool_calls' must
// be followed by tool messages responding to each 'tool_call_id'"), so the
// converter repairs instead of passing them through, mirroring the host's
// repairClaudeToolPairing: missing results are synthesized as error notes,
// orphan or non-adjacent results fold into plain user text, and only answers
// adjacent to their assistant message keep role:"tool".
func repairChatToolPairing(messages []ccMessage) []ccMessage {
	if len(messages) == 0 {
		return messages
	}
	out := make([]ccMessage, 0, len(messages)+1)
	for i := 0; i < len(messages); i++ {
		msg := messages[i]
		if msg.Role != "assistant" || len(msg.ToolCalls) == 0 {
			if msg.Role == "tool" {
				// A tool response with no preceding unanswered call: fold the
				// text into a user message so it can ride along as ordinary
				// content instead of triggering the upstream pairing check.
				out = append(out, foldedToolResultMessage(msg))
				continue
			}
			out = append(out, msg)
			continue
		}
		pending := make(map[string]struct{}, len(msg.ToolCalls))
		for _, tc := range msg.ToolCalls {
			if tc.ID != "" {
				pending[tc.ID] = struct{}{}
			}
		}
		answered := make(map[string]struct{}, len(pending))
		out = append(out, msg)
		j := i + 1
		for j < len(messages) && messages[j].Role == "tool" {
			id := messages[j].ToolCallID
			if _, need := pending[id]; !need {
				break // not an answer to this assistant turn
			}
			if _, done := answered[id]; done {
				break // duplicate answer for the same call_id
			}
			answered[id] = struct{}{}
			out = append(out, messages[j])
			j++
		}
		// Every call the adjacent outputs did not cover gets a synthetic
		// result so the assistant turn is never left unanswered upstream.
		for _, tc := range msg.ToolCalls {
			if tc.ID == "" {
				continue
			}
			if _, done := answered[tc.ID]; done {
				continue
			}
			answered[tc.ID] = struct{}{}
			out = append(out, ccMessage{
				Role:       "tool",
				Content:    "Tool call was interrupted before any output was recorded.",
				ToolCallID: tc.ID,
			})
		}
		i = j - 1
	}
	return out
}

// foldedToolResultMessage demotes a stray role:"tool" message to a user
// message, preserving its content; when nothing visible remains the marker
// text keeps the user turn non-empty (same policy as the host repair).
func foldedToolResultMessage(msg ccMessage) ccMessage {
	content := msg.Content
	switch c := content.(type) {
	case nil:
		content = "Tool result was empty."
	case string:
		if c == "" {
			content = "Tool result was empty."
		}
	case []ccContentPart:
		if len(c) == 0 {
			content = "Tool result was empty."
		}
	}
	return ccMessage{Role: "user", Content: content}
}
