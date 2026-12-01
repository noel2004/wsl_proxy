package main

import (
	"bufio"
	"bytes"
	"context"
	"debug/pe"
	_ "embed"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

//go:embed app.manifest
var consoleManifest []byte

// Verify the resource Windows actually loads, including stale generated COFF
// files and accidental GUI-subsystem builds. The source XML alone is insufficient.
func TestExecutableConsoleManifest(t *testing.T) {
	executable := os.Getenv("WSL_PROXY_TEST_SERVER_EXE")
	if executable == "" {
		executable, _ = os.Executable()
	}
	f, err := pe.Open(executable)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	header, ok := f.OptionalHeader.(*pe.OptionalHeader64)
	if !ok || header.Subsystem != pe.IMAGE_SUBSYSTEM_WINDOWS_CUI {
		t.Fatal("expected a console-subsystem executable")
	}
	module, err := windows.LoadLibraryEx(executable, 0, windows.LOAD_LIBRARY_AS_DATAFILE)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.FreeLibrary(module)
	resource, err := windows.FindResource(module, windows.ResourceID(1), windows.RT_MANIFEST)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := windows.LoadResourceData(module, resource)
	if err != nil || !bytes.Equal(bytes.TrimRight(manifest, "\x00"), consoleManifest) {
		t.Fatalf("embedded manifest differs from app.manifest: %v", err)
	}
}

func consoleClients() uintptr {
	var pid uint32
	count, _, _ := consoleAPI.NewProc("GetConsoleProcessList").Call(uintptr(unsafe.Pointer(&pid)), 1)
	return count
}

// Each fixture runs in a separate process. Explicit console creation exercises
// the older-Windows fallback even on a host that supports the manifest policy.
func TestConsoleLifecycleFixture(t *testing.T) {
	mode := os.Getenv("WSL_PROXY_LIFECYCLE_FIXTURE")
	if mode == "" {
		return
	}
	if mode == "allocated" || mode == "shared" || mode == "interrupt" {
		// The manifest can suppress CREATE_NEW_CONSOLE as well. AllocConsole
		// explicitly exercises the legacy path; the launcher's SW_HIDE startup
		// setting keeps this test-only console hidden.
		if consoleClients() == 0 {
			if ok, _, err := consoleAPI.NewProc("AllocConsole").Call(); ok == 0 {
				t.Fatal(err)
			}
		}
	}
	switch mode {
	case "foreground":
		if err := runCommand([]string{"-ssh-agent", "-listen", "127.0.0.1:0"}); err != nil {
			t.Fatal(err)
		}
	case "detached":
		if consoleClients() != 0 {
			t.Fatal("manifest allocated a console without a console parent")
		}
	case "release", "allocated":
		if mode == "release" && consoleClients() == 0 {
			// On newer Windows the manifest can skip inheritance too. Attach
			// explicitly to reproduce an older-Windows shared-console launch.
			if attached, err := attachParentConsole(); err != nil || !attached {
				t.Fatalf("attach shared console: attached=%v err=%v", attached, err)
			}
		}
		if consoleClients() == 0 {
			t.Fatal("fixture needs an allocated or inherited console")
		}
		// An occupied port makes the real task command return after setting up
		// logging and attempting to bind. Inspect its process state afterward.
		port, err := net.ListenPacket("udp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer port.Close()
		dir := t.TempDir()
		if err := runCommand([]string{"-logon-task", "-listen", port.LocalAddr().String(), "-log-output", "file", "-log-dir", dir}); err == nil {
			t.Fatal("occupied port accepted")
		}
		log, err := os.ReadFile(filepath.Join(dir, "WSLProxy.log"))
		if err != nil || !bytes.Contains(log, []byte(`"event":"listen_failed"`)) {
			t.Fatalf("task failed before bind: %v; %s", err, log)
		}
		if consoleClients() != 0 {
			t.Fatal("task still attached to console")
		}
	case "manifest":
		if consoleClients() != 0 {
			t.Fatal("fixture needs a detached parent")
		}
		runConsoleFixture(t, "detached", 0)
	case "shared":
		if consoleClients() == 0 {
			t.Fatal("fixture needs a console")
		}
		runConsoleFixture(t, "release", 0)
		if consoleClients() == 0 {
			t.Fatal("child detached the parent's console")
		}
	case "interrupt":
		testForegroundInterrupt(t)
	default:
		t.Fatalf("unknown fixture %q", mode)
	}
}

func runConsoleFixture(t *testing.T, mode string, flags uint32) {
	t.Helper()
	executable, _ := os.Executable()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, executable, "-test.run=^TestConsoleLifecycleFixture$", "-test.v")
	cmd.Env = append(os.Environ(), "WSL_PROXY_LIFECYCLE_FIXTURE="+mode)
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: flags, HideWindow: true}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v\n%s", mode, err, out)
	}
}

func TestTaskConsoleDetach(t *testing.T) {
	t.Run("new console", func(t *testing.T) {
		runConsoleFixture(t, "allocated", windows.CREATE_NEW_CONSOLE)
	})
	t.Run("shared console", func(t *testing.T) {
		runConsoleFixture(t, "shared", windows.CREATE_NEW_CONSOLE)
	})
}

func TestDetachedConsoleManifest(t *testing.T) {
	v := windows.RtlGetVersion()
	if v.MajorVersion < 10 || v.BuildNumber < 26100 {
		t.Skip("automatic console suppression requires Windows build 26100+")
	}
	runConsoleFixture(t, "manifest", windows.DETACHED_PROCESS)
}

func TestForegroundCtrlC(t *testing.T) {
	runConsoleFixture(t, "interrupt", windows.CREATE_NEW_CONSOLE)
}

// Broadcast a real CTRL_C_EVENT inside an isolated console. The helper ignores
// it while the foreground process must re-enable it, stop cleanly, and release
// its UDP listener. No client connection or agent operation is performed.
func testForegroundInterrupt(t *testing.T) {
	if ok, _, err := consoleAPI.NewProc("SetConsoleCtrlHandler").Call(0, 1); ok == 0 {
		t.Fatal(err)
	}
	executable := os.Getenv("WSL_PROXY_TEST_SERVER_EXE")
	args := []string{"-ssh-agent", "-listen", "127.0.0.1:0"}
	if executable == "" {
		executable, _ = os.Executable()
		args = []string{"-test.run=^TestConsoleLifecycleFixture$"}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, executable, args...)
	cmd.Env = append(os.Environ(), "WSL_PROXY_LIFECYCLE_FIXTURE=foreground")
	var logs bytes.Buffer
	cmd.Stderr = &logs
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill() }()
	scanner := bufio.NewScanner(stdout)
	var address string
	for scanner.Scan() {
		if strings.HasPrefix(scanner.Text(), "listening=") {
			address = strings.TrimPrefix(strings.Fields(scanner.Text())[0], "listening=")
			break
		}
	}
	if address == "" {
		_ = cmd.Wait()
		t.Fatalf("missing startup announcement: %v; %s", scanner.Err(), &logs)
	}
	if err := windows.GenerateConsoleCtrlEvent(windows.CTRL_C_EVENT, 0); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("Ctrl+C exit: %v; %s", err, &logs)
	}
	if !strings.Contains(logs.String(), "event=server_stopped") {
		t.Fatalf("missing graceful shutdown: %s", &logs)
	}
	listener, err := net.ListenPacket("udp4", address)
	if err != nil {
		t.Fatalf("listener still bound after shutdown: %v", err)
	}
	listener.Close()
}
