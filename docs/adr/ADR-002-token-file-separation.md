# ADR-002: Separate token file with strict permissions

**Status:** Accepted
**Date:** 2026-04-21
**Updated:** 2026-12-25 (Windows, per [#7](https://github.com/alcxyz/paperflow/issues/7))
**History:** [replaced text](archive/ADR-002-token-file-separation-history.md)
**Applies to:** `internal/config/config.go`, `internal/config/token_unix.go`, `internal/config/token_windows.go`, `cmd/paperflow/init_cmd.go`

## Context

Paperflow needs a Paperless-ngx API token for API-based ingestion. The config file (`config.toml`) contains non-sensitive settings like paths and bucket definitions. Storing the token alongside these settings risks accidental exposure when sharing configs, committing dotfiles, or debugging.

## Decision

Store the API token in a separate file (`~/.config/paperflow/token`) with 0600 permissions. The config file references this implicitly by convention rather than containing the secret. On load, paperflow checks the token file permissions and warns if they are more permissive than 0600.

Windows ignores mode bits, so 0600 protects nothing there. The file (`%AppData%\paperflow\token`) is instead created with an access list for the current user, the system and administrators only, without entries inherited from its directory. Those three also have access to every file in a user's profile by default. The check on load warns when any other account owns the file, or can read or change it or its access list.

## Alternatives Considered

- **Token in config.toml:** Simpler to implement but mixes secrets with shareable configuration. Users who version-control their dotfiles would risk leaking credentials.
- **System keychain (libsecret/Keychain):** More secure but requires CGO or platform-specific binaries, conflicting with the single-binary goal (ADR-001). Also adds setup friction.
- **Environment variable only:** Viable but less ergonomic for service mode where env vars must be embedded in service definitions. The file approach works naturally with both interactive and service usage.

## Consequences

- Users can safely share or version-control `config.toml` without leaking credentials.
- The token file permission check provides defense-in-depth against misconfiguration.
- For CI, container, or secrets-manager use, the token file path can be overridden with `--paperless-token-file` or `PAPERFLOW_PAPERLESS_TOKEN_FILE`. There is no environment variable holding the token itself.
