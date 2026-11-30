# Windows Service deployment and event records

The Windows executable runs in the foreground by default. `-service` runs the
same forwarding core under Windows Service Control Manager (SCM).
`-install-service` installs or updates its registration. It does not copy the
binary or start/restart a service. No transport framing or retry behavior changes.

## Install, start, update, and remove

Place the executable in a stable **local Windows drive** directory, such as
`C:\Program Files\WSLProxy`. Do not register an executable under `\\wsl.localhost`,
`\\wsl$`, or a network share: service availability must not depend on a WSL distro
or a user's network credentials. Protect the executable directory from writes by
untrusted local accounts. The service account needs read/execute access.

Run **PowerShell as Administrator** from that directory:

```powershell
.\wsl-proxy-server-amd64.exe -install-service -ssh-agent
Start-Service WSLProxy
Get-Service WSLProxy
```

The new service uses automatic start, the **LocalService** account, and Windows
Event Log output. The Event Viewer location is **Windows Logs → Application**,
source `WSLProxy`. `-service-name NAME` selects a separate service and event source;
use a name containing only ASCII letters, digits, hyphens, or underscores.

The installer uses `os.Executable()`, not the caller's working directory. It
stores the full quoted executable path and a complete set of runtime flags,
including `-service`. Paths, pipe names, and target names containing spaces are
preserved. Relative `-log-dir` paths are resolved against the executable's
location before registration, avoiding SCM's usual System32 working directory.

To move or update a deployment, put the new executable in its final location and
run its `-install-service` command with the desired runtime options. For example:

```powershell
& 'D:\Tools\WSLProxy\wsl-proxy-server-amd64.exe' -install-service `
    -listen 127.0.0.1:22122 -ssh-agent -log-output eventlog -log-level info
Restart-Service WSLProxy
```

Updates change only the registered executable command line. They preserve the
service's account/credentials, startup type, dependencies, recovery policy, and
other SCM settings. Runtime flags are replaced by this invocation's complete
configuration, not merged with old flags. An already running process continues
with its old configuration until restarted. Stop the service before replacing a
binary in place, since Windows may lock the running executable.

Use Services (`services.msc`) to choose the service account or startup policy.
To remove a deployment, from Administrator PowerShell:

```powershell
Stop-Service WSLProxy
sc.exe delete WSLProxy
Remove-EventLog -Source WSLProxy
```

Use Windows PowerShell 5.1 for `Remove-EventLog`. Removing the event source does
not erase existing Application log records. Remove log files and binaries only
when no longer needed. If installation fails after event-source registration,
the source can remain; rerunning the installer repairs its configuration.

## Account and agent availability

Loopback scope is not authentication. Every local process reaching the UDP port
can use the target through the **service account's** identity. The proxy never
impersonates the WSL caller. Choose an account whose target access matches the
intended deployment; changing the service account can change the exposed agent.

LocalService is a low-privilege starting point, not a guarantee of access to an
interactive user's SSH agent. Windows services run outside the desktop session.
For 1Password, user/session attribution, consent UI, pipe ACLs, and provider policy
must be tested under the actual service identity. Even selecting the same user
account does not guarantee interactive-session behavior. Foreground operation
under the desktop user remains the verified 1Password path; see
[Windows SSH-agent findings](windows-ssh-agent.md). No account passwords are
accepted on the command line or written to logs by this application.

SCM reports Running after the UDP listener is bound. Target pipes are opened
lazily per connection, so Running does not guarantee an available agent. Stop and
system shutdown cancel pending opens, close the listener and active target
handles, and join forwarding workers before reporting Stopped. Pending-state
checkpoints continue during startup/cleanup. Initialization or runtime failure
reports service-specific exit code **1**; normal stop reports **0**.

## Logging

| Flag | Behavior |
| --- | --- |
| `-log-output console` | Human-readable structured records on stderr; foreground default |
| `-log-output file -log-dir DIR` | JSON lines in `DIR\SERVICE-NAME.log` |
| `-log-output eventlog` | Windows Application log; service/install default |
| `-log-output file,eventlog -log-dir DIR` | Deliver each record to both sinks |
| `-log-level debug\|info\|warn\|error` | Minimum severity; default `info` |
| `-debug` | Alias for `-log-level debug`; cannot combine the two |

File logs rotate at approximately 10 MiB, keeping `.1`, `.2`, and `.3` backups
(about 40 MiB per instance). Existing files are appended after restart. Use a
separate directory or service name for each concurrently running instance.
Create the directory with Windows ACLs granting the chosen service account write
access. The application can create missing directories only where that account
already has permission; it does not change ACLs. For example, an administrator
can prepare a LocalService log directory before installation:

```powershell
New-Item -ItemType Directory -Force 'C:\ProgramData\WSLProxy\logs'
icacls.exe 'C:\ProgramData\WSLProxy\logs' /grant '*S-1-5-19:(OI)(CI)M'
.\wsl-proxy-server-amd64.exe -install-service -ssh-agent `
    -log-output file,eventlog -log-dir 'C:\ProgramData\WSLProxy\logs'
```

Foreground use of Event Log also requires the event source to be registered by
an elevated `-install-service` invocation. Installation does not start the service,
so it can register the source before a foreground test. Console-only output is
allowed in service mode but is normally not visible; use file and/or Event Log.

