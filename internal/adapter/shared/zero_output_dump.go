// TEMP DIAGNOSTIC: zero-output guard attribution (commandcode-zero-output.log).
// When the zero-output guard fires, this observer reconstructs the STRUCTURE
// of the upstream stream — field presence, counters, and bounded shape
// summaries — without ever recording payload text, so the operator can decide
// whether the upstream billed-but-never-delivered content or delivered it in
// a shape the adapters do not recognize. Remove together with the guard
// attribution plumbing once that question is settled (see toolargs_dump.go
// for the same precedent).
package shared

import (
	"bytes"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/tidwall/gjson"
)

// DefaultZeroOutputDumpFile is the log appended to when the dump is enabled;
// it resolves next to the host binary unless an explicit path is set.
const DefaultZeroOutputDumpFile = "commandcode-zero-output.log"

// zeroOutputRingFrames bounds the per-record trailing frame shapes.
const zeroOutputRingFrames = 8

var (
	zeroOutputDumpOn     atomic.Bool
	zeroOutputDumpPathMu sync.Mutex
	zeroOutputDumpPath   string
)

// SetZeroOutputDump flips the zero-output attribution dump. An empty path
// re-resolves next to the host binary directory on the first append.
func SetZeroOutputDump(on bool, path string) {
	zeroOutputDumpPathMu.Lock()
	defer zeroOutputDumpPathMu.Unlock()
	zeroOutputDumpOn.Store(on)
	zeroOutputDumpPath = path
}

// ZeroOutputDumpEnabled reports whether the dump sink is active; the stream
// pump short-circuits the observer on it so disabled streams pay nothing.
func ZeroOutputDumpEnabled() bool {
	return zeroOutputDumpOn.Load()
}

// AppendZeroOutputDump writes one pre-formatted diagnostic line to the dump
// file, no-op when the dump is disabled or the file cannot be opened.
func AppendZeroOutputDump(line string) {
	zeroOutputDumpPathMu.Lock()
	defer zeroOutputDumpPathMu.Unlock()
	if !zeroOutputDumpOn.Load() {
		return
	}
	path := zeroOutputDumpPath
	if path == "" {
		path = filepath.Join(filepath.Dir(os.Args[0]), DefaultZeroOutputDumpFile)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.WriteString(line)
}

// ZeroOutputObserver accumulates STRUCTURAL evidence from raw upstream
// payloads: per-field presence counters in chat deltas, usage/finish
// accounting, and a bounded ring of trailing frame shapes. Values are never
// embedded in shapes — lengths and type/field names only. Call Observe from a
// single goroutine (the stream pump), then read the summary after the loop.
type ZeroOutputObserver struct {
	frames   int
	bytes    int64
	counters map[string]int
	ring     []string
}

// NewZeroOutputObserver returns an observer collecting shape evidence for one
// stream.
func NewZeroOutputObserver() *ZeroOutputObserver {
	return &ZeroOutputObserver{counters: make(map[string]int)}
}

// Observe feeds one raw upstream payload. SSE framing ("data:" lines) is
// split before inspection; a payload without SSE framing is inspected whole.
func (o *ZeroOutputObserver) Observe(payload []byte) {
	if o == nil {
		return
	}
	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) == 0 {
		return
	}
	o.bytes += int64(len(trimmed))
	for _, unit := range zeroOutputDataUnits(trimmed) {
		o.frames++
		o.observeUnit(unit)
	}
}

// Frames reports observed data units (upstream protocol frames).
func (o *ZeroOutputObserver) Frames() int { return o.frames }

// Bytes reports the accumulated upstream payload volume.
func (o *ZeroOutputObserver) Bytes() int64 { return o.bytes }

// Counter returns the accumulated value of one named counter (0 when absent).
func (o *ZeroOutputObserver) Counter(name string) int { return o.counters[name] }

// LastShapes returns up to limit trailing frame shape summaries, oldest last.
func (o *ZeroOutputObserver) LastShapes(limit int) []string {
	if limit <= 0 || len(o.ring) == 0 {
		return nil
	}
	start := 0
	if len(o.ring) > limit {
		start = len(o.ring) - limit
	}
	out := make([]string, len(o.ring)-start)
	copy(out, o.ring[start:])
	return out
}

// AllCounters returns a copy of the accumulated field-presence counters.
func (o *ZeroOutputObserver) AllCounters() map[string]int {
	out := make(map[string]int, len(o.counters))
	for name, n := range o.counters {
		out[name] = n
	}
	return out
}

// ZeroOutputRingCapacity reports the number of trailing frame shapes the
// observer retains for the dump record.
func ZeroOutputRingCapacity() int { return zeroOutputRingFrames }

