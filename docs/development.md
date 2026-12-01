# Development guide

## Current state

The module is `github.com/noel2004/wsl_proxy`, requiring Go 1.26.0 and preferring
the Go 1.26.10 toolchain. The transport package implements reliable UDP streams
with deterministic state-machine tests and Linux/Windows UDP integration tests.
The public client wrapper, bounded forwarding core, Windows named-pipe adapter,
Windows console application, and leveled console, file, and Windows Event Log
outputs are implemented.
The Linux `wsl-proxy-agent` daemon adds a private Unix-socket wrapper and
POSIX-shell exports. The Windows adapter uses `golang.org/x/sys/windows` for
typed Win32 pipe calls and builds with CGO disabled.

The behavioral contract is in [protocol.md](protocol.md). The implemented wire
encoding, lifecycle, and API are specified in [wire-v1.md](wire-v1.md).

## Code boundaries

| Location | Responsibility |
| --- | --- |
| `cmd/wsl-proxy-server/` | Windows console entry point, flags, and configuration |
| `cmd/wsl-proxy-agent/` | Linux daemon/foreground entry point, re-exec readiness, and shell exports |
| `internal/agent/` | Private Unix socket ownership, bounded client connections, and forwarding via the public client library |
| `client/` | Importable Go client library and connection API |
| `internal/transport/` | Platform-independent packet codec, connection state, windows, ACKs, retries, and scheduling |
| `internal/server/` | Target registry, admission, connection lifecycle, and forwarding |
| `internal/target/` | Windows resource adapters, beginning with named pipes |
| `internal/logging/` | Leveled console output, rotating JSON log files, and Windows Event Log records |
| `internal/testpipe/` | Isolated Windows named-pipe fixtures for runtime tests |
| `e2e-bench/` | Configurable in-process datagram network, end-to-end benchmark, and transport client usage example |
| `formal/transport/` | Quint abstraction of established transport lifecycle, fault scenarios, and finite-state liveness checks |

Keep the transport testable on Linux without a running Windows host. Use Windows
build constraints or `_windows.go` files for platform-specific implementation.
Prefer dependencies that preserve straightforward cross-compilation without
CGO. Do not introduce KCP or QUIC as the transport without revisiting the agreed
custom-stack decision.

## Build and test workflow

Run the complete setup checks with:

```sh
make check
```

This checks formatting, runs vet and tests, and compiles current packages for the
host and Windows AMD64. Transport tests include simulated loss, duplication,
reordering, wraparound, backpressure, retries, and live UDP stream behavior.
Individual Go checks are:

```sh
go test ./...
go vet ./...
go build ./...
```

The separate Node project in `formal/` checks the Quint lifecycle model. From that
directory, run `npm ci` and `npm run check` with Node.js 22+ and Java available.
TLC checks eventual peer closure under scheduler fairness and finite packet
lifetime; this is a finite abstraction, not verification of the Go implementation.
See the [formal model guide](../formal/README.md) for bounds and first results.

`go test -v -count=1 ./e2e-bench` runs the full transport over an in-process
datagram pair with configurable random loss and Gaussian latency. Edit
`e2e-bench/config.json`; see the [benchmark guide](../e2e-bench/README.md) for
alternate profiles and `-bench` mode. This is a real-time performance trial;
its simulator correctness tests use virtual time through `testing/synctest`.

Use `make fmt` to format code, including files behind Windows build constraints,
and `make build-windows WINDOWS_ARCH=arm64` to cross-compile the packages and
executable for Windows ARM64. `GO` and `WINDOWS_ARCH` are
overridable Make variables.

Run transport tests with the race detector when the development toolchain supports
it (`go test -race ./...`). The packet decoder can be fuzzed with
`go test ./internal/transport -run=^$ -fuzz=FuzzDecode -fuzztime=10s`.
Use a simulated clock and datagram network for loss and timing cases instead
of wall-clock sleeps. Tests must verify observable ordering, reliability,
backpressure, and lifecycle behavior rather than mirror private helper logic.

Build the Windows AMD64 executable with:

```sh
make build-windows
./bin/wsl-proxy-server-amd64.exe -ssh-agent
```

Use `WINDOWS_ARCH=arm64` for an ARM64 Windows host; the artifact is then
`bin/wsl-proxy-server-arm64.exe`. Windows cross-compilation does not execute tests.

