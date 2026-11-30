package server

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/noel2004/wsl_proxy/internal/transport"
)

// silentSocket models a disappeared client without closing its UDP socket or
// sending RESET. The real server must time out and release blocked target I/O.
type silentSocket struct {
	net.PacketConn
	silent atomic.Bool
}

func (s *silentSocket) WriteTo(p []byte, peer net.Addr) (int, error) {
	if s.silent.Load() {
		return len(p), nil
	}
	return s.PacketConn.WriteTo(p, peer)
}

type eventCollector chan map[string]any

func (c eventCollector) Write(p []byte) (int, error) {
	var record map[string]any
	if err := json.Unmarshal(p, &record); err != nil {
		return 0, err
	}
	c <- record
	return len(p), nil
}

func TestSilentClientLogsTimeoutAndReleasesBlockedTarget(t *testing.T) {
	events := make(eventCollector, 16)
	target := &blockedTarget{closed: make(chan struct{}), writing: make(chan struct{})}
	cfg := DefaultConfig()
	cfg.Logger = slog.New(slog.NewJSONHandler(events, nil))
	cfg.Targets = map[string]OpenFunc{"blocked": func(context.Context) (io.ReadWriteCloser, error) { return target, nil }}
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	tcfg := transport.DefaultConfig()
	tcfg.KeepaliveInterval = 50 * time.Millisecond
	tcfg.ReceiveIdleTimeout = 500 * time.Millisecond
	listener, err := transport.Listen("127.0.0.1:0", tcfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Serve(ctx, listener) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	socket := &silentSocket{PacketConn: pc}
	conn, err := transport.DialPacket(ctx, socket, listener.Addr(), "blocked", tcfg)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte("private application payload")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-target.writing:
	case <-time.After(3 * time.Second):
		t.Fatal("target never received request")
	}
	socket.silent.Store(true)
	var connected map[string]any
	for {
		select {
		case event := <-events:
			switch event["event"] {
			case "connection_opened":
				connected = event
			case "connection_closed":
				if event["level"] != "WARN" || event["reason"] != "peer_idle_timeout" || event["error"] != transport.ErrIdleTimeout.Error() {
					t.Fatalf("lost transport failure: %v", event)
				}
				if connected == nil || connected["session"] != event["session"] || event["peer"] == nil || event["target"] != "blocked" {
					t.Fatalf("missing connection correlation: %v / %v", connected, event)
				}
				select {
				case <-target.closed:
				default:
					t.Fatal("logged disconnect before releasing target")
				}
				return
			}
		case <-time.After(3 * time.Second):
			t.Fatal("no disconnect event for silent peer")
		}
	}
}
