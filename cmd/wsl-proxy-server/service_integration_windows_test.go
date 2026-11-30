package main

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/noel2004/wsl_proxy/internal/service"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/eventlog"
	"golang.org/x/sys/windows/svc/mgr"
)

// This opt-in test needs an elevated Windows token and a built executable on
// a local drive. It stages two copies beside that executable (inheriting its
// directory ACL), creates one uniquely named service, and removes it afterward.
func TestSCMInstallUpdateAndRun(t *testing.T) {
	executable := os.Getenv("WSL_PROXY_TEST_SERVICE_EXE")
	if executable == "" {
		t.Skip("set WSL_PROXY_TEST_SERVICE_EXE in elevated Windows PowerShell to test live SCM")
	}
	m, err := mgr.Connect()
	if err != nil {
		t.Fatalf("requires Administrator: %v", err)
	}
	defer m.Disconnect()
	data, err := os.ReadFile(executable)
	if err != nil {
		t.Fatal(err)
	}
	stage, err := os.MkdirTemp(filepath.Dir(executable), "service test ")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(stage)
	first := filepath.Join(stage, "first proxy.exe")
	second := filepath.Join(stage, "updated proxy.exe")
	for _, path := range []string{first, second} {
		if err := os.WriteFile(path, data, 0755); err != nil {
			t.Fatal(err)
		}
	}
	name := fmt.Sprintf("WSLProxyTest%d", time.Now().UnixNano())
	port, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := port.LocalAddr().String()
	port.Close()
	o, err := parseOptions([]string{"-install-service", "-service-name", name, "-listen", address, "-target", `test "quoted" target`}, os.Stderr)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Install(name, first, o.serviceArgs()); err != nil {
		t.Fatal(err)
	}
	installed, err := m.OpenService(name)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		installed.Control(svc.Stop)
		waitServiceState(t, installed, svc.Stopped)
		if err := installed.Delete(); err != nil {
			t.Error(err)
		}
		installed.Close()
		if err := eventlog.Remove(name); err != nil {
			t.Error(err)
		}
	}()
	before, err := installed.Config()
	if err != nil {
		t.Fatal(err)
	}
	if before.StartType != mgr.StartAutomatic || before.ServiceStartName != `NT AUTHORITY\LocalService` {
		t.Fatalf("unexpected new service defaults: %+v", before)
	}
	// A locally chosen startup policy must survive the install/update command.
	if err := windows.ChangeServiceConfig(installed.Handle, windows.SERVICE_NO_CHANGE, mgr.StartManual, windows.SERVICE_NO_CHANGE, nil, nil, nil, nil, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := service.Install(name, second, o.serviceArgs()); err != nil {
		t.Fatal(err)
	}
	after, err := installed.Config()
	if err != nil {
		t.Fatal(err)
	}
	parts, err := windows.DecomposeCommandLine(after.BinaryPathName)
	if err != nil || !reflect.DeepEqual(parts, append([]string{second}, o.serviceArgs()...)) {
		t.Fatalf("bad ImagePath: %q (%v)", after.BinaryPathName, err)
	}
	if after.StartType != mgr.StartManual || before.ServiceStartName != after.ServiceStartName {
		t.Fatal("update changed account/start policy")
	}
	if err := installed.Start(); err != nil {
		t.Fatal(err)
	}
	waitServiceState(t, installed, svc.Running)
	if _, err := installed.Control(svc.Stop); err != nil {
		t.Fatal(err)
	}
	waitServiceState(t, installed, svc.Stopped)
	// An occupied listener must fail startup with a service-specific exit code.
	port, err = net.ListenPacket("udp4", address)
	if err != nil {
		t.Fatal(err)
	}
	defer port.Close()
	// StartService can succeed before asynchronous initialization fails.
	_ = installed.Start()
	status := waitServiceState(t, installed, svc.Stopped)
	if status.Win32ExitCode != uint32(windows.ERROR_SERVICE_SPECIFIC_ERROR) || status.ServiceSpecificExitCode != 1 {
		t.Fatalf("startup failure not reported to SCM: %+v", status)
	}
}

func waitServiceState(t *testing.T, s *mgr.Service, want svc.State) svc.Status {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		status, err := s.Query()
		if err != nil {
			t.Fatal(err)
		}
		if status.State == want {
			return status
		}
		if time.Now().After(deadline) {
			t.Fatalf("service state=%v, want %v", status, want)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
