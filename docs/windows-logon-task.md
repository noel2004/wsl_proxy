# Run the Windows proxy at sign-in

Task Scheduler can run the proxy in the desktop session that owns the SSH agent.
Build with `make build-windows`, then copy `bin/wsl-proxy-server-amd64.exe` to a
stable Windows directory. Use the ARM64 build on an ARM64 host.

1. In **Task Scheduler**, select **Create Task**. On **General**, name the task
   `WSLProxy`, select your desktop account, and choose **Run only when user is
   logged on**.
2. On **Triggers**, add **At log on** for that user.
3. On **Actions**, select **Start a program**. Use **Browse** to select the
   executable itself. For example, use these fields for a copy in `C:\Tools\WSLProxy`.

   | Field | Value |
   | --- | --- |
   | Program/script | `C:\Tools\WSLProxy\wsl-proxy-server-amd64.exe` |
   | Add arguments | `-logon-task -ssh-agent` |
   | Start in | `C:\Tools\WSLProxy` |

4. On **Settings**, clear **Stop the task if it runs longer than** for
   continuous operation. On a laptop, clear the AC-power conditions if you want
   the proxy to run on battery.
5. Save the task and select **Run** to try it immediately. **Event Viewer →
   Windows Logs → Application** shows the `server_started` record under source
   `WSLProxy`. With the [Linux daemon](linux-agent.md) running, `ssh-add -l`
   checks that the agent is reachable. Select **End** to stop the proxy.

The task owns a single proxy process. Its default address is
`127.0.0.1:22122`, and its default log destination is `eventlog`. To write to
a file instead, append `-log-output file -log-dir logs`. A relative log
directory is resolved from the executable's directory.

On Windows 11 24H2 (build 26100) and later, the embedded `detached` policy
suppresses console allocation when Windows launches the task. On older
releases, `-logon-task` releases the console at startup, so a window may flash
briefly. For interactive use, launch the executable from a terminal with
`-ssh-agent` to see readiness and use Ctrl+C.
[Microsoft's console allocation policy](https://learn.microsoft.com/en-us/windows/console/console-allocation-policy)
