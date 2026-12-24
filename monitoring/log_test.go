package monitoring

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestOperationalLogs(t *testing.T) {
	t.Setenv("QUMINE_LOG_FORMAT", "")
	t.Setenv("QUMINE_LOG_LEVEL", "")
	t.Setenv("QUMINE_DEBUG", "")
	var buf bytes.Buffer
	log, err := Logger(&buf, "qumine-agent")
	if err != nil {
		t.Fatal(err)
	}
	log.Debug("hidden")
	log.With("url", "https://user:secret@example.org/file").Warn("download failed", "err", errors.New("GET https://example.org/private?signature=secret: timeout"))
	var record map[string]any
	if err := json.Unmarshal(buf.Bytes(), &record); err != nil || record["level"] != "WARN" || record["component"] != "qumine-agent" || strings.Contains(buf.String(), "secret") || strings.Contains(buf.String(), "private") {
		t.Fatalf("unexpected operational log %s", buf.String())
	}
	buf.Reset()
	t.Setenv("QUMINE_LOG_FORMAT", "text")
	t.Setenv("QUMINE_DEBUG", "1")
	log, err = Logger(&buf, "qumine-mirror")
	if err != nil {
		t.Fatal(err)
	}
	log.Debug("visible")
	if !strings.Contains(buf.String(), "level=DEBUG") {
		t.Fatal(buf.String())
	}
}