func (o *ZeroOutputObserver) bump(name string) { o.counters[name]++ }
func (o *ZeroOutputObserver) add(name string, n int) {
	if n != 0 {
		o.counters[name] += n
	}
}

func (o *ZeroOutputObserver) note(index, size int, shape string) {
	var b strings.Builder
	b.WriteString("#")
	b.WriteString(strconv.Itoa(index))
	b.WriteString(" len=")
	b.WriteString(strconv.Itoa(size))
	b.WriteString(" ")
	b.WriteString(shape)
	o.ring = append(o.ring, b.String())
	if len(o.ring) > zeroOutputRingFrames {
		o.ring = o.ring[len(o.ring)-zeroOutputRingFrames:]
	}
}

func zeroOutputDataUnits(trimmed []byte) [][]byte {
	if !bytes.HasPrefix(trimmed, []byte("data:")) {
		return [][]byte{trimmed}
	}
	var units [][]byte
	for _, line := range bytes.Split(trimmed, []byte("\n")) {
		t := bytes.TrimSpace(line)
		if bytes.HasPrefix(t, []byte("data:")) {
			t = bytes.TrimSpace(t[len("data:"):])
		}
		if len(t) > 0 {
			units = append(units, t)
		}
	}
	if len(units) == 0 {
		units = [][]byte{trimmed}
	}
	return units
}

func (o *ZeroOutputObserver) observeUnit(unit []byte) {
	index := o.frames
	unitTrimmed := bytes.TrimSpace(unit)
	unitLen := len(unitTrimmed)
	if string(unitTrimmed) == "[DONE]" {
		o.bump("done_marker")
		o.note(index, unitLen, "done")
		return
	}
	root := gjson.Parse(string(unitTrimmed))
	if !root.IsObject() {
		o.bump("unparsed")
		o.note(index, unitLen, "unparsed")
		return
	}
	var parts []string

	if t := root.Get("type").String(); t != "" {
		parts = append(parts, "type="+t)
	}

	// Chat-completions chunk: inspect choices deltas / non-delta message /
	// finish_reason, plus top-level usage and error.
	if choices := root.Get("choices"); choices.IsArray() {
		o.add("choices", len(choices.Array()))
		for _, ch := range choices.Array() {
			if delta := ch.Get("delta"); delta.Exists() {
				fields := zeroOutputDeltaFields(o, delta)
				parts = append(parts, "delta{"+strings.Join(fields, ",")+"}")
			}
			if msg := ch.Get("message"); msg.Exists() {
				o.bump("message_field")
				if text := strings.TrimSpace(msg.Get("content").String()); text != "" {
					o.bump("message_content")
					o.add("message_content_bytes", len(text))
					parts = append(parts, "message(content)")
				} else {
					parts = append(parts, "message")
				}
			}
			if fr := strings.TrimSpace(ch.Get("finish_reason").String()); fr != "" {
				o.bump("finish_reason")
				parts = append(parts, "finish")
			}
		}
	}
	if usage := root.Get("usage"); usage.Exists() {
		o.bump("usage")
		if ct := usage.Get("completion_tokens").Int(); ct > 0 {
			o.add("usage_completion_tokens", int(ct))
			parts = append(parts, "usage(completion="+strconv.Itoa(int(ct))+")")
		} else {
			parts = append(parts, "usage")
		}
	}
	if root.Get("error").Exists() {
		o.bump("error")
		parts = append(parts, "error")
	}

	shape := "openai"
	if len(parts) == 0 {
		keys := make([]string, 0, 6)
		root.ForEach(func(k, _ gjson.Result) bool {
			if len(keys) < 6 {
				keys = append(keys, k.String())
			}
			return true
		})
		sort.Strings(keys)
		shape = "keys=" + strings.Join(keys, ",")
	} else {
		shape = shape + " " + strings.Join(parts, " ")
	}
	o.note(index, unitLen, shape)
}

// zeroOutputDeltaFields records the field-presence counters for one chat
// delta and returns the visible-capable field names it carried.
func zeroOutputDeltaFields(o *ZeroOutputObserver, delta gjson.Result) []string {
	o.bump("delta")
	var fields []string
	for _, name := range []string{"content", "reasoning_content", "reasoning", "tool_calls", "function_call", "images"} {
		f := delta.Get(name)
		if !f.Exists() {
			continue
		}
		if name == "content" || name == "reasoning_content" || name == "reasoning" {
			text := strings.TrimSpace(f.String())
			if text != "" {
				o.bump("delta_" + name)
				o.add(name+"_bytes", len(text))
				fields = append(fields, name)
			}
		} else {
			o.bump("delta_" + name)
			fields = append(fields, name)
		}
	}
	if len(fields) == 0 {
		fields = []string{"role_only"}
	}
	return fields
}
