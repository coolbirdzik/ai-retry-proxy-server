package main

import (
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"sync"
	"time"
)

const (
	maxLogFileSize = 10 * 1024 * 1024 // 10 MB
	maxBodyCapture = 64 * 1024        // cap for request body capture
)

// RequestLogger writes HTTP request/response pairs to a temp file.
// When the file exceeds 10 MB it is truncated and reused from the beginning.
type RequestLogger struct {
	mu   sync.Mutex
	file *os.File
	size int64
	path string
}

func newRequestLogger() (*RequestLogger, error) {
	f, err := os.OpenFile("requests.log", os.O_CREATE|os.O_RDWR, 0644)
	if err != nil {
		return nil, fmt.Errorf("open log file: %w", err)
	}
	// Start appending at the end of any existing content.
	size, _ := f.Seek(0, io.SeekEnd)
	rl := &RequestLogger{file: f, path: f.Name(), size: size}
	slog.Info("request log file", "path", f.Name())
	return rl, nil
}

func (rl *RequestLogger) Path() string { return rl.path }

// write appends data to the file, truncating first if the 10 MB limit is hit.
func (rl *RequestLogger) write(data []byte) {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	if rl.size+int64(len(data)) > maxLogFileSize {
		rl.file.Truncate(0) //nolint:errcheck
		rl.file.Seek(0, 0)  //nolint:errcheck
		rl.size = 0
		fmt.Fprintf(rl.file, "─── log truncated at %s (10 MB limit) ───\n\n",
			time.Now().Format(time.RFC3339))
	}

	n, _ := rl.file.Write(data)
	rl.size += int64(n)
}

// LogRequest writes the outgoing upstream request to the log file.
func (rl *RequestLogger) LogRequest(method, upstreamURL string, headers http.Header, body []byte) {
	var buf bytes.Buffer

	fmt.Fprintf(&buf, "════ REQUEST  %s ════\n", time.Now().Format(time.RFC3339))
	fmt.Fprintf(&buf, "%s %s\n", method, upstreamURL)
	writeHeaders(&buf, headers)

	if len(body) > 0 {
		buf.WriteByte('\n')
		if len(body) > maxBodyCapture {
			buf.Write(body[:maxBodyCapture])
			fmt.Fprintf(&buf, "\n... (%d bytes truncated)\n", len(body)-maxBodyCapture)
		} else {
			buf.Write(body)
		}
	}
	buf.WriteString("\n\n")

	rl.write(buf.Bytes())
}

// LogResponse writes the upstream response to the log file.
func (rl *RequestLogger) LogResponse(status int, headers http.Header, body []byte) {
	var buf bytes.Buffer

	fmt.Fprintf(&buf, "════ RESPONSE %s ════\n", time.Now().Format(time.RFC3339))
	fmt.Fprintf(&buf, "%d %s\n", status, http.StatusText(status))
	writeHeaders(&buf, headers)

	if len(body) > 0 {
		buf.WriteByte('\n')
		buf.Write(body)
	}
	buf.WriteString("\n\n")

	rl.write(buf.Bytes())
}

func writeHeaders(w io.Writer, h http.Header) {
	for key, values := range h {
		for _, v := range values {
			fmt.Fprintf(w, "%s: %s\n", key, v)
		}
	}
}