| Level | Events/reasons |
| --- | --- |
| Debug | Target pipe successfully opened |
| Info | Server starting/listening/stopped; client connected; peer close, stream close, server-shutdown disconnect |
| Warning | Unknown target or session-capacity rejection; peer receive-inactivity timeout; delivery timeout; target-open timeout |
| Error | UDP bind failure (occupied/excluded/denied port); target-open failure; forwarding or transport error; server failure |

Records have time, level, message, and stable `event` names; disconnects also have
`reason`, target, peer endpoint, and a process-local session counter. The counter
is for log correlation, **not** a wire session generation. Application payloads,
SSH keys, and signing data are never logged. Windows Event Log maps debug/info to
Information (ID 1), warn to Warning (ID 2), and error to Error (ID 3), with the
structured record as the message.

A peer RESET is sent by ordinary `Conn.Close` as well as abort paths, so it is an
info-level `peer_closed`, not evidence of a crash. A client disappearing silently
is normally a warning-level `peer_idle_timeout` after 8 seconds, or a
`delivery_timeout` when outstanding data expires. The server cannot observe a
client OS exit code, an exception, a local I/O deadline that leaves the stream
alive, or connection attempts whose datagrams never reach it. These require
client-side application logging; no new client diagnostic protocol is implied.

All requested sinks must initialize successfully or startup fails. Later sink
write errors are reported to stderr and do not prevent delivery to the other
sinks. In service mode stderr may be unavailable, so dual file/Event Log output
is useful. A service startup failure before file logging initializes is also
reported best-effort to the registered Event Log source. Logs are not a durable,
acknowledged audit protocol and do not guarantee delivery on process termination.

## Default UDP port: 22122

The new default is `127.0.0.1:22122`, replacing `127.0.0.1:55222`. Update client
addresses alongside the server, or retain the old address with `-listen`.
22122 is above 10000 and below Windows' default dynamic range, **49152–65535**.
This avoids placing the listener in that default dynamic pool, where virtual
networking can also reserve ports. It is an application default, not an IANA
allocation or a universally conflict-free Windows port.

Windows port exclusions and dynamic ranges are configurable and host-specific;
Hyper-V/WinNAT exclusions do not have one universal fixed range. Check the actual
**UDP** family you bind, especially after virtual-network changes:

```powershell
netsh interface ipv4 show excludedportrange protocol=udp
netsh interface ipv4 show dynamicportrange protocol=udp
netsh interface ipv6 show excludedportrange protocol=udp
netsh interface ipv6 show dynamicportrange protocol=udp
Get-NetUDPEndpoint -LocalPort 22122 -ErrorAction SilentlyContinue
```

Microsoft documents the [default dynamic range](https://learn.microsoft.com/en-us/windows/win32/api/winsock/nf-winsock-bind)
and the [netsh exclusion/dynamic-range commands](https://learn.microsoft.com/en-us/windows-server/administration/windows-commands/netsh-interface).
On this development host, the 2026-11-30 IPv4 UDP query reported dynamic ports
49152–65535 and the single excluded range 50000–50059; 22122 was outside both.
This observation does not establish future availability or IPv6 availability.

The actual UDP bind is authoritative for startup. On failure, an error record
includes the address, OS error, and the relevant reservation-check command. The
server does not delete Hyper-V exclusions, change system dynamic ranges, silently
pick a different service port, or retry indefinitely. Choose another checked
loopback address with `-listen` and configure clients to match. Port 0 remains
available for foreground tests; service installation/execution requires a fixed
nonzero port.

## Verification

Verified on 2026-11-30 with Go 1.26.10: repository checks, Linux race tests,
Windows AMD64 runtime tests through WSL interop, and Windows ARM64
cross-compilation. A foreground server bound the new default `127.0.0.1:22122`;
the Linux agent integration test received two valid identity replies, and Ctrl+C
produced a clean shutdown. Connection/open/close events were observed at the
expected levels without logging application payloads.

`make check`, `make build-windows WINDOWS_ARCH=arm64`, `go test -race ./...`, and
`make test-windows` cover host behavior, Windows compilation, and Windows runtime
tests. SCM handler tests exercise readiness, Stop/Shutdown, cancellation during
startup, cleanup ordering, and failure exit codes without installing a service.
Windows CLI tests exercise file logging on bind failure and named-pipe forwarding.
Event Log severity mapping is tested without writing machine-wide records.

The opt-in `TestSCMInstallUpdateAndRun` test creates a unique temporary service,
stages executables with spaces in their paths, verifies registration/update and
account/start-policy preservation, starts/stops the real executable, checks bind
failure exit status, and removes its service/source/files. It requires an elevated
Windows token and a local executable directory readable by LocalService. Build:

```sh
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go test -c \
  -o bin/server.test.exe ./cmd/wsl-proxy-server
```

Copy `server.test.exe` and the built server into a suitable local Windows
directory, then run from **Administrator PowerShell**:

```powershell
$env:WSL_PROXY_TEST_SERVICE_EXE = 'C:\Program Files\WSLProxy\wsl-proxy-server-amd64.exe'
.\server.test.exe -test.v -test.run '^TestSCMInstallUpdateAndRun$'
Remove-Item Env:WSL_PROXY_TEST_SERVICE_EXE
```

The development Windows token is not elevated, so the opt-in SCM
create/update/start test has not been run. Subsequent Linux daemon testing
confirmed an existing SCM-managed service Running as LocalService and readable
Application events. Those records reported **Access is denied** opening the
agent pipe: service-account agent access did not succeed. Windows ARM64 runtime
remains untested. See [Linux daemon findings](linux-agent.md#verification-and-the-service-account).
