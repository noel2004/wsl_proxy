// wsl-proxy-agent exposes a Windows-hosted SSH agent as a private Linux Unix
// socket. By default it detaches and prints POSIX-shell environment assignments.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/noel2004/wsl_proxy/internal/agent"
)

type options struct {
	config          agent.Config
	socket, logFile string
	foreground      bool
}

func main() { os.Exit(mainCode(os.Args[1:], os.Stdout, os.Stderr)) }

func mainCode(args []string, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var err error
	if len(args) > 0 && args[0] == "--daemon-child" {
		err = child(ctx, args[1:], stderr)
	} else {
		err = run(ctx, args, stdout, stderr)
	}
	if err != nil {
		fmt.Fprintln(stderr, "wsl-proxy-agent:", err)
		return 1
	}
	return 0
}

func parseOptions(args []string, stderr io.Writer) (options, error) {
	o := options{config: agent.DefaultConfig()}
	flags := flag.NewFlagSet("wsl-proxy-agent", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.StringVar(&o.config.Server, "server", o.config.Server, "Windows UDP endpoint (host:port)")
	flags.StringVar(&o.config.Target, "target", o.config.Target, "logical Windows target")
	flags.StringVar(&o.socket, "a", "", "Unix socket path (default: new private temporary directory)")
	flags.BoolVar(&o.foreground, "foreground", false, "stay in the foreground; print exports then serve")
	flags.BoolVar(&o.foreground, "D", false, "alias for -foreground")
	flags.Bool("s", true, "print POSIX-shell exports (the default)")
	flags.StringVar(&o.logFile, "log-file", "", "append diagnostic logs to this file (background default: discard)")
	flags.IntVar(&o.config.MaxSessions, "max-sessions", o.config.MaxSessions, "maximum simultaneous local clients, including pending connects")
	flags.DurationVar(&o.config.ConnectTimeout, "connect-timeout", o.config.ConnectTimeout, "maximum wait to open a Windows transport connection")
	if err := flags.Parse(args); err != nil {
		return o, err
	}
	if flags.NArg() != 0 {
		return o, errors.New("unexpected positional arguments")
	}
	if err := o.config.Validate(); err != nil {
		return o, err
	}
	var err error
	if o.logFile != "" {
		o.logFile, err = filepath.Abs(o.logFile)
	}
	return o, err
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	o, err := parseOptions(args, stderr)
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	if err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	socket, err := agent.Listen(o.socket)
	if err != nil {
		return err
	}
	if o.foreground {
		defer socket.Close()
		log, closeLog, err := openLog(o.logFile, stderr)
		if err != nil {
			return err
		}
		defer closeLog()
		o.config.Logger = slog.New(slog.NewTextHandler(log, nil))
		if err := exports(stdout, socket.Path, os.Getpid()); err != nil {
			return err
		}
		return agent.Serve(ctx, socket, o.config)
	}
	return detach(ctx, o, socket, stdout)
}

// exports quotes the entire path as POSIX shell data, including embedded single
// quotes/newlines. stdout carries shell code only; diagnostics go elsewhere.
func exports(w io.Writer, path string, pid int) error {
	quoted := "'" + strings.ReplaceAll(path, "'", "'\"'\"'") + "'"
	_, err := fmt.Fprintf(w, "SSH_AUTH_SOCK=%s; export SSH_AUTH_SOCK;\nSSH_AGENT_PID=%d; export SSH_AGENT_PID;\necho Agent pid %d;\n", quoted, pid, pid)
	return err
}

func openLog(path string, fallback io.Writer) (io.Writer, func() error, error) {
	if path == "" {
		return fallback, func() error { return nil }, nil
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return nil, nil, err
	}
	return file, file.Close, nil
}

type startup struct {
	Error string `json:"error,omitempty"`
}

// detach re-execs instead of forking the Go runtime. The child inherits a bound
// socket and a separate readiness pipe; neither stdout nor stderr keeps a shell
// command substitution open. The parent prints exports only after readiness.
func detach(ctx context.Context, o options, socket *agent.Socket, stdout io.Writer) error {
	transferred := false
	defer func() {
		if transferred {
			socket.Listener.Close()
		} else {
			socket.Close()
		}
	}()
	listenerFile, err := socket.Listener.File()
	if err != nil {
		return err
	}
	defer listenerFile.Close()
	readReady, writeReady, err := os.Pipe()
	if err != nil {
		return err
	}
	defer readReady.Close()
	defer writeReady.Close()
	null, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer null.Close()
	log, closeLog, err := openLog(o.logFile, null)
	if err != nil {
		return err
	}
	defer closeLog()
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	args := []string{"--daemon-child", socket.Path, socket.Directory,
		"-server", o.config.Server, "-target", o.config.Target,
		"-max-sessions", strconv.Itoa(o.config.MaxSessions), "-connect-timeout", o.config.ConnectTimeout.String()}
	cmd := exec.Command(executable, args...)
	cmd.Dir = "/"
	cmd.Stdin, cmd.Stdout, cmd.Stderr = null, null, log
	// fd 3 is the listener; fd 4 carries one startup result. Both are closed
	// before serving. Setsid prevents terminal hangup from stopping the daemon.
	cmd.ExtraFiles = []*os.File{listenerFile, writeReady}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	writeReady.Close()
	// Failure never leaves an orphan daemon: request normal cleanup first,
	// then use SIGKILL only if startup/shutdown is stuck. Parent owns the path
	// until the startup handshake and export write have both succeeded.
	defer func() {
		if transferred {
			_ = cmd.Process.Release()
			return
		}
		_ = cmd.Process.Signal(syscall.SIGTERM)
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			_ = cmd.Process.Kill()
			<-done
		}
	}()
	_ = readReady.SetReadDeadline(time.Now().Add(10 * time.Second))
	stop := context.AfterFunc(ctx, func() { readReady.Close() })
	defer stop()
	var status startup
	if err := json.NewDecoder(io.LimitReader(readReady, 4096)).Decode(&status); err != nil {
		return fmt.Errorf("daemon startup: %w", err)
	}
	if status.Error != "" {
		return errors.New(status.Error)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := exports(stdout, socket.Path, cmd.Process.Pid); err != nil {
		return err
	}
	transferred = true
	return nil
}

// child is an internal bootstrap, not a user command. Readiness is emitted only
// after signal handling, configuration, and inherited socket setup succeed.
func child(ctx context.Context, args []string, stderr io.Writer) (result error) {
	ready := os.NewFile(4, "startup")
	if ready == nil {
		return errors.New("missing startup descriptor")
	}
	defer ready.Close()
	reported := false
	defer func() {
		if !reported && result != nil {
			_ = json.NewEncoder(ready).Encode(startup{Error: result.Error()})
		}
	}()
	if len(args) < 2 {
		return errors.New("missing inherited socket arguments")
	}
	o, err := parseOptions(args[2:], stderr)
	if err != nil {
		return err
	}
	file := os.NewFile(3, "listener")
	if file == nil {
		return errors.New("missing listener descriptor")
	}
	socket, err := agent.Inherit(file, args[0], args[1])
	file.Close()
	if err != nil {
		return err
	}
	defer socket.Close()
	o.config.Logger = slog.New(slog.NewTextHandler(stderr, nil))
	if err := json.NewEncoder(ready).Encode(startup{}); err != nil {
		return err
	}
	reported = true
	ready.Close()
	return agent.Serve(ctx, socket, o.config)
}
