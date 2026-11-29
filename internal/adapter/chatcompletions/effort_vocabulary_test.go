package chatcompletions

import (
	"fmt"
	"testing"

	pluginapi "github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// The upstream CommandCode Chat Completions endpoint validates
// reasoning_effort against the fixed enum off|low|medium|high|xhigh|max and
// rejects everything else with 400 "Invalid option: expected one of ...".
// The plugin's canonical vocabulary (and OpenAI client vocabulary) differs:
// the off state is "none", tiny thinking budgets map to "minimal", and
// "auto" is a dynamic sentinel. Every emission point into a CC request body
// must therefore translate into the upstream vocabulary.

func TestBuildRequestClaudeSmallBudgetNotMinimal(t *testing.T) {
	// budget <= 512 maps to "minimal" in the canonical threshold table;
	// the upstream has no "minimal", so the CC boundary must emit the
	// weakest enabled level "low" instead.
	body := `{"model":"x","max_tokens":64,"thinking":{"type":"enabled","budget_tokens":256}}`
	out, eErr := BuildRequest("m", "claude", []byte(body), nil)
	m := decodeOut(t, out, eErr)
	if m["reasoning_effort"] != "low" {
		t.Fatalf("reasoning_effort = %v, want low (upstream has no minimal)", m["reasoning_effort"])
	}
}

func TestBuildRequestResponsesEffortVocabulary(t *testing.T) {
	cases := []struct {
		name   string
		ts     *pluginapi.ThinkingSupport
		effort string
		want   any // string value, or nil for "field omitted"
	}{
		{"minimal becomes low", nil, "minimal", "low"},
		{"none falls back to low when capability unknown", nil, "none", "low"},
		{"off falls back to low when capability unknown", nil, "off", "low"},
		{"none stays off when model can turn thinking off", &pluginapi.ThinkingSupport{
			ZeroAllowed: true, Levels: []string{"none", "low", "high"},
		}, "none", "off"},
		{"off member in declared levels counts", &pluginapi.ThinkingSupport{
			Levels: []string{"off", "low", "high"},
		}, "off", "off"},
		{"auto omitted (model default)", nil, "auto", nil},
		{"xhigh verbatim", nil, "xhigh", "xhigh"},
		{"max verbatim", nil, "max", "max"},
		{"case folded", nil, "High", "high"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := fmt.Sprintf(
				`{"model":"x","input":[{"type":"message","role":"user","content":"hi"}],"reasoning":{"effort":%q}}`,
				tc.effort)
			out, eErr := BuildRequest("m", "openai-response", []byte(body), tc.ts)
			m := decodeOut(t, out, eErr)
			got, present := m["reasoning_effort"]
			if tc.want == nil {
				if present {
					t.Fatalf("reasoning_effort = %v, want the field omitted", got)
				}
				return
			}
			if got != tc.want {
				t.Fatalf("reasoning_effort = %v, want %q", got, tc.want)
			}
		})
	}
}

func TestBuildRequestOpenAIEffortPassthroughVocabulary(t *testing.T) {
	cases := []struct {
		name  string
		ts    *pluginapi.ThinkingSupport
		value string // raw reasoning_effort value in the client body
		want  any    // expected translated value, or nil for "field removed"
	}{
		{"minimal becomes low", nil, `"minimal"`, "low"},
		{"none falls back to low (capability unknown)", nil, `"none"`, "low"},
		{"none falls back to low when declared without off", &pluginapi.ThinkingSupport{
			Levels: []string{"low", "high"},
		}, `"none"`, "low"},
		{"none stays off when model can turn thinking off", &pluginapi.ThinkingSupport{
			ZeroAllowed: true, Levels: []string{"none", "low", "high"},
		}, `"none"`, "off"},
		{"auto removed", nil, `"auto"`, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := fmt.Sprintf(
				`{"model":"m","reasoning_effort":%s,"messages":[{"role":"user","content":"hi"}]}`,
				tc.value)
			out, eErr := BuildRequest("m", "openai", []byte(body), tc.ts)
			if eErr != nil {
				t.Fatalf("unexpected error: %v", eErr)
			}
			m := decodeOut(t, out, eErr)
			got, present := m["reasoning_effort"]
			if tc.want == nil {
				if present {
					t.Fatalf("reasoning_effort = %v, want the field removed", got)
				}
				return
			}
			if got != tc.want {
				t.Fatalf("reasoning_effort = %v, want %q", got, tc.want)
			}
		})
	}
}

func TestBuildRequestOpenAIEffortVerbatimPassthrough(t *testing.T) {
	// Supported upstream values keep the byte-identical fast path, and
	// non-string values are forwarded untouched.
	body := `{"model":"m","reasoning_effort":"high","messages":[{"role":"user","content":"hi"}]}`
	out, eErr := BuildRequest("m", "openai", []byte(body), nil)
	if eErr != nil {
		t.Fatalf("unexpected error: %v", eErr)
	}
	if string(out) != body {
		t.Fatalf("supported effort must pass through unchanged, got: %s", string(out))
	}
	body2 := `{"model":"m","reasoning_effort":true,"messages":[{"role":"user","content":"hi"}]}`
	out2, eErr := BuildRequest("m", "openai", []byte(body2), nil)
	if eErr != nil {
		t.Fatalf("unexpected error: %v", eErr)
	}
	m := decodeOut(t, out2, eErr)
	if m["reasoning_effort"] != true {
		t.Fatalf("non-string effort altered: %v", m["reasoning_effort"])
	}
}

// The declared-capability path can also resolve "none" (ZeroAllowed); the
// CC boundary must still emit the upstream's off-state vocabulary.
func TestBuildRequestClaudeZeroAllowedEmitsOff(t *testing.T) {
	ts := &pluginapi.ThinkingSupport{
		ZeroAllowed: true, Levels: []string{"none", "low", "high"},
	}
	out, eErr := BuildRequest("m", "claude",
		[]byte(`{"model":"x","max_tokens":64,"thinking":{"type":"disabled"}}`), ts)
	m := decodeOut(t, out, eErr)
	if _, ok := m["reasoning_effort"]; ok {
		t.Fatalf("disabled thinking must not set reasoning_effort: %v", m)
	}
	out2, eErr := BuildRequest("m", "claude",
		[]byte(`{"model":"x","max_tokens":64,"thinking":{"type":"enabled","budget_tokens":0}}`), ts)
	m2 := decodeOut(t, out2, eErr)
	if m2["reasoning_effort"] != "off" {
		t.Fatalf("reasoning_effort = %v, want off", m2["reasoning_effort"])
	}
}
