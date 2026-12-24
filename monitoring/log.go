package monitoring

import (
	"errors"
	"io"
	"log/slog"
	"os"
	"regexp"
	"strings"
)

// A failed download can wrap a signed URL inside several layers of errors.
// Omit the whole URL, including any path credentials, from operational logs.
var urlPattern = regexp.MustCompile(`(?i)https?://[^[:space:]"<>]+`)

func redact(_ []string, a slog.Attr) slog.Attr {
	var text string
	if err, ok := a.Value.Any().(error); ok {
		text = err.Error()
	} else if a.Value.Kind() == slog.KindString {
		text = a.Value.String()
	} else {
		return a
	}
	if strings.Contains(text, "://") {
		a.Value = slog.StringValue(urlPattern.ReplaceAllString(text, "[redacted URL]"))
	}
	return a
}

func Logger(w io.Writer, component string) (*slog.Logger, error) {
	level := slog.LevelInfo
	switch strings.ToLower(os.Getenv("QUMINE_LOG_LEVEL")) {
	case "":
		if os.Getenv("QUMINE_DEBUG") != "" {
			level = slog.LevelDebug
		}
	case "debug":
		level = slog.LevelDebug
	case "info":
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	default:
		return nil, errors.New("QUMINE_LOG_LEVEL must be debug, info, warn or error")
	}
	opts := &slog.HandlerOptions{Level: level, ReplaceAttr: redact}
	var h slog.Handler
	switch strings.ToLower(os.Getenv("QUMINE_LOG_FORMAT")) {
	case "", "json":
		h = slog.NewJSONHandler(w, opts)
	case "text":
		h = slog.NewTextHandler(w, opts)
	default:
		return nil, errors.New("QUMINE_LOG_FORMAT must be json or text")
	}
	return slog.New(h).With("component", component), nil
}
