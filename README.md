# paperflow

A file organizer and [Paperless-ngx](https://docs.paperless-ngx.com/) ingestion tool. Watches a directory for new files, sorts them into structured subdirectories by type and date, and optionally ingests them into Paperless-ngx via local directory or API.

Single binary for Linux and macOS, with [experimental Windows support](#windows-experimental). Batched notifications.

## How it works

```
~/Documents/
  invoice.pdf        <-- you drop a file here
  receipt.jpg

       |
       v  paperflow sorts by type + file date

~/Documents/
  pdf/2026/04/invoice.pdf
  images/2026/04/receipt.jpg

       |
       v  paperflow ingests to Paperless (if enabled)

~/paperless-ingest/invoice.pdf   (directory mode)
       -- or --
POST /api/documents/post_document/  (API mode)
```

## Features

- **File watching** -- monitors a directory for new or moved files using OS-native events (inotify on Linux, kqueue on macOS, ReadDirectoryChangesW on Windows)
- **Configurable type-based sorting** -- files are moved into subdirectories based on extension, fully customizable via config
- **Date-based structure** -- sorted files are placed in `<type>/<year>/<month>/` based on the file's modification time
- **Paperless ingestion** -- ingestible file types are forwarded to Paperless-ngx via one of:
  - `directory` -- copies to a local ingest directory that Paperless watches (written atomically, so Paperless never sees a partial document; on some network shares, an empty file can be there first, for as long as it takes to read the document once more)
  - `api` -- uploads directly to the Paperless-ngx REST API, one file at a time and up to 50 MiB each (larger files are sorted but not uploaded)
  - `none` -- sorting only, no ingestion
- **Collision handling** -- if a file with the same name already exists at the destination, a timestamp suffix is appended (e.g. `invoice_1775660096.pdf`) rather than overwriting it
- **Batched notifications** -- multiple files processed in quick succession produce a single summary notification instead of one per file, plus a notification when ingestion fails
- **Startup notification** -- confirms the watch directory and ingest mode on startup
- **Config check** -- invalid settings are reported at startup instead of failing later
- **API auth check** -- verifies Paperless API connectivity and token validity before starting the watcher (fails fast on bad credentials)
- **Settle delay** -- waits until a file has been quiet for `settle_delay` (default `2s`) before processing it, coalescing duplicate filesystem events and giving slow writers time to finish
- **Exclude patterns** -- glob-based patterns to ignore files (e.g. `*.tmp`, `~$*`), case-sensitive on every system
- **Interactive setup** -- `paperflow init` walks you through configuration
- **Service installer** -- `paperflow service install` sets up systemd (Linux), launchd (macOS) or a scheduled task (Windows) automatically
- **XDG-compliant** -- config stored in `~/.config/paperflow/` (`%AppData%\paperflow\` on Windows)

## Installation

### Homebrew

```bash
brew install alcxyz/tap/paperflow
```

### Arch Linux (AUR)

```bash
yay -S paperflow-bin
```

### Nix flake

```nix
# flake.nix
{
  inputs.paperflow.url = "github:alcxyz/paperflow";

  # Use as: inputs.paperflow.packages.${system}.default
}
```

### Go

```bash
go install github.com/alcxyz/paperflow/cmd/paperflow@latest
```

### From source

```bash
git clone https://github.com/alcxyz/paperflow.git
cd paperflow
go build -o paperflow ./cmd/paperflow
```

### GitHub releases

Pre-built binaries for Linux, macOS and Windows (amd64/arm64) are available on the [releases page](https://github.com/alcxyz/paperflow/releases).

### Windows (experimental)

Windows support is tested automatically on Windows Server, but nobody has confirmed it on a desktop yet. Please [report](https://github.com/alcxyz/paperflow/issues/7) what works and what does not, in particular whether notifications appear.

1. Download the `windows` zip file for your processor from the [releases page](https://github.com/alcxyz/paperflow/releases) and extract `paperflow.exe` to a permanent folder, for example `%LocalAppData%\Programs\paperflow`.
2. In a terminal in that folder, run `.\paperflow.exe init`, then `.\paperflow.exe validate`.
3. Run `.\paperflow.exe service install` to start paperflow now and at each logon.

The program is not signed, so Windows may warn before it runs it for the first time. To update, run `.\paperflow.exe service uninstall`, replace `paperflow.exe` and run `.\paperflow.exe service install` again, with the same flags as before.

What differs from Linux and macOS:

- The config and token are in `%AppData%\paperflow\`, and the log and state in `%LocalAppData%\paperflow\`. `XDG_CONFIG_HOME` and `XDG_STATE_HOME` change this too.
- Paths in `config.toml` need single quotes, doubled backslashes or forward slashes: `'C:\Scans'`, `"C:\\Scans"` or `"C:/Scans"`. `~` works as well.
- If OneDrive backs up your Documents folder, that folder is not `~/Documents`. Use its real path, for example `~/OneDrive/Documents`.
- Most programs keep a file from being moved while they have it open. paperflow then tries again every 30 seconds, or every `settle_delay` if that is longer, until the file is closed.
- If the watch directory is renamed, paperflow can take a minute to notice.

## Quick start

```bash
# Interactive setup -- creates config and stores secrets
paperflow init

# Start watching
paperflow watch
```

## Configuration

paperflow uses XDG base directories. Config lives at `~/.config/paperflow/config.toml` (or `$XDG_CONFIG_HOME/paperflow/config.toml`).

Run `paperflow init` for an interactive setup wizard, or create the config manually:

```toml
# ~/.config/paperflow/config.toml

# Directory to watch for new files
watch_dir = "~/Documents"

# Delay after filesystem events before sorting/ingesting a file.
# Increase this for slow scanners, downloads, or sync clients.
settle_delay = "2s"

# Ingestion method: "directory", "api", or "none"
ingest = "directory"

# Local ingest directory (when ingest = "directory")
ingest_dir = "~/paperless-ingest"

# Archive ingested files to prevent re-ingestion on Paperless restart (optional)
# ingest_archive_dir = "~/paperflow-archive"
# ingest_archive_after = "5m"

# Paperless API settings (when ingest = "api")
# paperless_url = "https://paperless.example.com"
# Token is stored separately in ~/.config/paperflow/token

[notifications]
# Enable/disable desktop notifications
enabled = true
# Duration to wait for more files before sending a batched notification
batch_window = "3s"
# App name shown in notifications
app_name = "Paperflow"

[buckets]
# Map bucket names to file extensions
# Files matching these extensions are sorted into <bucket>/<year>/<month>/
pdf    = ["pdf"]
images = ["jpg", "jpeg", "png", "gif", "webp", "tiff", "tif"]
docx   = ["docx", "doc", "odt", "rtf"]
xlsx   = ["xlsx", "xls", "ods"]
# Files not matching any bucket go to "misc/"
# Each extension may belong to only one bucket (case is ignored)

[ingest_types]
# Which file types are eligible for Paperless ingestion
# Must be a subset of extensions defined in [buckets]
# Files in misc/ are never ingested regardless of this setting
types = ["pdf", "jpg", "jpeg", "png", "gif", "webp", "tiff", "tif", "docx", "odt", "xlsx"]

[exclude]
# Glob patterns for files to ignore
patterns = [
  "*.tmp",
  "*.part",
  "~$*",
  ".~lock.*",
]
```

Set `paperless_url` to the final address of Paperless-ngx. API requests do not follow redirects (except the one from the API root to its own schema page), for example from `http` to `https` or to a login page: paperflow reports them as errors, because the login page behind a redirect can look like a successful check or upload.

### Secrets

The Paperless API token is stored separately at `~/.config/paperflow/token` with `0600` permissions. On Windows, its access list allows only you, the system and administrators. `paperflow init` handles this automatically when you choose API ingestion.

To read the token from somewhere else (for example a secrets manager or systemd credential file), set `--paperless-token-file` or `PAPERFLOW_PAPERLESS_TOKEN_FILE`.

paperflow warns on startup if others can open the token file.

The token file has the token on its first line. `paperflow init` adds a second line, `server: <URL>`, with the URL you entered the token for. paperflow never sends that token to another server, for example when setting up a new server was interrupted or a service uses another URL. After you change the URL, run `paperflow init` again to enter both.

A file with only a token, such as one from a secrets manager, works with a config written by hand or by an earlier version: paperflow sends the token to whatever `paperless_url` says, so replace the token whenever you change the URL. A config from `paperflow init` has `paperless_token_needs_server = true`. With it, the file needs the `server:` line too. Add the line, or remove the setting if you keep the two together yourself. The setting does not apply to a URL from a flag or an environment variable.

### Flags

Flags override config values for a single run. They may appear before or after the command, and accept both `--flag value` and `--flag=value`:

| Flag | Description |
|------|-------------|
| `--watch` | Override watch directory |
| `--settle-delay` | Delay after file events before processing (default: `2s`) |
| `--ingest` | Override ingestion method |
| `--ingest-dir` | Override ingest directory |
| `--ingest-archive-dir` | Archive directory for ingested files |
| `--ingest-archive-after` | Delay before archiving (default: `5m`) |
| `--paperless-url` | Paperless-ngx base URL (for API ingestion) |
| `--paperless-token-file` | Path to file containing Paperless API token |
| `--config` | Path to config file (default: `$XDG_CONFIG_HOME/paperflow/config.toml`) |
| `--log-file` | Append the log of `watch` to a file. At a start, a log over 10 MiB is renamed to `<file>.old`. The file must not be directly in the watch directory |
| `--no-notify` | Disable notifications for this run |
| `--dry-run` | Log what would happen without moving or ingesting files |
| `--version`, `-v` | Print the version and exit |
| `--help`, `-h` | Print usage and exit |

### Environment variables

Environment variables with the `PAPERFLOW_` prefix override config file values (but are overridden by CLI flags):

| Variable | Description |
|----------|-------------|
| `PAPERFLOW_WATCH_DIR` | Override watch directory |
| `PAPERFLOW_SETTLE_DELAY` | Delay after file events before processing (e.g. `2s`) |
| `PAPERFLOW_INGEST` | Override ingestion method |
| `PAPERFLOW_INGEST_DIR` | Override ingest directory |
| `PAPERFLOW_PAPERLESS_URL` | Paperless-ngx base URL |
| `PAPERFLOW_PAPERLESS_TOKEN_FILE` | Path to file containing Paperless API token |
| `PAPERFLOW_INGEST_ARCHIVE_DIR` | Archive directory for ingested files |
| `PAPERFLOW_INGEST_ARCHIVE_AFTER` | Delay before archiving (e.g. `5m`) |
| `PAPERFLOW_NO_NOTIFY` | Set to `1` or `true` to disable notifications |

Config resolution order: defaults -> config file -> environment variables -> CLI flags.

## Commands

### `paperflow init`

Interactive setup wizard:

1. Asks for the directory to watch
2. Asks for the ingestion method (directory, api, or none)
3. If directory: asks for the ingest directory path
4. If api: asks for Paperless URL and API token
5. Stores token (if applicable) at `~/.config/paperflow/token` with `0600` permissions
6. Writes config to `~/.config/paperflow/config.toml`

Re-running `paperflow init` offers to update the existing config.

### `paperflow watch`

Starts watching the configured directory. This is the main runtime command. Runs in the foreground, intended to be managed by a service manager (systemd, launchd, Task Scheduler) or run in a terminal.

On startup, paperflow sends a desktop notification confirming the watch directory and ingest mode. When using API ingestion, it verifies the Paperless API connection and token before starting the watcher.

If the watch directory is removed, renamed or unmounted, paperflow stops with an error so that a service manager can restart it. On `Ctrl+C` or `SIGTERM` it finishes the files it is processing first; press `Ctrl+C` again to quit immediately.

### `paperflow service install|uninstall|status`

Manages the system service:

- `install` -- generates and installs a systemd user service (Linux), launchd agent (macOS) or scheduled task (Windows), then enables and starts it
- `uninstall` -- stops and removes the service
- `status` -- shows current service status

### `paperflow validate`

Loads the config (including environment variables and flags) and verifies that:
- Settings are valid (ingest method, durations, exclude patterns, Paperless URL)
- No extension belongs to more than one bucket
- The watch, ingest and archive directories are different directories, also through symbolic links
- Watch directory exists
- Ingest directory exists (if using directory ingestion)
- Token file exists and has correct permissions (if using API ingestion)
- The Paperless API is reachable and accepts the token (if using API ingestion)

`paperflow watch` runs the same settings checks at startup.

### `paperflow version`

Prints the version (also available as `--version` or `-v`).

## Directory ingestion

Directory ingestion copies the permission bits of the source file, and always lets the
owner of the copy read it. On Windows, only the read-only attribute is copied. Who can
read the copy also depends on the consume directory and its file system, for example
through inherited access rights, its group or the user mapping of a network share, and
can include people who cannot read the source file. The same applies to files sorted to another file system or drive.

The Paperless-ngx consume process must have access to those files, for example
by running as the same user. Configure API ingestion explicitly as the alternative when a shared
filesystem with compatible access is unavailable; directory ingestion does not
switch to the API automatically.

Copy-based operations require a destination that accepts permission changes.
This excludes NFS exports where ownership mapping causes chmod to be rejected,
and FAT/exFAT mounts that reject chmod.

Paperflow must be allowed to read the directories that it moves or copies files
into, not only to write to them.

## Moving to another disk

If a sorted folder is on another disk or a network share than the watch directory, paperflow copies the file, compares the copy and then removes the original. Two risks remain, and [ADR-005](https://github.com/alcxyz/paperflow/blob/main/docs/adr/ADR-005-cross-device-move-fallback.md) has the details:

- On FAT, exFAT, some network shares and in-memory folders, a change that another program makes to a file at the very moment it is moved can be lost. A longer `settle_delay` makes this less likely.
- Some drives and shares cannot confirm that a file is stored. If one of them fails right after the move, the document can be lost.

If another program keeps the original from being removed, the file is still sorted and ingested once. paperflow then leaves the original where it is, or under a hidden name if it cannot give it its name back, tells you in a notification, and does not sort it again unless its content changes or you remove it and add it again. Compare it with the sorted copy before you delete it: paperflow may not have been able to read it a last time.

## Ingest archive (directory mode)

When using directory-mode ingestion, Paperless-ngx may re-ingest files from its consume directory after a restart. To prevent this, paperflow can automatically move files from the consume directory to a separate archive after a configurable delay:

```toml
ingest_archive_dir = "~/paperflow-archive"
ingest_archive_after = "5m"
```

After copying a file to the consume directory, paperflow waits for the configured delay (giving Paperless time to pick it up), then moves the file to the archive directory with a timestamp prefix (e.g. `20260421-164532_invoice.pdf`). If Paperless already consumed and deleted the file, the archiver silently skips it.

If paperflow stops before the delay ends, the file stays in the consume directory, because Paperless may not have seen it yet. paperflow does not archive it later. If it is still there once Paperless has ingested it, move it to the archive yourself.

This is disabled by default. The archive also serves as an audit trail of what was sent to Paperless — files can be manually re-ingested from the archive if needed.

Use a separate directory for the archive. paperflow refuses to start if it is the same directory as `ingest_dir` or `watch_dir`, because archived files would then be ingested again. Avoid a directory inside `ingest_dir` too if Paperless consumes subdirectories (`PAPERLESS_CONSUMER_RECURSIVE`).

This does not apply to API mode, which uploads directly and has no residual files.

## Ingestible file types

By default, the following file types are forwarded to Paperless when ingestion is enabled:

`pdf`, `jpg`, `jpeg`, `png`, `gif`, `webp`, `tiff`, `tif`, `docx`, `odt`, `xlsx`

This is configurable via `[ingest_types]` in the config. Files sorted into `misc/` are never ingested regardless of configuration.

## Notifications

paperflow sends desktop notifications via `notify-send` on Linux, `osascript` on macOS and Windows PowerShell on Windows.

When multiple files arrive within the batch window (default 3 seconds), a single summary notification is sent:

- **1 file**: `Sorted: invoice.pdf -> pdf/2026/04/`
- **5 files**: `Sorted 5 files: invoice.pdf -> pdf/2026/04/, receipt.jpg -> images/2026/04/, ...`

Ingestion notifications follow the same batching pattern.

If paperflow cannot start because Paperless rejects or does not answer the API check, or because the watch directory is missing, it sends one notification. It does not repeat it when a service manager restarts paperflow, until the problem is fixed or the URL, token or directory changes. The log records every attempt. A hash that identifies the reported problem is kept in `~/.local/state/paperflow/` (or `$XDG_STATE_HOME/paperflow/`, on Windows `%LocalAppData%\paperflow\`).

## Running as a service

### Automatic setup

```bash
# Install and start the service for your platform
paperflow service install

# Check status
paperflow service status

# Remove the service
paperflow service uninstall
```

This generates and installs a systemd user service (Linux), launchd agent (macOS) or scheduled task (Windows). Any flags passed alongside `service install` are baked into the service definition (e.g. `paperflow --config /path/to/config.toml service install`). This includes `--dry-run`: the installed service then only logs what it would do. Run `service install` again without the flag to replace the service and start moving files.

If the service cannot be stopped, `service uninstall` reports the error and keeps the service definition.

The scheduled task runs without a window while you are logged on, and starts paperflow again within five minutes after a failure. It logs to `%LocalAppData%\paperflow\paperflow.log` unless you pass `--log-file`.

### Manual setup

### systemd (Linux)

```ini
# ~/.config/systemd/user/paperflow.service
[Unit]
Description=Paperflow document organizer
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
ExecStart=/usr/bin/paperflow watch
Restart=on-failure
RestartSec=5s

[Install]
WantedBy=default.target
```

```bash
systemctl --user enable --now paperflow
```

### launchd (macOS)

```xml
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>Label</key>
    <string>com.alcxyz.paperflow</string>
    <key>ProgramArguments</key>
    <array>
        <string>/usr/local/bin/paperflow</string>
        <string>watch</string>
    </array>
    <key>RunAtLoad</key>
    <true/>
    <key>KeepAlive</key>
    <true/>
</dict>
</plist>
```

### NixOS / home-manager

```nix
systemd.user.services.paperflow = {
  Unit = {
    Description = "Paperflow document organizer";
    After = [ "network-online.target" ];
    Wants = [ "network-online.target" ];
  };
  Service = {
    Type = "simple";
    ExecStart = "${pkgs.paperflow}/bin/paperflow watch";
    Restart = "on-failure";
    RestartSec = "5s";
  };
  Install.WantedBy = [ "default.target" ];
};
```

## Project structure

```
paperflow/
  cmd/paperflow/
    main.go              # Entry point, CLI parsing, flags
    init_cmd.go          # Interactive setup wizard
    validate_cmd.go      # Config validation command
    service_cmd.go       # Service install/uninstall/status
    service_windows.go   # Scheduled task for Windows
  internal/
    bucket/
      bucket.go          # File type -> bucket mapping
    buildinfo/
      version.go         # Development build identity
    config/
      config.go          # Config loading, XDG paths, defaults, checks
    fileops/
      fileops.go         # Atomic copies, moves, collision-free paths
      folder.go          # Files in an open directory
    ingest/
      ingest.go          # Ingester interface and selection
      api.go             # Paperless API ingestion + auth check
      directory.go       # Directory-based ingestion
      archiver.go        # Consume-directory archive
    notify/
      notify.go          # Batched notification logic
      notify_linux.go    # Linux notification (notify-send)
      notify_darwin.go   # macOS notification (osascript)
      notify_windows.go  # Windows notification (PowerShell)
      notify_other.go    # Unsupported platforms
    organizer/
      organizer.go       # File sorting logic
    powershell/
      powershell_windows.go # Runs PowerShell scripts on Windows
    watcher/
      watcher.go         # File system watching (fsnotify)
  docs/adr/              # Architecture decision records
  VERSION                # Single source of truth for release version
  flake.nix
  default.nix
  .goreleaser.yml
  CONTRIBUTING.md
  README.md
  LICENSE
```

## License

MIT

<details>
<summary>Support</summary>

- **BTC:** `bc1pzdt3rjhnme90ev577n0cnxvlwvclf4ys84t2kfeu9rd3rqpaaafsgmxrfa`
- **ETH / ERC-20:** `0x2122c7817381B74762318b506c19600fF8B8372c`
</details>
