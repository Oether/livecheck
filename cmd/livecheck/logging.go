package main

import (
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"
)

const (
	envLogLevel  = "LIVECHECK_LOG_LEVEL"
	envLogFormat = "LIVECHECK_LOG_FORMAT"

	// levelOff sits above every slog level so nothing is emitted.
	levelOff = slog.Level(100)
)

func parseLevel(value string) (slog.Level, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "debug":
		return slog.LevelDebug, nil
	case "", "info":
		return slog.LevelInfo, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	case "off", "none":
		return levelOff, nil
	}
	return 0, fmt.Errorf("%s must be one of debug, info, warn, error, off; got %q", envLogLevel, value)
}

func newLogger(w io.Writer, level slog.Level, format string) (*slog.Logger, error) {
	options := &slog.HandlerOptions{
		Level: level,
		ReplaceAttr: func(groups []string, attr slog.Attr) slog.Attr {
			if len(groups) > 0 {
				return attr
			}
			if attr.Key == slog.TimeKey {
				attr.Value = slog.StringValue(attr.Value.Time().UTC().Format(time.RFC3339Nano))
			}
			return attr
		},
	}
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "", "json":
		return slog.New(slog.NewJSONHandler(w, options)), nil
	case "text":
		return slog.New(slog.NewTextHandler(w, options)), nil
	}
	return nil, fmt.Errorf("%s must be json or text; got %q", envLogFormat, format)
}

func loggerFromEnv(getenv func(string) string, w io.Writer) (*slog.Logger, error) {
	level, err := parseLevel(getenv(envLogLevel))
	if err != nil {
		return nil, err
	}
	return newLogger(w, level, getenv(envLogFormat))
}
