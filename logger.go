package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"time"
)

// ANSI color codes
const (
	colorReset  = "\033[0m"
	colorRed    = "\033[31m"
	colorGreen  = "\033[32m"
	colorYellow = "\033[33m"
	colorCyan   = "\033[36m"
	colorGray   = "\033[90m"
	colorBold   = "\033[1m"
)

// colorHandler is a slog.Handler that writes colored, human-readable log lines.
//
//	DEBUG  →  gray
//	INFO   →  green
//	WARN   →  yellow
//	ERROR  →  red
type colorHandler struct {
	out   io.Writer
	level slog.Level
	mu    sync.Mutex
}

func newColorHandler(out io.Writer, level slog.Level) slog.Handler {
	return &colorHandler{out: out, level: level}
}

func (h *colorHandler) Enabled(_ context.Context, l slog.Level) bool {
	return l >= h.level
}

func (h *colorHandler) Handle(_ context.Context, r slog.Record) error {
	// Pick color and label based on level.
	var levelColor, levelLabel string
	switch {
	case r.Level >= slog.LevelError:
		levelColor = colorRed
		levelLabel = "ERR"
	case r.Level >= slog.LevelWarn:
		levelColor = colorYellow
		levelLabel = "WRN"
	case r.Level >= slog.LevelInfo:
		levelColor = colorGreen
		levelLabel = "INF"
	default:
		levelColor = colorGray
		levelLabel = "DBG"
	}

	var buf bytes.Buffer

	// Timestamp
	fmt.Fprintf(&buf, "%s%s%s ",
		colorGray,
		r.Time.Format(time.TimeOnly),
		colorReset,
	)

	// Level badge
	fmt.Fprintf(&buf, "%s%s%s%s ",
		colorBold, levelColor, levelLabel, colorReset,
	)

	// Message
	fmt.Fprintf(&buf, "%s%s%s",
		levelColor, r.Message, colorReset,
	)

	// Key=value attributes
	r.Attrs(func(a slog.Attr) bool {
		fmt.Fprintf(&buf, " %s%s%s=%s%v%s",
			colorCyan, a.Key, colorReset,
			colorGray, a.Value, colorReset,
		)
		return true
	})

	buf.WriteByte('\n')

	h.mu.Lock()
	defer h.mu.Unlock()
	_, err := h.out.Write(buf.Bytes())
	return err
}

func (h *colorHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	// Simple implementation: ignore pre-set attrs (not needed for this use case).
	return h
}

func (h *colorHandler) WithGroup(name string) slog.Handler {
	return h
}
