//go:build !windows

package logging

import (
	"errors"
	"io"
	"log/slog"
)

func openEventLog(*slog.HandlerOptions) (slog.Handler, io.Closer, error) {
	return nil, nil, errors.New("Windows Event Log is only available on Windows")
}
