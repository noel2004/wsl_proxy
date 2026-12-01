// Package logging builds concurrent structured event sinks. It records metadata,
// never stream payloads. Callers must stop logging before closing the sinks.
package logging

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// Config selects one or more comma-separated destinations. File logs are JSON
// lines in WSLProxy.log, bounded to 10 MiB per file with three backups.
type Config struct {
	Output, Directory string
	Level             slog.Level
}

// Validate checks sink selection before creating files.
func (c Config) Validate() error {
	seen := map[string]bool{}
	for _, output := range strings.Split(c.Output, ",") {
		if seen[output] {
			return fmt.Errorf("duplicate log output %q", output)
		}
		seen[output] = true
		switch output {
		case "console", "eventlog":
		case "file":
			if c.Directory == "" {
				return errors.New("file output requires -log-dir")
			}
		default:
			return fmt.Errorf("unknown log output %q (use console,file,eventlog)", output)
		}
	}
	if c.Directory != "" && !seen["file"] {
		return errors.New("-log-dir requires file in -log-output")
	}
	return nil
}

// Open returns a logger and a function to close its outputs after logging stops.
// A setup failure closes earlier outputs. Runtime write errors go to stderr.
func Open(c Config, stderr io.Writer) (*slog.Logger, func() error, error) {
	if err := c.Validate(); err != nil {
		return nil, nil, err
	}
	stderr = &lockedWriter{writer: stderr}
	var closers []io.Closer
	closeLogs := func() error {
		var errs []error
		for _, closer := range closers {
			errs = append(errs, closer.Close())
		}
		return errors.Join(errs...)
	}
	h := &multiHandler{fallback: stderr}
	opts := &slog.HandlerOptions{Level: c.Level}
	for _, output := range strings.Split(c.Output, ",") {
		switch output {
		case "console":
			h.handlers = append(h.handlers, slog.NewTextHandler(stderr, opts))
		case "file":
			writer, err := openRotatingFile(filepath.Join(c.Directory, "WSLProxy.log"), 10<<20)
			if err != nil {
				return nil, nil, errors.Join(err, closeLogs())
			}
			h.handlers = append(h.handlers, slog.NewJSONHandler(writer, opts))
			closers = append(closers, writer)
		case "eventlog":
			handler, closer, err := openEventLog(opts)
			if err != nil {
				return nil, nil, errors.Join(err, closeLogs())
			}
			h.handlers = append(h.handlers, handler)
			closers = append(closers, closer)
		}
	}
	return slog.New(h), closeLogs, nil
}

type multiHandler struct {
	handlers []slog.Handler
	fallback io.Writer
}

type lockedWriter struct {
	mu     sync.Mutex
	writer io.Writer
}

func (w *lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.writer.Write(p)
}

func (h *multiHandler) Enabled(ctx context.Context, level slog.Level) bool {
	for _, child := range h.handlers {
		if child.Enabled(ctx, level) {
			return true
		}
	}
	return false
}
func (h *multiHandler) Handle(ctx context.Context, r slog.Record) error {
	var errs []error
	for _, child := range h.handlers {
		if child.Enabled(ctx, r.Level) {
			errs = append(errs, child.Handle(ctx, r.Clone()))
		}
	}
	if err := errors.Join(errs...); err != nil {
		// slog discards Handler errors. Report explicitly without recursively
		// invoking the failed sink.
		fmt.Fprintf(h.fallback, "log output failed: %v\n", err)
		return err
	}
	return nil
}
func (h *multiHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	next := &multiHandler{fallback: h.fallback}
	for _, child := range h.handlers {
		next.handlers = append(next.handlers, child.WithAttrs(attrs))
	}
	return next
}
func (h *multiHandler) WithGroup(name string) slog.Handler {
	next := &multiHandler{fallback: h.fallback}
	for _, child := range h.handlers {
		next.handlers = append(next.handlers, child.WithGroup(name))
	}
	return next
}

// rotatingFile serializes append/rotation. Retained disk usage is about 40 MiB
// per instance (one oversized record may exceed the per-file threshold).
type rotatingFile struct {
	mu          sync.Mutex
	path        string
	file        *os.File
	size, limit int64
}

func openRotatingFile(path string, limit int64) (*rotatingFile, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	w := &rotatingFile{path: path, limit: limit}
	if err := w.open(); err != nil {
		return nil, err
	}
	return w, nil
}
func (w *rotatingFile) open() error {
	f, err := os.OpenFile(w.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return err
	}
	w.file, w.size = f, info.Size()
	return nil
}
func (w *rotatingFile) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.file == nil {
		return 0, os.ErrClosed
	}
	if w.size > 0 && w.size+int64(len(p)) > w.limit {
		if err := w.file.Close(); err != nil {
			w.file = nil
			return 0, err
		}
		w.file = nil
		if err := os.Remove(w.path + ".3"); err != nil && !errors.Is(err, os.ErrNotExist) {
			return 0, err
		}
		for i := 2; i >= 0; i-- {
			src := w.path
			if i > 0 {
				src += fmt.Sprintf(".%d", i)
			}
			if err := os.Rename(src, fmt.Sprintf("%s.%d", w.path, i+1)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return 0, err
			}
		}
		if err := w.open(); err != nil {
			return 0, err
		}
	}
	n, err := w.file.Write(p)
	w.size += int64(n)
	return n, err
}
func (w *rotatingFile) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.file == nil {
		return nil
	}
	err := w.file.Close()
	w.file = nil
	return err
}
