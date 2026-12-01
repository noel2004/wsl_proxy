// wsl-proxy-server runs a loopback Windows byte-stream proxy from a terminal or Task Scheduler.
package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/noel2004/wsl_proxy/internal/logging"
	"github.com/noel2004/wsl_proxy/internal/server"
	"github.com/noel2004/wsl_proxy/internal/target"
	"github.com/noel2004/wsl_proxy/internal/transport"
)

const defaultListen = "127.0.0.1:22122"

type options struct {
	listen, pipe, target string
	maxSessions          int
	openTimeout          time.Duration
	logonTask            bool
	log                  logging.Config
}

func main() {
	if err := runCommand(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// runCommand configures this process's console once, before logging or serving.
// Buffer flag diagnostics until the terminal's standard handles are ready.
func runCommand(args []string) error {
	var diagnostics bytes.Buffer
	o, parseErr := parseOptions(args, &diagnostics)
	if o.logonTask && parseErr == nil {
		if err := detachTaskConsole(); err != nil {
			return err
		}
		return serve(context.Background(), o, io.Discard, os.Stderr)
	}

	attached, err := attachParentConsole()
	if err != nil {
		return err
	}
	if parseErr != nil {
		fmt.Fprint(os.Stderr, diagnostics.String())
		if errors.Is(parseErr, flag.ErrHelp) {
			return nil
		}
		return parseErr
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if attached {
		done := make(chan struct{})
		unregister, err := consoleShutdown(cancel, done)
		if err != nil {
			return err
		}
		defer unregister()
		defer close(done)
	}
	return serve(ctx, o, os.Stdout, os.Stderr)
}

// parseOptions validates the configuration before opening files or binding UDP.
func parseOptions(args []string, stderr io.Writer) (options, error) {
	var o options
	flags := flag.NewFlagSet("wsl-proxy-server", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.BoolVar(&o.logonTask, "logon-task", false, "run without a console window for Task Scheduler")
	flags.StringVar(&o.listen, "listen", defaultListen, "loopback UDP IP:port (0 chooses a free port)")
	flags.StringVar(&o.pipe, "pipe", target.DefaultAgentPipe, `Windows target pipe, e.g. \\.\pipe\openssh-ssh-agent`)
	sshAgent := flags.Bool("ssh-agent", false, `shorthand for -pipe \\.\pipe\openssh-ssh-agent (cannot combine with -pipe)`)
	flags.StringVar(&o.target, "target", "ssh-agent", "logical target name clients may select")
	flags.IntVar(&o.maxSessions, "max-sessions", 128, "maximum active target connections, including pending opens")
	flags.DurationVar(&o.openTimeout, "open-timeout", 5*time.Second, "maximum wait for a busy target pipe")
	flags.StringVar(&o.log.Output, "log-output", "", "comma-separated log destinations: console, file, eventlog (default console, or eventlog with -logon-task)")
	flags.StringVar(&o.log.Directory, "log-dir", "", "file log directory; relative paths use the executable directory")
	logLevel := flags.String("log-level", "info", "minimum event level: debug, info, warn, error")
	debug := flags.Bool("debug", false, "alias for -log-level debug")
	if err := flags.Parse(args); err != nil {
		return o, err
	}
	if flags.NArg() != 0 {
		return o, errors.New("unexpected positional arguments")
	}
	specified := map[string]bool{}
	flags.Visit(func(f *flag.Flag) { specified[f.Name] = true })
	if *sshAgent && specified["pipe"] {
		return o, errors.New("-ssh-agent and -pipe cannot be used together")
	}
	if *debug {
		if specified["log-level"] {
			return o, errors.New("-debug and -log-level cannot be combined")
		}
		*logLevel = "debug"
	}
	switch strings.ToLower(*logLevel) {
	case "debug":
		o.log.Level = slog.LevelDebug
	case "info":
		o.log.Level = slog.LevelInfo
	case "warn":
		o.log.Level = slog.LevelWarn
	case "error":
		o.log.Level = slog.LevelError
	default:
		return o, errors.New("log-level must be debug, info, warn or error")
	}
	if o.log.Output == "" {
		o.log.Output = "console"
		if o.logonTask {
			o.log.Output = "eventlog"
		}
	}
	if err := o.log.Validate(); err != nil {
		return o, err
	}
	host, port, err := net.SplitHostPort(o.listen)
	if err != nil {
		return o, fmt.Errorf("listen: %w", err)
	}
	ip := net.ParseIP(host)
	portNumber, err := strconv.Atoi(port)
	if ip == nil || !ip.IsLoopback() || err != nil || portNumber < 0 || portNumber > 65535 {
		return o, errors.New("listen must be a loopback IP and numeric port; remote access requires authentication")
	}
	if o.target == "" || len(o.target) > transport.DefaultConfig().MaxDatagramBytes-64 {
		return o, errors.New("target name is empty or too long for OPEN")
	}
	if _, err := target.NewNamedPipe(o.pipe); err != nil {
		return o, err
	}
	if o.maxSessions < 1 || o.maxSessions > 65535 || o.openTimeout <= 0 {
		return o, errors.New("invalid session limit or open timeout")
	}
	return o, nil
}

// serve reports the bound address to stdout and serves until cancellation or a listener error.
func serve(ctx context.Context, o options, stdout, stderr io.Writer) (result error) {
	if o.log.Directory != "" && !filepath.IsAbs(o.log.Directory) {
		executable, err := os.Executable()
		if err != nil {
			return err
		}
		o.log.Directory = filepath.Join(filepath.Dir(executable), o.log.Directory)
	}
	logger, closeLogs, err := logging.Open(o.log, stderr)
	if err != nil {
		return fmt.Errorf("initialize logging: %w", err)
	}
	defer func() { result = errors.Join(result, closeLogs()) }()
	logger.Info("proxy starting", "event", "server_starting", "listen", o.listen)
	defer func() {
		if result != nil {
			logger.Error("proxy failed", "event", "server_failed", "error", result)
		} else {
			logger.Info("proxy stopped", "event", "server_stopped")
		}
	}()
	pipe, err := target.NewNamedPipe(o.pipe)
	if err != nil {
		return err
	}
	cfg := server.DefaultConfig()
	cfg.Targets = map[string]server.OpenFunc{o.target: pipe.Open}
	cfg.MaxSessions, cfg.OpenTimeout, cfg.Logger = o.maxSessions, o.openTimeout, logger
	s, err := server.New(cfg)
	if err != nil {
		return err
	}
	l, err := transport.Listen(o.listen, transport.DefaultConfig())
	if err != nil {
		family := "ipv4"
		if host, _, _ := net.SplitHostPort(o.listen); net.ParseIP(host).To4() == nil {
			family = "ipv6"
		}
		logger.Error("UDP port unavailable", "event", "listen_failed", "listen", o.listen, "error", err,
			"hint", "check competing listeners and netsh interface "+family+" show excludedportrange protocol=udp; override with -listen")
		return fmt.Errorf("listen %s: %w", o.listen, err)
	}
	// Report readiness after binding. Each connection opens its own pipe.
	logger.Info("proxy listening; local clients share the process identity's target access", "event", "server_started", "listen", l.Addr(), "target", o.target)
	fmt.Fprintf(stdout, "listening=%s target=%s pipe=%s\n", l.Addr(), o.target, o.pipe)
	return s.Serve(ctx, l)
}
