package plugin

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"

	"commandcode-go-cliproxyapi/internal/adapter/shared"
)

// zdumpManager builds a registered manager around one scripted upstream.
func zdumpManager(t *testing.T, script streamScript) *Manager {
	m, _ := newStreamManager(t, script)
	return m
}

// The finish log MESSAGE must carry the key evidence fields inline (folding):
// some host versions drop the structured `fields` map and print only the
// message, so cause/chunks/finish_seen must survive that rendering.
func TestLogStreamFinishedMessageFoldsKeyFields(t *testing.T) {
	m, f := newStreamManager(t, streamScript{upstreamID: "up-logf", frames: []string{"data: [DONE]\n\n"}})
	m.logStreamFinished("chat", "openai", "zero_output", time.Now().Add(-2*time.Second),
		nil, nil, nil, 123, 3, shared.StreamSnapshot{FinishSeen: true}, false)
	var msg string
	var fields map[string]any
	found := false
	for _, c := range f.callsOf(pluginabi.MethodHostLog) {
		var req struct {
			Level   string         `json:"level"`
			Message string         `json:"message"`
			Fields  map[string]any `json:"fields"`
		}
		if json.Unmarshal(c.payload, &req) == nil && strings.Contains(req.Message, "commandcode stream finished") {
			msg, fields, found = req.Message, req.Fields, true
			break
		}
	}
	if !found {
		t.Fatalf("no host log call carried a stream-finished message")
	}
	for _, want := range []string{
		"commandcode stream finished",
		"cause=zero_output",
		"chunks=3",
		"bytes=123",
		"finish_seen=true",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("folded message missing %q: %q", want, msg)
		}
	}
	if got, _ := fields["cause"].(string); got != "zero_output" {
		t.Errorf("fields.cause = %v, want zero_output", fields["cause"])
	}
	if got, _ := fields["chunks"].(float64); got != 3 {
		t.Errorf("fields.chunks = %v, want 3", fields["chunks"])
	}
}

// Registering with zero-output-dump must flip the global dump sink, and
// re-registering without it must turn the sink back off (mirrors the
// debug-tool-args-dump lifecycle contract in plugin.go).
func TestZeroOutputDumpConfigWiring(t *testing.T) {
	defer shared.SetZeroOutputDump(false, "")

	if shared.ZeroOutputDumpEnabled() {
		t.Fatalf("ZeroOutputDumpEnabled default = true, want false")
	}
	if _, err := zdumpManager(t, streamScript{upstreamID: "up-zwire", frames: []string{"data: [DONE]\n\n"}}).HandleCall("plugin.register",
		lifecycleRequestBody(testValidYAML+"zero-output-dump: true\n")); err != nil {
		t.Fatalf("register with zero-output-dump: %v", err)
	}
	if !shared.ZeroOutputDumpEnabled() {
		t.Fatal("dump sink not enabled after registering zero-output-dump: true")
	}
	if _, err := zdumpManager(t, streamScript{upstreamID: "up-zwire2", frames: []string{"data: [DONE]\n\n"}}).HandleCall("plugin.register",
		lifecycleRequestBody(testValidYAML)); err != nil {
		t.Fatalf("re-register without zero-output-dump: %v", err)
	}
	if shared.ZeroOutputDumpEnabled() {
		t.Fatal("dump sink stayed enabled after re-register without the flag")
	}
}

// When the guard fires, the pump must append one structural record describing
// the upstream stream — counters and trailing shapes, no payload content —
// keyed by the downstream stream id used in the executor tests.
func TestExecuteStreamZeroOutputDumpRecordsFrameShapes(t *testing.T) {
	defer shared.SetZeroOutputDump(false, "")
	dumpPath := filepath.Join(filepath.Dir(os.Args[0]), shared.DefaultZeroOutputDumpFile)
	_ = os.Remove(dumpPath)
	defer func() {
		shared.SetZeroOutputDump(false, "")
		_ = os.Remove(dumpPath)
	}()

	m, f := newStreamManager(t, streamScript{
		upstreamID: "up-zdump",
		frames: []string{
			`data: {"id":"zd1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant"}}]}` + "\n\n",
			`data: {"id":"zd1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":0}}` + "\n\n",
			"data: [DONE]\n\n",
		},
	})
	if _, err := m.HandleCall("plugin.register",
		lifecycleRequestBody(testValidYAML+"zero-output-dump: true\n")); err != nil {
		t.Fatalf("re-register: %v", err)
	}
	resp, err := m.HandleCall("executor.execute_stream",
		execStreamReqBody("commandcode/glm-5.3", "openai", []byte(ccRequestBody), "down-zdump"))
	if err != nil {
		t.Fatalf("execute_stream: %v", err)
	}
	if env := decodeEnv(t, resp); !env.OK {
		t.Fatalf("execute_stream envelope = %+v", env.Error)
	}
	m.bridge.WaitForInFlight(5 * time.Second)
	if len(f.callsOf(pluginabi.MethodHostStreamClose)) == 0 {
		t.Fatalf("zero stream must be closed by the pump before the dump is read")
	}

	raw, err := os.ReadFile(dumpPath)
	if err != nil {
		t.Fatalf("read dump %s: %v", dumpPath, err)
	}
	zeroSeen := false
	var zeroRecord map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var rec map[string]any
		if jerr := json.Unmarshal([]byte(line), &rec); jerr != nil {
			t.Fatalf("dump line not JSON: %v (%q)", jerr, line)
		}
		if rec["downstream"] == "down-zdump" {
			zeroSeen = true
			zeroRecord = rec
		}
	}
	if !zeroSeen {
		t.Fatalf("no dump record for the zero-output stream: %s", raw)
	}
	if zeroRecord["cause"] != "zero_output" {
		t.Errorf("cause = %v, want zero_output", zeroRecord["cause"])
	}
	if zc, ok := zeroRecord["chunks"].(float64); !ok || zc < 2 {
		t.Errorf("chunks = %v, want >=2", zeroRecord["chunks"])
	}
	counters, _ := zeroRecord["counters"].(map[string]any)
	if counters == nil {
		t.Fatalf("record missing counters: %s", raw)
	}
	if got, _ := counters["finish_reason"].(float64); got != 1 {
		t.Errorf("finish_reason counter = %v, want 1", counters["finish_reason"])
	}
	for _, name := range []string{"delta_content", "delta_reasoning_content", "message_content", "usage_completion_tokens"} {
		if got, ok := counters[name].(float64); ok && got != 0 {
			t.Errorf("%s counter = %v, want 0", name, got)
		}
	}
	shapes, _ := zeroRecord["shapes"].([]any)
	if len(shapes) == 0 {
		t.Errorf("record missing trailing shapes: %s", raw)
	}
}
