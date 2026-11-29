package shared

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The zero-output frame observer must summarize stream frames structurally —
// field presence and counters only — so the dump can attribute an upstream
// zero-output failure without ever recording prompt or payload content.
func TestZeroOutputObserverCountsOpenAIBookkeepingFrames(t *testing.T) {
	o := NewZeroOutputObserver()
	o.Observe([]byte(`data: {"id":"z1","choices":[{"index":0,"delta":{"role":"assistant"}}]}` + "\n"))
	o.Observe([]byte(`data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":36704,"completion_tokens":118}}` + "\n"))
	o.Observe([]byte("data: [DONE]\n"))

	if got := o.Frames(); got != 3 {
		t.Fatalf("Frames = %d, want 3", got)
	}
	if got := o.Counter("usage"); got != 1 {
		t.Errorf("usage counter = %d, want 1", got)
	}
	if got := o.Counter("finish_reason"); got != 1 {
		t.Errorf("finish_reason counter = %d, want 1", got)
	}
	if got := o.Counter("done_marker"); got != 1 {
		t.Errorf("done_marker counter = %d, want 1", got)
	}
	// Zero-visible contract: every content-capable delta field must be 0.
	for _, name := range []string{"delta_content", "delta_reasoning_content", "delta_reasoning", "delta_tool_calls", "delta_function_call", "delta_images"} {
		if got := o.Counter(name); got != 0 {
			t.Errorf("%s counter = %d, want 0 on a zero-output stream", name, got)
		}
	}
	if o.Bytes() == 0 {
		t.Error("Bytes = 0, want positive")
	}
}

// A visible content frame must bump delta_content AND its length, while the
// shape summary carries field names only — never the content text itself.
func TestZeroOutputObserverHidesFrameContent(t *testing.T) {
	o := NewZeroOutputObserver()
	o.Observe([]byte(`data: {"choices":[{"delta":{"content":"SECRET-CONTENT-TEXT"},"finish_reason":null}],"usage":null}` + "\n"))
	o.Observe([]byte(`data: {"choices":[{"delta":{"reasoning_content":"SECRET-REASONING-TEXT"}}]}` + "\n"))

	if got := o.Counter("delta_content"); got != 1 {
		t.Errorf("delta_content counter = %d, want 1", got)
	}
	if got := o.Counter("content_bytes"); got != len("SECRET-CONTENT-TEXT") {
		t.Errorf("content_bytes = %d, want %d", got, len("SECRET-CONTENT-TEXT"))
	}
	if got := o.Counter("delta_reasoning_content"); got != 1 {
		t.Errorf("delta_reasoning_content counter = %d, want 1", got)
	}
	shapes := o.LastShapes(10)
	joined := strings.Join(shapes, "\n")
	for _, secret := range []string{"SECRET-CONTENT-TEXT", "SECRET-REASONING-TEXT"} {
		if strings.Contains(joined, secret) {
			t.Errorf("shape summary leaked frame content %q: %s", secret, joined)
		}
	}
	if !strings.Contains(joined, "content") {
		t.Errorf("shape summary should name the content field: %s", joined)
	}
}

// Non-OpenAI or malformed frames must degrade to safe structural shapes, not
// suppress observation entirely (the dump must see EVERY frame of a failing
// stream, including ones the main protocol parser rejects).
func TestZeroOutputObserverUnknownFramesDegradeSafely(t *testing.T) {
	o := NewZeroOutputObserver()
	o.Observe([]byte("not json at all"))
	o.Observe([]byte(`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"}}` + "\n"))
	if got := o.Frames(); got != 2 {
		t.Fatalf("Frames = %d, want 2", got)
	}
	shapes := o.LastShapes(10)
	joined := strings.Join(shapes, "\n")
	if !strings.Contains(joined, "message_delta") {
		t.Errorf("claude-style type frame should appear by type name: %s", joined)
	}
	if !strings.Contains(joined, "unparsed") {
		t.Errorf("non-JSON frame should degrade to an unparsed shape: %s", joined)
	}
	if strings.Contains(joined, "end_turn") {
		t.Errorf("shape summary leaked frame value: %s", joined)
	}
}

// The dump sink mirrors the toolargs sink contract: disabled by default,
// appends only while enabled, and stops cleanly on opt-out.
func TestAppendZeroOutputDumpOnOff(t *testing.T) {
	log := filepath.Join(t.TempDir(), "zero-output.log")

	defer SetZeroOutputDump(false, "")
	SetZeroOutputDump(false, log)
	AppendZeroOutputDump("disabled line\n")
	if b, err := os.ReadFile(log); err == nil {
		t.Fatalf("file created while disabled: %q", b)
	}

	SetZeroOutputDump(true, log)
	AppendZeroOutputDump("first line\n")
	AppendZeroOutputDump("second line\n")
	b, err := os.ReadFile(log)
	if err != nil {
		t.Fatalf("read dump: %v", err)
	}
	lines := strings.Count(strings.TrimSpace(string(b)), "\n") + 1
	if lines != 2 {
		t.Fatalf("dump lines = %d, want 2: %q", lines, b)
	}

	SetZeroOutputDump(false, log)
	AppendZeroOutputDump("opted-out line\n")
	b, err = os.ReadFile(log)
	if err != nil {
		t.Fatalf("read dump: %v", err)
	}
	if strings.Contains(string(b), "opted-out line") {
		t.Fatalf("append happened after opt-out: %q", b)
	}
}
