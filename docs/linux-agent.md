# Linux/WSL SSH-agent daemon

`wsl-proxy-agent` exposes a private Unix-domain socket for Linux `ssh`, `ssh-add`,
and Git-over-SSH. It forwards the existing Windows agent through the public Go
client library. It does not load, store, or extract private keys and does not
replace the Windows provider's authorization policy.

## Build and use

With the Windows proxy listening (normally `127.0.0.1:22122`):

```sh
make build-linux
eval "$(./bin/wsl-proxy-agent -s)"
ssh-add -l
```

The command detaches by default and prints POSIX-shell assignments for
`SSH_AUTH_SOCK` and `SSH_AGENT_PID`, plus an `echo Agent pid ...` command.
`-s` is optional. Use `eval` only on the output of the trusted local executable.
Paths are shell-quoted, including spaces and apostrophes. The command cannot
change its parent shell's environment without evaluating those assignments.

`ssh-add -l` only enumerates public identity fingerprints. Normal SSH signing
requests still pass through to the Windows provider and may require its consent.
Private keys remain with that provider. The daemon is a byte-stream adapter, not
a separate key store or a full implementation of the `ssh-agent` command-line
interface: csh output, command execution, key lifetimes, and `ssh-agent -k` are
not implemented.

Choose another Windows endpoint or configured target:

```sh
eval "$(./bin/wsl-proxy-agent -server 127.0.0.1:22123 -target ssh-agent)"
```

Stop the daemon started by this shell and clear its variables:

```sh
kill "$SSH_AGENT_PID"
unset SSH_AUTH_SOCK SSH_AGENT_PID
```

SIGTERM and Ctrl+C in foreground mode stop acceptance, cancel pending connections,
close active Unix/UDP connections, and remove the owned socket. Automatically
created private directories are removed when empty. SIGKILL or a WSL crash cannot
run cleanup; remove a stale socket/directory only after confirming its daemon is
gone. Existing socket paths are never automatically unlinked, even if stale.

Avoid starting a new daemon on every shell startup without tracking the old one.
The exported PID belongs to this daemon. Applications launched from the shell
inherit these variables. Already-running applications may retain an older socket
setting.

## Socket paths, diagnostics, and foreground mode

By default, the socket is `agent.sock` in a freshly created mode-0700 directory
under the temporary directory (normally `/tmp/wsl-proxy-agent-*`). The socket is
mode 0600. `-a` accepts an explicit path, but its directory must already exist,
be owned by the effective Linux user, and have no group/other permission bits:

```sh
mkdir -p "$HOME/.ssh/wsl-proxy"
chmod 700 "$HOME/.ssh/wsl-proxy"
eval "$(./bin/wsl-proxy-agent -a "$HOME/.ssh/wsl-proxy/agent.sock" \
    -log-file "$HOME/.ssh/wsl-proxy/agent.log")"
```

The full socket path must be shorter than 108 bytes. Prefer the Linux filesystem;
Windows-mounted filesystems may not enforce the required Unix permissions.
Cleanup verifies the socket inode and does not delete a replacement file. A
user-specified socket directory is never removed.

For troubleshooting or a process supervisor, run:

```sh
./bin/wsl-proxy-agent -foreground -server 127.0.0.1:22122
```

Foreground mode prints the same export lines before serving; copy them into a
second shell. Do not use command substitution around foreground mode, which runs
until stopped. `-D` is an alias for `-foreground`. A supervisor may use a fixed
`-a` path and configure that path as `SSH_AUTH_SOCK` in client environments.

Foreground diagnostics go to stderr by default. Detached diagnostics are discarded
unless `-log-file PATH` is specified. The file is opened in append mode, created
with mode 0600, and must have an existing parent directory. It is not automatically
rotated. Logs contain failures and endpoint/target metadata, not application bytes,
keys, or signatures. Log-file setup failures prevent startup and emit no exports.

| Flag | Default | Meaning |
| --- | --- | --- |
| `-server` | `127.0.0.1:22122` | Windows UDP host:port |
| `-target` | `ssh-agent` | Configured logical Windows target |
| `-a` | New private temporary socket | Explicit Unix socket path |
| `-s` | POSIX shell output | Compatibility spelling for the default output |
| `-foreground`, `-D` | false | Remain attached to the terminal/supervisor |
| `-log-file` | Unset | Append diagnostics to a file |
| `-max-sessions` | 128 | Maximum local connections, including pending Windows opens |
| `-connect-timeout` | 5s | Limit on transport opening; the default transport also caps opening at 5s |

## Connection behavior and limits

One local connection gets one independent transport stream and Windows pipe
handle. Multiple SSH clients can connect concurrently. The bridge never shares
one agent byte stream between unrelated clients and never reconnects/replays an
existing request after a failure. New local clients can connect after Windows
recovers without restarting the Linux daemon.

Startup readiness means the local socket is listening. Each local client opens
its own UDP stream to the Windows proxy. If Linux receives an ICMP port
unreachable for the server address, the daemon logs `connection refused` and
closes that client's Unix connection immediately. If packets are silently
dropped, the daemon retries until `-connect-timeout` or the transport's
five-second opening deadline, whichever comes first. In both cases the daemon
stays available for the next client.

A Windows target-open failure also closes the client's connection. Check the
Windows proxy's configured log output for the pipe error. Once the stream
opens, agent requests can wait for provider approval while transport keepalive
and failure timers remain active.

The default 128-session limit bounds the bridge's copy buffers to 8 MiB, plus the
per-connection transport windows, workers, and OS buffers. Capacity exhaustion
closes excess local clients instead of queuing unbounded work. Local EOF closes
the entire exchange; finish reading replies before closing/half-closing a local
client. Windows named pipes do not support request-side half-close.

Private Unix socket permissions restrict local Linux users. They do not add
authentication to the Windows UDP endpoint. The existing trusted-local-host,
loopback server, and mirrored-networking assumptions still apply. See
[Windows SSH-agent access boundary](windows-ssh-agent.md#access-boundary) for
the Windows identity used to open the pipe.

## Verification

Tests use isolated Unix sockets and fake transport/target peers for concurrent
transfers, EOF, admission limits, shutdown during I/O/opening, target failure,
socket permissions, safe cleanup, shell quoting, daemon readiness, and failed
startup. Tests do not use real keys by default.

The opt-in stock OpenSSH check launches a temporary daemon, runs `ssh-add -l`
twice, logs only identity counts, then terminates that daemon:

```sh
WSL_PROXY_TEST_ADDR=127.0.0.1:22122 \
  go test -v -count=1 ./cmd/wsl-proxy-agent -run '^TestWindowsSSHAdd$'
```

This test does not add/remove keys, request signatures, perform SSH login, or
access private-key files. It requires Linux `ssh-add` on PATH.

On 2026-11-30, a foreground Windows proxy under the desktop account served two
stock `ssh-add -l` queries through the detached Linux daemon. Each returned five
public identities.
