package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sync"
	"time"

	"github.com/noel2004/wsl_proxy/client"
)

// DefaultServer matches the Windows CLI's loopback UDP endpoint.
const DefaultServer = "127.0.0.1:22122"

// Config fixes the Windows endpoint, target and local resource ceiling. Each
// local connection owns one client.Conn and two bounded forwarding buffers.
// ConnectTimeout limits only opening, not interactive agent approval latency.
type Config struct {
	Server, Target string
	MaxSessions    int
	ConnectTimeout time.Duration
	Logger         *slog.Logger
}

// DefaultConfig bounds active forwarding buffers to 8 MiB plus transport and OS
// buffers. Opening limits do not impose deadlines on subsequent agent requests.
func DefaultConfig() Config {
	return Config{Server: DefaultServer, Target: "ssh-agent", MaxSessions: 128, ConnectTimeout: 5 * time.Second}
}

// Validate rejects invalid endpoint, target, and resource limits. Hostnames are
// resolved for validation; this does not open a connection or contact the agent.
func (c Config) Validate() error {
	host, port, err := net.SplitHostPort(c.Server)
	if err != nil || host == "" || port == "" {
		return errors.New("server must be a UDP host:port endpoint")
	}
	// Resolve once for validation; DNS failures are reported before detaching.
	address, err := net.ResolveUDPAddr("udp", c.Server)
	if err != nil || address.Port < 1 {
		return fmt.Errorf("invalid UDP server endpoint %q", c.Server)
	}
	if c.Target == "" || len(c.Target) > client.DefaultConfig().MaxDatagramBytes-64 {
		return errors.New("target name is empty or too long")
	}
	if c.MaxSessions < 1 || c.MaxSessions > 65535 || c.ConnectTimeout <= 0 {
		return errors.New("invalid session limit or connect timeout")
	}
	return nil
}

// Serve owns socket until shutdown. Cancellation interrupts accepts, opening
// and blocked forwarding, then joins all workers. New local connections may
// succeed after Windows recovers; an existing connection is never reconnected
// or replayed. Readiness of the socket does not imply target availability.
func Serve(ctx context.Context, socket *Socket, cfg Config) error {
	defer socket.Close()
	if err := cfg.Validate(); err != nil {
		return err
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	ctx, cancel := context.WithCancel(ctx)
	var workers sync.WaitGroup
	// Cancel first so pending dials and blocked copies can finish before joining.
	defer func() { cancel(); workers.Wait() }()
	stop := context.AfterFunc(ctx, func() { socket.Listener.Close() })
	defer stop()
	slots := make(chan struct{}, cfg.MaxSessions)
	for {
		local, err := socket.Listener.AcceptUnix()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		select {
		case slots <- struct{}{}:
		default:
			logger.Warn("agent connection rejected", "reason", "capacity")
			local.Close()
			continue
		}
		workers.Add(1)
		go func() {
			defer workers.Done()
			defer func() { <-slots }()
			if err := forward(ctx, local, cfg); err != nil && ctx.Err() == nil {
				logger.Warn("agent connection ended", "server", cfg.Server, "target", cfg.Target, "error", err)
			}
		}()
	}
}

// forward uses one upstream stream per local client. Local EOF is abortive:
// Windows named pipes do not support request-side half-close. Remote EOF is
// copied before closing the Unix connection, so replies already received reach
// ssh/ssh-add. A Done watcher also interrupts a blocked Unix write on failure.
func forward(ctx context.Context, local net.Conn, cfg Config) error {
	defer local.Close()
	stopLocal := context.AfterFunc(ctx, func() { local.Close() })
	defer stopLocal()
	opening, cancel := context.WithTimeout(ctx, cfg.ConnectTimeout)
	remote, err := client.DialContext(opening, cfg.Server, cfg.Target, client.DefaultConfig())
	cancel()
	if err != nil {
		return fmt.Errorf("connect to Windows: %w", err)
	}
	defer remote.Close()
	var once sync.Once
	closeBoth := func() { once.Do(func() { local.Close(); remote.Close() }) }
	defer closeBoth()
	watchDone := make(chan struct{})
	watchStop := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-remote.Done():
			closeBoth()
		case <-ctx.Done():
			closeBoth()
		case <-watchStop:
		}
	}()
	defer func() { close(watchStop); <-watchDone }()
	done := make(chan error, 2)
	copyStream := func(dst io.Writer, src io.Reader) {
		_, err := io.CopyBuffer(struct{ io.Writer }{dst}, struct{ io.Reader }{src}, make([]byte, 32<<10))
		done <- err
	}
	go copyStream(remote, local)
	go copyStream(local, remote)
	first := <-done
	closeBoth()
	<-done
	if cause := remote.Err(); cause != nil && !errors.Is(cause, net.ErrClosed) {
		return cause
	}
	if errors.Is(first, net.ErrClosed) {
		return nil
	}
	return first
}
