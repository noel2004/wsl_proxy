package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"golang.org/x/sys/windows/svc"
)

func statusWithin(t *testing.T, changes <-chan svc.Status) svc.Status {
	t.Helper()
	select {
	case status := <-changes:
		return status
	case <-time.After(3 * time.Second):
		t.Fatal("missing SCM status")
		return svc.Status{}
	}
}

func TestLifecycleWaitsForReadinessAndCleanup(t *testing.T) {
	for _, control := range []svc.Cmd{svc.Stop, svc.Shutdown} {
		t.Run(string(rune(control)), func(t *testing.T) {
			ready := make(chan struct{})
			cancelled := make(chan struct{})
			cleanup := make(chan struct{})
			h := &handler{app: func(ctx context.Context, notify func()) error {
				<-ready
				notify()
				notify() // callbacks are idempotent
				<-ctx.Done()
				close(cancelled)
				<-cleanup
				return nil
			}}
			requests := make(chan svc.ChangeRequest)
			changes := make(chan svc.Status, 20)
			done := make(chan uint32, 1)
			go func() { _, code := h.Execute(nil, requests, changes); done <- code }()
			if s := statusWithin(t, changes); s.State != svc.StartPending {
				t.Fatalf("startup: %+v", s)
			}
			requests <- svc.ChangeRequest{Cmd: svc.Interrogate}
			if s := statusWithin(t, changes); s.State != svc.StartPending {
				t.Fatalf("reported ready too early: %+v", s)
			}
			close(ready)
			if s := statusWithin(t, changes); s.State != svc.Running || s.Accepts != svc.AcceptStop|svc.AcceptShutdown {
				t.Fatalf("running: %+v", s)
			}
			requests <- svc.ChangeRequest{Cmd: control}
			if s := statusWithin(t, changes); s.State != svc.StopPending {
				t.Fatalf("stop: %+v", s)
			}
			<-cancelled
			select {
			case <-done:
				t.Fatal("reported stopped before cleanup")
			default:
			}
			close(cleanup)
			if code := <-done; code != 0 {
				t.Fatalf("stop code %d", code)
			}
		})
	}
}

func TestStartupAndRuntimeFailureReportSCMError(t *testing.T) {
	for _, ready := range []bool{false, true} {
		failure := errors.New("listener failure")
		h := &handler{app: func(_ context.Context, notify func()) error {
			if ready {
				notify()
			}
			return failure
		}}
		changes := make(chan svc.Status, 10)
		specific, code := h.Execute(nil, make(chan svc.ChangeRequest), changes)
		if !specific || code == 0 || !errors.Is(h.err, failure) {
			t.Fatalf("SCM failure: %v %d %v", specific, code, h.err)
		}
		close(changes)
		for s := range changes {
			if !ready && s.State == svc.Running {
				t.Fatal("startup failure reported Running")
			}
		}
	}
}

func TestStopDuringStartup(t *testing.T) {
	h := &handler{app: func(ctx context.Context, ready func()) error {
		<-ctx.Done()
		ready() // late readiness must not undo StopPending
		return nil
	}}
	requests := make(chan svc.ChangeRequest, 1)
	requests <- svc.ChangeRequest{Cmd: svc.Stop}
	changes := make(chan svc.Status, 10)
	_, code := h.Execute(nil, requests, changes)
	if code != 0 {
		t.Fatal(code)
	}
	close(changes)
	for status := range changes {
		if status.State == svc.Running {
			t.Fatal("late readiness restarted stopping service")
		}
	}
}
