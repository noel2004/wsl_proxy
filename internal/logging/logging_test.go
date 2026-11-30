package logging

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestFileAndConsoleLevelsAndConcurrentAttributes(t *testing.T) {
	dir := t.TempDir()
	var console bytes.Buffer
	logger, closeLogs, err := Open(Config{Output: "console,file", Directory: dir, Source: "test", Level: slog.LevelWarn}, &console)
	if err != nil {
		t.Fatal(err)
	}
	logger.Info("filtered")
	var workers sync.WaitGroup
	for i := range 20 {
		workers.Go(func() { logger.With("session", i).WithGroup("cause").Warn("disconnected", "reason", "timeout") })
	}
	workers.Wait()
	if err := closeLogs(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "test.log"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 20 || strings.Count(console.String(), "level=WARN") != 20 || strings.Contains(console.String(), "filtered") {
		t.Fatalf("unexpected records: %s", data)
	}
	for _, line := range lines {
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatal(err)
		}
		if record["level"] != "WARN" || record["cause"].(map[string]any)["reason"] != "timeout" {
			t.Fatalf("attributes lost: %v", record)
		}
	}
}

func TestRotationAndAppend(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.log")
	writer, err := openRotatingFile(path, 5)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 6 {
		if _, err := fmt.Fprintf(writer, "%04d\n", i); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	for suffix, want := range map[string]string{"": "0005\n", ".1": "0004\n", ".2": "0003\n", ".3": "0002\n"} {
		data, err := os.ReadFile(path + suffix)
		if err != nil || string(data) != want {
			t.Fatalf("%s = %q, %v", suffix, data, err)
		}
	}
	writer, err = openRotatingFile(path, 10)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = writer.Write([]byte("next\n")); err != nil {
		t.Fatal(err)
	}
	writer.Close()
	data, _ := os.ReadFile(path)
	if string(data) != "0005\nnext\n" {
		t.Fatalf("did not append: %q", data)
	}
}

func TestInvalidDestinationAndFileFailure(t *testing.T) {
	for _, cfg := range []Config{
		{Output: "file", Source: "test"}, {Output: "unknown", Source: "test"},
		{Output: "console,console", Source: "test"}, {Output: "console", Directory: "unused", Source: "test"},
	} {
		if _, _, err := Open(cfg, io.Discard); err == nil {
			t.Fatalf("accepted %+v", cfg)
		}
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "test.log"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Open(Config{Output: "file", Directory: filepath.Join(dir, "test.log"), Source: "test"}, io.Discard); err == nil {
		t.Fatal("accepted non-directory")
	}
}
