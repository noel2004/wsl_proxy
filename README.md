# WSL proxy

A Go project for accessing Windows-hosted communication resources from Linux
under WSL. The first use case is forwarding a byte stream to the Windows OpenSSH
agent named pipe.

The Windows console application proxies a configured local named pipe over the custom
reliable UDP transport. Its default pipe works with Windows OpenSSH and 1Password's
SSH agent. The `client` package provides a reusable `net.Conn`-compatible Go API.
The Linux `wsl-proxy-agent` daemon exposes a private Unix socket for ordinary SSH
clients.

## Install the Linux SSH-agent daemon

Build and install the local source from the repository root in WSL.

```sh
go install ./cmd/wsl-proxy-agent
```

Add this to `~/.bashrc` in place of any existing `ssh-agent` startup command.
Use your Go install directory in the `PATH` line if you configure `GOBIN` or
use a custom `GOPATH`.

```bash
export PATH="$HOME/go/bin:$PATH"

if [[ $- == *i* && ! -S ${SSH_AUTH_SOCK:-} ]] &&
    wsl_proxy_env=$(wsl-proxy-agent -s); then
    eval "$wsl_proxy_env" >/dev/null
    trap "if [[ -S ${SSH_AUTH_SOCK@Q} ]]; then
        kill $SSH_AGENT_PID 2>/dev/null || true
    fi" EXIT
fi
unset wsl_proxy_env
```

