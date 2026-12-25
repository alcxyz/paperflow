# ADR-007: Generated systemd/launchd service definitions

**Status:** Accepted
**Date:** 2026-04-21
**Updated:** 2026-12-25 (dry-run, reinstalling and stop failures, per [#21](https://github.com/alcxyz/paperflow/issues/21); Windows, per [#7](https://github.com/alcxyz/paperflow/issues/7))
**History:** [replaced text](archive/ADR-007-systemd-launchd-service-generation-history.md)
**Applies to:** `cmd/paperflow/service_cmd.go`, `cmd/paperflow/service_windows.go`

## Context

Paperflow runs as a long-lived background process. Users need a way to start it at login and restart it on failure. Linux uses systemd and macOS uses launchd, each with different configuration formats. Asking users to write service files manually is error-prone and creates a support burden.

## Decision

The `paperflow service install` command generates and installs a platform-appropriate service definition (systemd user unit on Linux, launchd plist on macOS). CLI flags passed to the install command are embedded in the generated service definition, so the service runs with the same configuration the user tested interactively, `--dry-run` included. The service runs as a user-level unit (not system-level), requiring no elevated privileges.

On Windows the command registers a scheduled task named after the user, through the task commands of Windows PowerShell:

- It runs while the user is logged on, with their normal rights, so it can show notifications and reach their files.
- A second trigger fires every five minutes and does nothing while paperflow runs. It starts paperflow again after a failure, because Task Scheduler does not treat an error exit as a reason to restart.
- `conhost.exe --headless` gives paperflow a console without a window.
- The service commands stop paperflow by setting a named event, on which it finishes its files as after `SIGTERM`. Ending a task gives its program no signal, and only ends `conhost.exe`. paperflow therefore stops in the same way when its parent process ends.
- The event exists as long as paperflow runs. The service commands wait until it is gone, and a second paperflow for the same task does not start.
- The log goes to a file, `%LocalAppData%\paperflow\paperflow.log` by default. A file over 10 MiB is set aside at the next start.

## Alternatives Considered

- **Ship static service files in the repo:** Would not reflect user-specific paths or flags. Every user's binary location and config differ.
- **Require manual service setup:** Documented in a README section. Rejected because it is the most common source of "it doesn't work" issues in similar tools.
- **Supervisor/process manager dependency:** Tools like supervisord or pm2 add unnecessary runtime dependencies and contradict the single-binary philosophy (ADR-001).
- **Windows service through the Service Control Manager or NSSM:** Needs administrator rights to install, runs outside the user's session, where it cannot show notifications, and NSSM is another program to install.
- **Windows Startup folder or Run registry key:** Simple, but would not restart paperflow after a failure, and gives no status.

## Consequences

- Installation is a single command with no manual file editing.
- User-level services mean no `sudo` or root access is needed.
- Running `service install` again replaces the definition and restarts the service with the new flags. There is no separate update command.
- The generated service definitions are minimal and opinionated (e.g., `Restart=on-failure` for systemd). Users who need custom service behavior can use the generated file as a starting point.
- A service that cannot be stopped keeps its definition: `service uninstall`, and replacing a loaded launchd agent, report the error instead of leaving a running service without a file to manage it with.
- On Windows, `service uninstall` and installing again report an error if paperflow needs more than 30 seconds to finish its files. The task is then unchanged. Logging off does not wait for it.
