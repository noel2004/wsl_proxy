package logging

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"sync"

	"golang.org/x/sys/windows/registry"
	"golang.org/x/sys/windows/svc/eventlog"
)

type eventState struct {
	mu     sync.Mutex
	buffer bytes.Buffer
	log    eventWriter
}

// eventWriter isolates severity mapping from registry/admin privileges in tests.
type eventWriter interface {
	Info(uint32, string) error
	Warning(uint32, string) error
	Error(uint32, string) error
}
type eventHandler struct {
	state *eventState
	json  slog.Handler
}

func openEventLog(source string, opts *slog.HandlerOptions) (slog.Handler, io.Closer, error) {
	// RegisterEventSource itself accepts unregistered names, yielding records
	// without readable messages. Require the installer to register the source.
	key, err := registry.OpenKey(registry.LOCAL_MACHINE,
		`SYSTEM\CurrentControlSet\Services\EventLog\Application\`+source, registry.QUERY_VALUE)
	if err != nil {
		return nil, nil, fmt.Errorf("Event Log source %q unavailable; run -install-service as Administrator: %w", source, err)
	}
	key.Close()
	log, err := eventlog.Open(source)
	if err != nil {
		return nil, nil, err
	}
	state := &eventState{log: log}
	return &eventHandler{state, slog.NewJSONHandler(&state.buffer, opts)}, log, nil
}
func (h *eventHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.json.Enabled(ctx, level)
}
func (h *eventHandler) Handle(ctx context.Context, r slog.Record) error {
	h.state.mu.Lock()
	defer h.state.mu.Unlock()
	h.state.buffer.Reset()
	if err := h.json.Handle(ctx, r); err != nil {
		return err
	}
	message := h.state.buffer.String()
	// EventCreate's message resource supports IDs 1–1000. Keep severity IDs
	// stable; the JSON event/reason fields identify individual lifecycle events.
	switch {
	case r.Level >= slog.LevelError:
		return h.state.log.Error(3, message)
	case r.Level >= slog.LevelWarn:
		return h.state.log.Warning(2, message)
	default:
		return h.state.log.Info(1, message)
	}
}
func (h *eventHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &eventHandler{h.state, h.json.WithAttrs(attrs)}
}
func (h *eventHandler) WithGroup(name string) slog.Handler {
	return &eventHandler{h.state, h.json.WithGroup(name)}
}
