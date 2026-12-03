package logging

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func records(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("not one JSON object per line: %q: %v", line, err)
		}
		out = append(out, m)
	}
	return out
}

// allowed mirrors additionalProperties: false in log-event-v1.schema.json.
var allowed = map[string]bool{
	"schema_version": true, "timestamp": true, "level": true, "service": true, "logger": true,
	"message": true, "event": true, "context": true, "source": true, "exception": true,
}

func TestRecordsMatchSchemaV1(t *testing.T) {
	var buf bytes.Buffer
	log := New(&buf, "root_addons_manager", "addons", slog.LevelDebug)
	log.Debug("debug record")
	log.With("addon_id", "x").Info("Addon installed", "version", "1.0.0")
	log.Warn("Key not loaded yet", "error", errors.New("connection refused"))
	log.Log(t.Context(), LevelCritical, "critical record")

	recs := records(t, &buf)
	if len(recs) != 4 {
		t.Fatalf("got %d records", len(recs))
	}
	wantLevels := []string{"debug", "info", "warning", "critical"}
	for i, r := range recs {
		for k := range r {
			if !allowed[k] {
				t.Errorf("record %d: field %q is not in the schema", i, k)
			}
		}
		if r["schema_version"] != float64(1) || r["service"] != "root_addons_manager" || r["logger"] != "addons" {
			t.Errorf("record %d: header %v", i, r)
		}
		if r["level"] != wantLevels[i] {
			t.Errorf("record %d: level %v, want %s", i, r["level"], wantLevels[i])
		}
		ts, _ := r["timestamp"].(string)
		if parsed, err := time.Parse(time.RFC3339Nano, ts); err != nil || !strings.HasSuffix(ts, "Z") || parsed.IsZero() {
			t.Errorf("record %d: timestamp %q", i, ts)
		}
		if _, ok := r["message"].(string); !ok {
			t.Errorf("record %d: message %v", i, r["message"])
		}
		src, hasSource := r["source"].(map[string]any)
		if wantSource := i >= 2; hasSource != wantSource {
			t.Errorf("record %d: source present=%t, want %t", i, hasSource, wantSource)
		}
		if hasSource && (src["file"] == "" || src["function"] == "" || src["line"].(float64) < 1) {
			t.Errorf("record %d: source %v", i, src)
		}
	}
	if _, ok := recs[0]["context"]; ok {
		t.Errorf("empty context should be left out: %v", recs[0])
	}
	ctx, _ := recs[1]["context"].(map[string]any)
	if ctx["addon_id"] != "x" || ctx["version"] != "1.0.0" {
		t.Errorf("context %v", recs[1]["context"])
	}
	if c, _ := recs[2]["context"].(map[string]any); c["error"] != "connection refused" {
		t.Errorf("context %v", recs[2]["context"])
	}
}

func TestLevelFiltering(t *testing.T) {
	var buf bytes.Buffer
	log := New(&buf, "s", "l", slog.LevelWarn)
	log.Info("dropped")
	log.Warn("kept")
	if recs := records(t, &buf); len(recs) != 1 || recs[0]["message"] != "kept" {
		t.Errorf("%v", recs)
	}
}

func TestParseLevel(t *testing.T) {
	for in, want := range map[string]slog.Level{
		"debug": slog.LevelDebug, "INFO": slog.LevelInfo, "Warn": slog.LevelWarn, "WARNING": slog.LevelWarn,
		"error": slog.LevelError, "FATAL": LevelCritical, "critical": LevelCritical,
	} {
		if got, ok := ParseLevel(in); !ok || got != want {
			t.Errorf("ParseLevel(%q) = %v, %t", in, got, ok)
		}
	}
	if got, ok := ParseLevel("loud"); ok || got != slog.LevelInfo {
		t.Errorf("ParseLevel(loud) = %v, %t", got, ok)
	}
}
