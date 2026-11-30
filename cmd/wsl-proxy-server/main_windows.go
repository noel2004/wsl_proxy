// wsl-proxy-server runs a loopback Windows byte-stream proxy in the foreground
// by default, or under the Service Control Manager with -service.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/noel2004/wsl_proxy/internal/logging"
	"github.com/noel2004/wsl_proxy/internal/server"
	"github.com/noel2004/wsl_proxy/internal/service"
	"github.com/noel2004/wsl_proxy/internal/target"
	"github.com/noel2004/wsl_proxy/internal/transport"
	"golang.org/x/sys/windows/svc/eventlog"
)

const defaultListen = "127.0.0.1:22122"

type options struct {
	listen, pipe, target, serviceName string
	maxSessions                       int
	openTimeout                       time.Duration
	service, install                  bool
	log                               logging.Config
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// parseOptions validates the complete configuration before installation or any
// external resource creation. Relative log paths are resolved by run against the
// executable directory, never SCM's usual System32 working directory.
func parseOptions(args []string, stderr io.Writer) (options, error) {
	var o options
	flags := flag.NewFlagSet("wsl-proxy-server", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.StringVar(&o.listen, "listen", defaultListen, "loopback UDP IP:port (0 chooses a free foreground port)")
	flags.StringVar(&o.pipe, "pipe", target.DefaultAgentPipe, `Windows target pipe, e.g. \\.\pipe\openssh-ssh-agent`)
	sshAgent := flags.Bool("ssh-agent", false, `shorthand for -pipe \\.\pipe\openssh-ssh-agent (cannot combine with -pipe)`)
	flags.StringVar(&o.target, "target", "ssh-agent", "logical target name clients may select")
	flags.IntVar(&o.maxSessions, "max-sessions", 128, "maximum active target connections, including pending opens")
	flags.DurationVar(&o.openTimeout, "open-timeout", 5*time.Second, "maximum wait for a busy target pipe")
	flags.BoolVar(&o.service, "service", false, "run under Windows Service Control Manager")
	flags.BoolVar(&o.install, "install-service", false, "register/update this executable and runtime options as a service (Administrator)")
	flags.StringVar(&o.serviceName, "service-name", service.DefaultName, "Windows service name and Event Log source")
	flags.StringVar(&o.log.Output, "log-output", "", "comma-separated console,file,eventlog (default console, or eventlog for service)")
	flags.StringVar(&o.log.Directory, "log-dir", "", "file log directory; relative paths use the executable directory")
	logLevel := flags.String("log-level", "info", "minimum event level: debug, info, warn, error")
	debug := flags.Bool("debug", false, "alias for -log-level debug")
	if err := flags.Parse(args); err != nil {
		return o, err
	}
	if flags.NArg() != 0 {
		return o, errors.New("unexpected positional arguments")
	}
	if o.service && o.install {
		return o, errors.New("-service and -install-service cannot be combined")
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
		if o.service || o.install {
			o.log.Output = "eventlog"
		}
	}
	if err := service.ValidateName(o.serviceName); err != nil {
		return o, err
	}
	o.log.Source = o.serviceName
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
	if portNumber == 0 && (o.service || o.install) {
		return o, errors.New("service mode requires a fixed nonzero port")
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

// serviceArgs persists a canonical, complete configuration, avoiding accidental
// installation recursion and dependence on future releases' changed defaults.
func (o options) serviceArgs() []string {
	args := []string{"-service", "-service-name", o.serviceName, "-listen", o.listen,
		"-pipe", o.pipe, "-target", o.target, "-max-sessions", strconv.Itoa(o.maxSessions),
		"-open-timeout", o.openTimeout.String(), "-log-output", o.log.Output,
		"-log-level", strings.ToLower(o.log.Level.String())}
	if o.log.Directory != "" {
		args = append(args, "-log-dir", o.log.Directory)
	}
	return args
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	o, err := parseOptions(args, stderr)
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	if err != nil {
		return err
	}
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	if o.log.Directory != "" && !filepath.IsAbs(o.log.Directory) {
		o.log.Directory = filepath.Join(filepath.Dir(executable), o.log.Directory)
	}
	if o.install {
		if err := service.Install(o.serviceName, executable, o.serviceArgs()); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "service=%s executable=%s registered; start/restart with Services or sc.exe; new installs use LocalService\n", o.serviceName, executable)
		return nil
	}
	app := func(ctx context.Context, ready func()) error { return serve(ctx, o, stdout, stderr, ready) }
	if o.service {
		err = service.Run(o.serviceName, app)
		if err != nil {
			// In particular, file-log setup can fail before the configured logger
			// exists. The installer registers this fallback source for every service.
			if log, openErr := eventlog.Open(o.serviceName); openErr == nil {
				_ = log.Error(3, fmt.Sprintf("event=service_failed error=%v", err))
				_ = log.Close()
			}
		}
		return err
	}
	return app(ctx, func() {})
}

func serve(ctx context.Context, o options, stdout, stderr io.Writer, ready func()) (result error) {
	logger, closeLogs, err := logging.Open(o.log, stderr)
	if err != nil {
		return fmt.Errorf("initialize logging: %w", err)
	}
	defer func() { result = errors.Join(result, closeLogs()) }()
	mode := "foreground"
	if o.service {
		mode = "service"
	}
	logger = logger.With("mode", mode)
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
	// Readiness means the UDP listener exists; target availability is checked
	// lazily for each connection and never blocks SCM startup.
	logger.Info("proxy listening; local clients share the process identity's target access", "event", "server_started", "listen", l.Addr(), "target", o.target)
	if !o.service {
		fmt.Fprintf(stdout, "listening=%s target=%s pipe=%s\n", l.Addr(), o.target, o.pipe)
	}
	ready()
	return s.Serve(ctx, l)
}
