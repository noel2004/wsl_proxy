// Package service registers and runs the shared server core under Windows SCM.
// It owns service lifecycle and executable-path updates, not target configuration
// or forwarding. Foreground execution remains the application's default.
package service
