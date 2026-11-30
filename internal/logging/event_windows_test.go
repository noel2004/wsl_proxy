package logging

import (
	"encoding/json"
	"log/slog"
	"testing"
)

type recordedEvent struct {
	severity string
	id       uint32
	message  string
}
type eventRecorder struct{ events []recordedEvent }

func (r *eventRecorder) Info(id uint32, msg string) error {
	r.events = append(r.events, recordedEvent{"info", id, msg})
	return nil
}
func (r *eventRecorder) Warning(id uint32, msg string) error {
	r.events = append(r.events, recordedEvent{"warn", id, msg})
	return nil
}
func (r *eventRecorder) Error(id uint32, msg string) error {
	r.events = append(r.events, recordedEvent{"error", id, msg})
	return nil
}

func TestEventLogSeverityAndStructuredRecords(t *testing.T) {
	recorder := &eventRecorder{}
	state := &eventState{log: recorder}
	logger := slog.New(&eventHandler{state, slog.NewJSONHandler(&state.buffer, &slog.HandlerOptions{Level: slog.LevelDebug})}).With("session", 7).WithGroup("detail")
	logger.Debug("diagnostic", "event", "target_opened")
	logger.Info("connected", "event", "connection_opened")
	logger.Warn("timeout", "event", "connection_closed")
	logger.Error("bind failed", "event", "listen_failed")
	if len(recorder.events) != 4 {
		t.Fatal(recorder.events)
	}
	for i, want := range []struct {
		severity string
		id       uint32
	}{{"info", 1}, {"info", 1}, {"warn", 2}, {"error", 3}} {
		event := recorder.events[i]
		if event.severity != want.severity || event.id != want.id {
			t.Fatalf("wrong Windows severity: %+v", event)
		}
		var record map[string]any
		if err := json.Unmarshal([]byte(event.message), &record); err != nil {
			t.Fatal(err)
		}
		if record["session"] != float64(7) || record["detail"].(map[string]any)["event"] == nil {
			t.Fatalf("metadata lost: %s", event.message)
		}
	}
}
