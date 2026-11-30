package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/noel2004/wsl_proxy/internal/transport"
)

// The test binary exercises exactly the same re-exec/bootstrap path as the real
// CLI, without a nested go build or a fork of the multithreaded Go runtime.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && (os.Args[1] == "--daemon-child" || os.Args[1] == "--test-agent") {
		args := os.Args[1:]
		if args[0] == "--test-agent" {
			args = args[1:]
		}
		os.Exit(mainCode(args, os.Stdout, os.Stderr))
	}
	os.Exit(m.Run())
}

func TestExportsAreShellData(t *testing.T) {
	path := "/tmp/a ' quoted $(exit 99)\npath/agent.sock"
	var output bytes.Buffer
	if err := exports(&output, path, 12345); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/sh", "-c", output.String()+"printf '%s\\0%s' \"$SSH_AUTH_SOCK\" \"$SSH_AGENT_PID\"")
	got, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	want := "Agent pid 12345\n" + path + "\x0012345"
	if string(got) != want {
		t.Fatalf("unsafe exports: %q", got)
	}
}

func TestValidationAndHelp(t *testing.T) {
	for _, args := range [][]string{{"-server", "127.0.0.1:0"}, {"-server", "missing-port"}, {"-target", ""}, {"-max-sessions", "0"}, {"-connect-timeout", "0"}, {"unexpected"}} {
		if err := run(context.Background(), args, io.Discard, io.Discard); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
	if err := run(context.Background(), []string{"-help"}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
}

func TestDaemonReadinessTransferAndTermination(t *testing.T) {
	listener, err := transport.Listen("127.0.0.1:0", transport.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "--test-agent", "-s", "-server", listener.Addr().String())
	// CombinedOutput would hang if the detached child retained either pipe.
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("launcher: %v %s", err, output)
	}
	path, pid := parseExports(t, string(output))
	process, err := os.FindProcess(pid)
	if err != nil {
		t.Fatal(err)
	}
	defer process.Release()
	t.Cleanup(func() { _ = process.Signal(syscall.SIGTERM) })
	local, err := net.Dial("unix", path)
	if err != nil {
		t.Fatalf("exported before readiness: %v", err)
	}
	defer local.Close()
	local.SetDeadline(time.Now().Add(3 * time.Second))
	remote, err := listener.AcceptContext(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer remote.Close()
	remote.SetDeadline(time.Now().Add(3 * time.Second))
	// This fixture exchanges arbitrary bytes, not real SSH operations.
	payload := []byte("agent socket test\x00")
	if _, err := local.Write(payload); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(remote, got); err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("forwarding %q: %v", got, err)
	}
	if _, err := remote.Write(payload); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(local, got); err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("reply %q: %v", got, err)
	}
	if err := process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if _, err := local.Read(got); err != io.EOF {
		t.Fatalf("daemon did not close client: %v", err)
	}
	waitRemoved(t, filepath.Dir(path))
}

func parseExports(t *testing.T, output string) (string, int) {
	t.Helper()
	// Have the shell parse quoting; never eval test output in the user's shell.
	cmd := exec.Command("/bin/sh", "-c", output+"printf '%s\\n%s' \"$SSH_AUTH_SOCK\" \"$SSH_AGENT_PID\"")
	data, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(data), "\n")
	if len(lines) != 3 {
		t.Fatalf("invalid exports %q", data)
	}
	pid, err := strconv.Atoi(lines[2])
	if err != nil || pid <= 1 {
		t.Fatalf("invalid daemon pid %q", data)
	}
	return lines[1], pid
}

func waitRemoved(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("daemon left path %s", path)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestDaemonStartupFailureHasNoExports(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "agent.sock")
	cmd := exec.Command(os.Args[0], "--test-agent", "-a", path, "-log-file", filepath.Join(dir, "missing", "agent.log"))
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err == nil {
		t.Fatal("accepted invalid log path")
	}
	if stdout.Len() != 0 {
		t.Fatalf("failure emitted shell exports: %s", stdout.Bytes())
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("startup failure left socket: %v", err)
	}
}

// TestWindowsSSHAdd uses only SSH_AGENTC_REQUEST_IDENTITIES via stock ssh-add -l.
// It never requests signatures, adds/removes keys, or prints key fingerprints.
func TestWindowsSSHAdd(t *testing.T) {
	address := os.Getenv("WSL_PROXY_TEST_ADDR")
	if address == "" {
		t.Skip("set WSL_PROXY_TEST_ADDR for read-only ssh-add integration against Windows")
	}
	sshAdd, err := exec.LookPath("ssh-add")
	if err != nil {
		t.Skip("ssh-add is not installed")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "--test-agent", "-server", address)
	output, err := cmd.Output()
	if err != nil {
		t.Fatalf("start daemon: %v", err)
	}
	path, pid := parseExports(t, string(output))
	process, err := os.FindProcess(pid)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { process.Signal(syscall.SIGTERM); waitRemoved(t, filepath.Dir(path)); process.Release() }()
	for range 2 {
		probe := exec.CommandContext(ctx, sshAdd, "-l")
		probe.Env = append(os.Environ(), "SSH_AUTH_SOCK="+path, "SSH_AGENT_PID="+strconv.Itoa(pid))
		data, err := probe.Output()
		if err != nil {
			// ssh-add uses exit 1 when enumeration succeeds with no identities.
			var exit *exec.ExitError
			if errors.As(err, &exit) && exit.ExitCode() == 1 && strings.Contains(string(data), "no identities") {
				t.Log("Windows agent returned no public identities")
				continue
			}
			t.Fatalf("read-only ssh-add -l failed: %v", err)
		}
		t.Logf("ssh-add -l received %d public identity entries", len(strings.Split(strings.TrimSpace(string(data)), "\n")))
	}
}
