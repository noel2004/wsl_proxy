package main

// The checked-in COFF resources embed app.manifest in both supported Windows
// architectures. Normal builds use only Go; regeneration uses this pinned tool
// on the build host and adds no dependency to the executable.
// Regenerate with: go generate resources_windows.go
//go:generate go run github.com/akavel/rsrc@v0.10.2 -arch amd64 -manifest app.manifest -o resources_windows_amd64.syso
//go:generate go run github.com/akavel/rsrc@v0.10.2 -arch arm64 -manifest app.manifest -o resources_windows_arm64.syso
