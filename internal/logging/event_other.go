//go:build !windows

package logging

import (
	"errors"
	"io"
	"log/slog"
)

func openEventLog(string, *slog.HandlerOptions) (slog.Handler, io.Closer, error) {
	return nil, nil, errors.New("Windows Event Log is only available on Windows")
}
