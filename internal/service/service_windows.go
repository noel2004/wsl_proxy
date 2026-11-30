package service

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/eventlog"
	"golang.org/x/sys/windows/svc/mgr"
)

// DefaultName is the default SCM service and Application Event Log source.
const DefaultName = "WSLProxy"

// ValidateName limits the shared SCM/Event Log source name to a registry-safe
// identifier. Separate names allow independent installations and isolated tests.
func ValidateName(name string) error {
	if len(name) == 0 || len(name) > 80 {
		return errors.New("service name must contain 1–80 ASCII letters, digits, hyphens or underscores")
	}
	for _, c := range name {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return errors.New("service name must contain only ASCII letters, digits, hyphens or underscores")
		}
	}
	return nil
}

// Install registers the absolute executable location and complete runtime args,
// or updates only ImagePath on an existing service. Account, credentials, start
// policy and recovery settings survive updates. The caller needs elevation.
// No service is started/stopped and no binary is copied. A new service uses
// LocalService and automatic start; target ACLs may require a different account.
func Install(name, executable string, args []string) error {
	if err := ValidateName(name); err != nil {
		return err
	}
	if !filepath.IsAbs(executable) || len(filepath.VolumeName(executable)) != 2 {
		return errors.New("install requires an executable on a local Windows drive; copy it out of WSL/network storage first")
	}
	root, err := windows.UTF16PtrFromString(filepath.VolumeName(executable) + `\`)
	if err != nil {
		return err
	}
	if windows.GetDriveType(root) == windows.DRIVE_REMOTE {
		return errors.New("install requires a local Windows drive, not a mapped network drive")
	}
	m, err := mgr.Connect()
	if err != nil {
		return fmt.Errorf("connect to SCM (run as Administrator): %w", err)
	}
	defer m.Disconnect()
	s, err := m.OpenService(name)
	if err != nil && !errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
		return err
	}
	// Register before changing ImagePath so logging failures cannot leave a new
	// service unable to explain startup errors. A failed install may leave this
	// harmless source registered; retrying repairs it idempotently.
	if s != nil {
		defer s.Close()
	}
	if err := installEventSource(name); err != nil {
		return fmt.Errorf("register Event Log source: %w", err)
	}
	if s == nil {
		s, err = m.CreateService(name, executable, mgr.Config{
			DisplayName: name, Description: "WSL Windows resource proxy over loopback UDP",
			StartType: mgr.StartAutomatic, ErrorControl: mgr.ErrorNormal,
			ServiceStartName: `NT AUTHORITY\LocalService`,
		}, args...)
		if err != nil {
			return fmt.Errorf("create service: %w", err)
		}
		return s.Close()
	}
	// Change only the binary command line. Nil account/password pointers preserve
	// credentials; round-tripping the whole SCM config can inadvertently reset them.
	parts := []string{syscall.EscapeArg(executable)}
	for _, arg := range args {
		parts = append(parts, syscall.EscapeArg(arg))
	}
	command, err := windows.UTF16PtrFromString(strings.Join(parts, " "))
	if err != nil {
		return err
	}
	return windows.ChangeServiceConfig(s.Handle, windows.SERVICE_NO_CHANGE, windows.SERVICE_NO_CHANGE,
		windows.SERVICE_NO_CHANGE, command, nil, nil, nil, nil, nil, nil)
}

func installEventSource(name string) error {
	key, _, err := registry.CreateKey(registry.LOCAL_MACHINE,
		`SYSTEM\CurrentControlSet\Services\EventLog\Application\`+name, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer key.Close()
	if err := key.SetExpandStringValue("EventMessageFile", `%SystemRoot%\System32\EventCreate.exe`); err != nil {
		return err
	}
	if err := key.SetDWordValue("CustomSource", 1); err != nil {
		return err
	}
	return key.SetDWordValue("TypesSupported", eventlog.Info|eventlog.Warning|eventlog.Error)
}

// Application must call ready only after initialization and UDP bind succeed,
// and must close resources and join workers when ctx is cancelled. Run waits for
// this cleanup before reporting Stopped. Returning an error reports SCM code 1.
type Application func(ctx context.Context, ready func()) error

// Run enters the SCM dispatcher; it must be invoked by SCM using -service.
func Run(name string, app Application) error {
	h := &handler{app: app}
	if err := svc.Run(name, h); err != nil {
		return err
	}
	return h.err
}

type handler struct {
	app Application
	err error // written by Execute, read only after svc.Run returns
}

func (h *handler) Execute(_ []string, requests <-chan svc.ChangeRequest, changes chan<- svc.Status) (bool, uint32) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	status := svc.Status{State: svc.StartPending, CheckPoint: 1, WaitHint: 10000}
	changes <- status
	ready := make(chan struct{})
	var once sync.Once
	done := make(chan error, 1)
	go func() { done <- h.app(ctx, func() { once.Do(func() { close(ready) }) }) }()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case err := <-done:
			h.err = err
			if err != nil {
				return true, 1
			}
			return false, 0
		case <-ready:
			ready = nil
			if status.State == svc.StartPending {
				status = svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}
				changes <- status
			}
		case req, ok := <-requests:
			if !ok {
				requests = nil
			}
			if !ok || req.Cmd == svc.Stop || req.Cmd == svc.Shutdown {
				if status.State != svc.StopPending {
					status = svc.Status{State: svc.StopPending, CheckPoint: 1, WaitHint: 10000}
					changes <- status
					cancel()
				}
			} else if req.Cmd == svc.Interrogate {
				changes <- status
			}
		case <-ticker.C:
			if status.State == svc.StartPending || status.State == svc.StopPending {
				status.CheckPoint++
				changes <- status
			}
		}
	}
}
