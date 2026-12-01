package main

import (
	"errors"
	"fmt"
	"os"
	"time"

	"golang.org/x/sys/windows"
)

var consoleAPI = windows.NewLazySystemDLL("kernel32.dll")

// detachTaskConsole releases this process's console before background work.
// Windows 11 24H2+ skips allocation via the manifest. Older Windows may briefly
// show a newly allocated console, which closes when its last client detaches.
// FreeConsole also succeeds without a console and leaves other clients' shared
// consoles intact, so task mode needs no unreliable console-ownership heuristic.
func detachTaskConsole() error {
	if ok, _, err := consoleAPI.NewProc("FreeConsole").Call(); ok == 0 {
		return fmt.Errorf("detach task console: %w", err)
	}
	return nil
}

// attachParentConsole is called once at process startup, only for manual modes.
// It never allocates a window. Redirections (including WSL pipes and NUL) survive
// AttachConsole, which can otherwise replace the process standard-handle table.
// Go's os.File values cache those handles, so changed ones must also be rebound.
func attachParentConsole() (bool, error) {
	streams := []struct {
		id   uint32
		file **os.File
		name string
	}{
		{windows.STD_INPUT_HANDLE, &os.Stdin, "/dev/stdin"},
		{windows.STD_OUTPUT_HANDLE, &os.Stdout, "/dev/stdout"},
		{windows.STD_ERROR_HANDLE, &os.Stderr, "/dev/stderr"},
	}
	redirected := make(map[uint32]windows.Handle)
	for _, stream := range streams {
		h, err := windows.GetStdHandle(stream.id)
		if err != nil || h == 0 || h == windows.InvalidHandle {
			continue
		}
		var mode uint32
		if _, err := windows.GetFileType(h); err == nil && windows.GetConsoleMode(h, &mode) != nil {
			redirected[stream.id] = h
		}
	}
	const attachParentProcess = 0xffffffff
	ok, _, err := consoleAPI.NewProc("AttachConsole").Call(attachParentProcess)
	attached := ok != 0 || errors.Is(err, windows.ERROR_ACCESS_DENIED)
	if !attached && !errors.Is(err, windows.ERROR_INVALID_HANDLE) && !errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
		return false, fmt.Errorf("attach parent console: %w", err)
	}
	for _, stream := range streams {
		if h, ok := redirected[stream.id]; ok {
			if err := windows.SetStdHandle(stream.id, h); err != nil {
				return attached, err
			}
		}
		h, err := windows.GetStdHandle(stream.id)
		if err != nil || h == 0 || h == windows.InvalidHandle {
			continue
		}
		if (*stream.file).Fd() != uintptr(h) {
			*stream.file = os.NewFile(uintptr(h), stream.name)
		}
	}
	return attached, nil
}

// consoleShutdown replaces the Ctrl handler reset by AttachConsole. It cancels
// the shared server context on Ctrl+C/Break. On console close/shutdown it briefly
// waits for cleanup before Windows terminates the process. The caller closes
// done after shutdown and unregisters this process-global handler before exit.
func consoleShutdown(cancel func(), done <-chan struct{}) (func(), error) {
	setHandler := consoleAPI.NewProc("SetConsoleCtrlHandler")
	callback := windows.NewCallback(func(event uint32) uintptr {
		switch event {
		case windows.CTRL_C_EVENT, windows.CTRL_BREAK_EVENT:
			cancel()
			return 1
		case windows.CTRL_CLOSE_EVENT, windows.CTRL_LOGOFF_EVENT, windows.CTRL_SHUTDOWN_EVENT:
			cancel()
			select {
			case <-done:
			case <-time.After(4 * time.Second):
			}
			return 1
		}
		return 0
	})
	if ok, _, err := setHandler.Call(callback, 1); ok == 0 {
		return nil, fmt.Errorf("install console shutdown handler: %w", err)
	}
	// A launcher using CREATE_NEW_PROCESS_GROUP may have disabled Ctrl+C for
	// this process. Explicitly enable it after installing our handler.
	if ok, _, err := setHandler.Call(0, 0); ok == 0 {
		setHandler.Call(callback, 0)
		return nil, fmt.Errorf("enable console interrupts: %w", err)
	}
	return func() { setHandler.Call(callback, 0) }, nil
}