Both Windows builds use the console subsystem and embed
`cmd/wsl-proxy-server/app.manifest` as resource ID 1. Go links the checked-in
architecture-specific `.syso` files. After editing the manifest, regenerate both
files from the repository root with
`go generate cmd/wsl-proxy-server/resources_windows.go`. Windows tests compare
the embedded resource with the source XML and exercise console allocation,
detachment, and interactive Ctrl+C shutdown. See the
[Task Scheduler setup](windows-logon-task.md) for the windowless launch arguments.

Under WSL with interop enabled, run the built Windows executable from the Linux
shell for foreground integration testing. Test UDP communication in the actual
mirrored-network configuration before relying on localhost connectivity. Check
foreground operation under the launching user's Windows identity.

Run `make test-windows` from WSL to execute the Windows test suite through
interop. It creates isolated named-pipe fixtures and skips the real agent unless
explicitly selected. With the Windows CLI running, use
`WSL_PROXY_TEST_ADDR=127.0.0.1:22122 go test -v -count=1 ./client -run TestWindowsAgentInterop`
to request public identities through the full Linux/Windows path. See
[Windows SSH-agent findings](windows-ssh-agent.md) for exact scope and results.

Build the Linux/WSL daemon with `make build-linux` (optional `LINUX_ARCH=arm64`
for cross-compilation). Use `eval "$(./bin/wsl-proxy-agent -s)"` to configure the
current shell. The opt-in public-identity-only check uses stock `ssh-add -l`:

```sh
WSL_PROXY_TEST_ADDR=127.0.0.1:22122 \
  go test -v -count=1 ./cmd/wsl-proxy-agent -run '^TestWindowsSSHAdd$'
```

The live SSH-agent check only enumerates public identities.

## Windows build signing

On Ubuntu, install the signing tools once with
`sudo apt install --no-install-recommends openssl osslsigncode`.
The build uses OpenSSL 3.x, `flock` from util-linux, and GNU coreutils on the
Linux build host. Both `make build-windows` and the Windows step of `make check`
sign the server executable with SHA-256 and verify it before replacing the
artifact in `bin/`. Signing works offline.

The first build generates a self-signed RSA code-signing certificate valid for
ten years. Both architectures and future builds reuse the identity in
`${XDG_DATA_HOME:-$HOME/.local/share}/wsl-proxy/signing/`. Keep `key.pem`
private. It is stored unencrypted for unattended builds, with owner-only access.
`cert.pem` is the public certificate. Windows reports an untrusted publisher
unless the machine already trusts this certificate. Trust configuration is a
separate Windows administrator or user decision.

The [deployment certificate](../deploy/wsl-proxy-signing.cer) is a DER copy
of the public certificate for the current AMD64 and ARM64 executables. A build
host that generates its own signing identity needs its own deployment certificate.

To check the executable against your local certificate and display its signer:

```sh
osslsigncode verify -CAfile "${XDG_DATA_HOME:-$HOME/.local/share}/wsl-proxy/signing/cert.pem" \
  -in bin/wsl-proxy-server-amd64.exe
```

## Implementation milestones

1. Completed: version 1 packet codec, OPEN/OPENED retries, FIFO ID quarantine,
   reliable FIN, best-effort RESET, and explicit receive limits.
2. Completed: configurable transport, deterministic fault simulation, UDP stream
   integration tests, and concurrency checks.
3. Completed: public client library, Windows foreground server, fixed target
   registry, bounded forwarding, and failure propagation.
4. Completed for local development: Windows byte-pipe adapter, custom target
   arguments, Windows runtime tests, and actual WSL-to-1Password identity queries.
   Only loopback binds are accepted. Authentication and broader deployment remain
   future work; native OpenSSH runtime/signing still need verification.
5. Implemented: Linux Unix-socket SSH-agent daemon on the public client library,
   with detached/foreground modes and shell exports. See [linux-agent.md](linux-agent.md).

Keep connection admission, buffer budgets, and target handles bounded. Treat the
65,535 connection ceiling as a design capacity until actual load testing
establishes practical limits.

## Completion criteria

A transport change is complete when relevant deterministic tests pass, Linux
library checks pass, and the Windows server cross-compiles. Changes to named-pipe
or console behavior additionally need actual Windows verification, or an explicit
record that this part could not be tested. Update the protocol whenever observable
wire behavior changes.
