package agent

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/noel2004/wsl_proxy/internal/server"
	"github.com/noel2004/wsl_proxy/internal/transport"
)

func startBridge(t *testing.T, cfg Config) (*Socket, context.CancelFunc, <-chan error) {
	t.Helper()
	socket, err := Listen(filepath.Join(privateTestDir(t), "agent.sock"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, socket, cfg) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(3 * time.Second):
			t.Error("bridge shutdown blocked")
		}
	})
	return socket, cancel, done
}

func localClient(t *testing.T, path string) *net.UnixConn {
	t.Helper()
	c, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	c.SetDeadline(time.Now().Add(3 * time.Second))
	t.Cleanup(func() { c.Close() })
	return c
}

func TestConcurrentClientsAndRemoteEOF(t *testing.T) {
	listener, err := transport.Listen("127.0.0.1:0", transport.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	cfg := DefaultConfig()
	cfg.Server = listener.Addr().String()
	socket, _, _ := startBridge(t, cfg)
	const count = 4
	var clients sync.WaitGroup
	for i := range count {
		clients.Go(func() {
			c := localClient(t, socket.Path)
			payload := bytes.Repeat([]byte{byte(i), 0, 1, 2}, 32768)
			if _, err := c.Write(payload); err != nil {
				t.Error(err)
				return
			}
			got, err := io.ReadAll(c)
			if err != nil || !bytes.Equal(got, payload) {
				t.Errorf("client %d reply: bytes=%d error=%v", i, len(got), err)
			}
		})
	}
	var upstream sync.WaitGroup
	for range count {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		c, err := listener.AcceptContext(ctx)
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		upstream.Go(func() {
			defer c.Close()
			c.SetDeadline(time.Now().Add(3 * time.Second))
			if c.Target() != cfg.Target {
				t.Errorf("target = %q", c.Target())
			}
			request := make([]byte, 128<<10)
			if _, err := io.ReadFull(c, request); err != nil {
				t.Error(err)
				return
			}
			if _, err := c.Write(request); err != nil {
				t.Error(err)
				return
			}
			if err := c.CloseWrite(); err != nil {
				t.Error(err)
				return
			}
			// Keep transport alive until the bridge has consumed the full reply.
			select {
			case <-c.Done():
			case <-time.After(3 * time.Second):
				t.Error("remote EOF left upstream alive")
			}
		})
	}
	clients.Wait()
	upstream.Wait()
}

func TestShutdownClosesBlockedLocalAndUpstream(t *testing.T) {
	listener, err := transport.Listen("127.0.0.1:0", transport.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	cfg := DefaultConfig()
	cfg.Server = listener.Addr().String()
	socket, cancel, _ := startBridge(t, cfg)
	c := localClient(t, socket.Path)
	ctx, stop := context.WithTimeout(context.Background(), 3*time.Second)
	defer stop()
	upstream, err := listener.AcceptContext(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer upstream.Close()
	// Accept can precede the client's receipt of OPENED. Establish application
	// traffic before cancellation so this exercises an active forwarding stream,
	// not an interrupted handshake (whose remote state expires by idle timeout).
	upstream.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := c.Write([]byte{1}); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(upstream, make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	cancel()
	if _, err := c.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("local not closed: %v", err)
	}
	select {
	case <-upstream.Done():
	case <-ctx.Done():
		t.Fatal("upstream survived shutdown")
	}
}

func TestUnavailableTargetClosesLocal(t *testing.T) {
	cfg := server.DefaultConfig()
	cfg.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg.Targets = map[string]server.OpenFunc{"ssh-agent": func(context.Context) (io.ReadWriteCloser, error) { return nil, errors.New("fixture unavailable") }}
	s, _ := server.New(cfg)
	listener, err := transport.Listen("127.0.0.1:0", transport.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Serve(ctx, listener) }()
	defer func() { cancel(); <-done }()
	bridge := DefaultConfig()
	bridge.Server = listener.Addr().String()
	socket, _, _ := startBridge(t, bridge)
	c := localClient(t, socket.Path)
	if _, err := c.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("target failure not propagated: %v", err)
	}
}

func TestAdmissionAndCancelPendingDial(t *testing.T) {
	// This real UDP socket discards requests by never reading them, making the
	// first connection stay in opening without consuming an ephemeral port race.
	blackhole, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer blackhole.Close()
	cfg := DefaultConfig()
	cfg.Server = blackhole.LocalAddr().String()
	cfg.MaxSessions = 1
	socket, cancel, _ := startBridge(t, cfg)
	first := localClient(t, socket.Path)
	second := localClient(t, socket.Path)
	// Unix accepts are FIFO; the first consumes the sole slot before the second.
	if _, err := second.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("overload: %v", err)
	}
	cancel()
	if _, err := first.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("pending dial not cancelled: %v", err)
	}
}

func TestPrivateSocketCleanupAndExistingPath(t *testing.T) {
	socket, err := Listen("")
	if err != nil {
		t.Fatal(err)
	}
	defer socket.Close()
	for path, mode := range map[string]os.FileMode{socket.Path: 0600, socket.Directory: 0700} {
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != mode {
			t.Fatalf("%s permissions: %v %v", path, info, err)
		}
	}
	if _, err := Listen(socket.Path); err == nil {
		t.Fatal("replaced live socket")
	}
	if err := socket.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(socket.Directory); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("private directory remains: %v", err)
	}
	path := filepath.Join(privateTestDir(t), "agent.sock")
	if err := os.WriteFile(path, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Listen(path); err == nil {
		t.Fatal("replaced regular file")
	}
	data, _ := os.ReadFile(path)
	if string(data) != "keep" {
		t.Fatal("existing file modified")
	}
}

func TestCleanupPreservesReplacementAndRejectsPublicDirectory(t *testing.T) {
	dir := privateTestDir(t)
	socket, err := Listen(filepath.Join(dir, "agent.sock"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(socket.Path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(socket.Path, []byte("replacement"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := socket.Close(); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(socket.Path)
	if string(data) != "replacement" {
		t.Fatal("cleanup deleted replacement")
	}
	if err := os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := Listen(filepath.Join(dir, "public.sock")); err == nil {
		t.Fatal("accepted nonprivate directory")
	}
}

func privateTestDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	return dir
}