Interactive shells with an existing agent socket reuse it. A shell that starts
the proxy exports `SSH_AUTH_SOCK` and `SSH_AGENT_PID` and stops it on exit. If
your `.bashrc` already has an `EXIT` trap, incorporate the cleanup into it.
Start the [Windows server](#run-the-windows-server-from-wsl), then open a new
WSL shell and run `ssh-add -l`.

## Run the Windows server from WSL

Install the Linux build tools `openssl` (3.x) and `osslsigncode`. Each Windows
server build creates an Authenticode signature using your local development
certificate. See [Windows build signing](docs/development.md#windows-build-signing)
for setup and verification.

```sh
make build-windows
./bin/wsl-proxy-server-amd64.exe -ssh-agent
```

The default UDP address is `127.0.0.1:22122`, and the logical target name is
`ssh-agent`. Use `-listen`, `-target`, and `-pipe` to change them; `-help` lists
all options. On Windows, `-ssh-agent` is shorthand for
`-pipe '\\.\pipe\openssh-ssh-agent'`; use one or the other. The command and
these flags exist only in Windows builds; Linux/macOS aliases are not implemented.
Ctrl+C stops the foreground process and closes its active connections.

The server prints its listening address to stdout and logs to stderr. To also
write rotating JSON logs to `logs\WSLProxy.log` alongside the executable, add
`-log-output console,file -log-dir logs`. To also log to **Event Viewer →
Windows Logs → Application**, use `-log-output console,eventlog` and look for
source `WSLProxy`. Use `-log-level` to select `debug`, `info` (default), `warn`,
or `error`.

To start the proxy at sign-in without a console window, launch the same executable
directly from Task Scheduler with `-logon-task -ssh-agent`. Task runs log to the
Windows Application log by default. See the [Task Scheduler setup](docs/windows-logon-task.md).

Only loopback binds are accepted. The transport has no authentication or
encryption: local clients can access the agent through the proxy's Windows
identity. Use this initial version only on a trusted local host. For 1Password,
enable its SSH agent and run the proxy as the desktop user who owns the agent.
See [Windows SSH-agent findings](docs/windows-ssh-agent.md) for protocol details,
access implications, and troubleshooting.

Connect from Go using the logical name, without a Windows path:

```go
conn, err := client.DialContext(ctx, "127.0.0.1:22122", "ssh-agent", client.DefaultConfig())
if err != nil {
    return err
}
defer conn.Close()
// Send and receive ordinary SSH-agent protocol frames on conn.
```

Import `github.com/noel2004/wsl_proxy/client`. A successful dial confirms the
transport; target-open failures are reported by stream I/O. For ordinary Linux
`ssh`/`ssh-add`, use the Unix-socket daemon below; `SSH_AUTH_SOCK` cannot point at
a UDP address.

### Smart App Control on Windows

The Windows server executable is signed with a self-signed Authenticode
certificate. That signature alone cannot satisfy Smart App Control (SAC), even
if you import the certificate into the local machine's trusted certificate
store. When Microsoft has no reputation verdict for an app, SAC requires a
signature from a CA in the Microsoft Trusted Root Program.
See the [Microsoft SAC overview](https://learn.microsoft.com/en-us/windows/apps/develop/smart-app-control/overview).

The repository provides a custom App Control for Business (WDAC) policy modeled
on SAC. It retains Microsoft's Intelligent Security Graph reputation checks and
adds an explicit allow rule for executables signed with the
[WSL Proxy deployment certificate](deploy/wsl-proxy-signing.cer). If your build
uses a different signing certificate, build the policy with that certificate.

The [WDAC deployment guide](deploy/WDAC/README.md) and policy files are in
[`deploy/WDAC`](deploy/WDAC). The guide covers deploying the policy with CiTool,
turning off built-in SAC, validating in Audit Mode, and switching the custom
policy to Enforcement Mode.

## Run the Linux SSH-agent daemon

```sh
make build-linux
eval "$(./bin/wsl-proxy-agent -s)"
ssh-add -l
```

The daemon detaches, creates a private Unix socket, and prints `SSH_AUTH_SOCK` and
`SSH_AGENT_PID` exports. It connects each local client to `127.0.0.1:22122`, target
`ssh-agent`. Override the endpoint with `-server HOST:PORT`, choose a socket with
`-a PATH`, or use `-foreground` for diagnostics. Stop it with
`kill "$SSH_AGENT_PID"` and `unset SSH_AUTH_SOCK SSH_AGENT_PID`.

Each local connection opens the Windows pipe on demand. See the
[Linux daemon guide](docs/linux-agent.md) for lifecycle, limits, logging, and
read-only testing.

## Development setup

The module path is `github.com/noel2004/wsl_proxy`. Go 1.26.0 or newer is required;
the preferred development toolchain is Go 1.26.10.

```sh
go version
make check
```

`make check` verifies formatting, runs vet and tests, and builds the current
packages for the host and Windows AMD64. Transport tests cover reliability,
flow control, timers, and stream lifecycle. Use
`make build-windows WINDOWS_ARCH=arm64` for a Windows ARM64 compile check.

Run Windows tests through WSL interop with `make test-windows`. With the foreground
server running in another terminal, verify the live Windows agent from Linux:

```sh
WSL_PROXY_TEST_ADDR=127.0.0.1:22122 go test -v -count=1 ./client -run TestWindowsAgentInterop
```

This opt-in check requests public identities twice and logs only their count.

Run the configurable in-process end-to-end benchmark and client usage example:

```sh
go test -v -count=1 ./e2e-bench
```

[e2e-bench/config.json](e2e-bench/config.json) controls packet loss, Gaussian
latency, segment sizes, and total payload volume. The standard workload verifies
4 MiB in sequential random 4–16 KiB segments and logs speed, ACK sizes, and
DATA resend ratios. See the [benchmark guide](e2e-bench/README.md)
for metrics, custom profiles, and Go benchmark mode. Select the `standard`,
`throttle`, `network`, or `limited` preset with `-args -bench-scene=network`
or `E2E_BENCH_SCENE=network`.

## Architecture

```text
Linux application
    |
Go client library
    |
Custom reliable UDP transport
    |
Windows server
    |
Startup-configured Windows target
```

The Linux side retains its reusable Go library, with `wsl-proxy-agent` as a Unix
socket wrapper for ordinary SSH clients. The connection abstraction is an
ordered bidirectional byte stream implementing `net.Conn`. `client.Config`,
`client.Conn`, `client.DefaultConfig`, and `client.DialContext` expose the transport API.

Available targets are fixed by server startup configuration. Clients select
among those targets rather than asking the server to open arbitrary host paths.
Each logical connection uses its own target handle.

Development takes place on Linux, normally WSL. Windows executables are
cross-compiled and can be launched through WSL interop. Mirrored networking is
the baseline network environment.

## Transport decisions

The project implements its own UDP transport. It uses independent sequence
spaces in both directions, fixed maximum window sizes, selective batched ACKs,
per-packet retry eligibility, exponential backoff on missing ACK progress, and
receiver-advertised capacity. Sequence counters wrap at uint32 boundaries.

The server supports an admission ceiling of 65,535 logical connections, using
FIFO ID allocation and quarantine before reuse. Keepalive maintains quiet
connections; initial timing is 2 seconds for keepalive and 8 seconds for receive
inactivity expiry. Session generations are intentionally omitted, with the
remaining stale-packet ambiguity documented in the protocol.

## Documentation

- [Transport protocol](docs/protocol.md): agreed behavior, initial configuration,
  implementation boundaries, and validation expectations.
- [Wire version 1](docs/wire-v1.md): packet encoding, lifecycle, configuration,
  Go API, and implementation limits.
- [Development guide](docs/development.md): planned package boundaries, build
  workflow, and implementation milestones.
- [Linux SSH-agent daemon](docs/linux-agent.md): shell exports, Unix socket setup, lifecycle, and verification.
- [Windows SSH-agent findings](docs/windows-ssh-agent.md): named-pipe behavior,
  OpenSSH/1Password compatibility, CLI configuration, and Windows/WSL results.
- [Formal models](formal/README.md): Quint transport lifecycle model, exhaustive
  eventual-closure check, assumptions, and counterexamples.
- [Agent guidance](AGENTS.md): repository instructions for future development.

Start with the protocol before changing transport behavior. Client authorization
and broader deployment remain future work.
