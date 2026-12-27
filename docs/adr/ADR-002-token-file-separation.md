# ADR-002: Separate token file with strict permissions

**Status:** Accepted
**Date:** 2026-04-21
**Updated:** 2026-12-27 (token tied to its server, per [#55](https://github.com/alcxyz/paperflow/issues/55))
**History:** [replaced text](archive/ADR-002-token-file-separation-history.md)
**Applies to:** `internal/config/config.go`, `internal/config/token_unix.go`, `internal/config/token_windows.go`, `cmd/paperflow/init_cmd.go`

## Context

Paperflow needs a Paperless-ngx API token for API-based ingestion. The config file (`config.toml`) contains non-sensitive settings like paths and bucket definitions. Storing the token alongside these settings risks accidental exposure when sharing configs, committing dotfiles, or debugging.

## Decision

Store the API token in a separate file (`~/.config/paperflow/token`) with 0600 permissions. The config file references this implicitly by convention rather than containing the secret. On load, paperflow checks the token file permissions and warns if they are more permissive than 0600.

Windows ignores mode bits, so 0600 protects nothing there. The file (`%AppData%\paperflow\token`) is instead created with an access list for the current user, the system and administrators only, without entries inherited from its directory. Those three also have access to every file in a user's profile by default. The check on load warns when any other account owns the file, or can read or change it or its access list.

The token and the address of its server are in different files, which can come from different setups: after an `init` that failed or overlapped another one, with two configs that share a token file, or with a service that keeps its own token file or URL. No order of writing two files prevents this. `paperflow init` therefore writes the URL to a second line of the token file, `server: <URL>`. The file is replaced in one step, so a token entered in `init` is never there without its server. If the URL in use is another one, wherever it comes from and whatever the config contains, paperflow does not use the token and stops with an error.

A file with only a token comes from an earlier version, or from users and secrets managers, who keep it together with the URL themselves. It is used for whatever server the config names, unless `init` wrote that config: `init` can change the URL without knowing about the token file that a service uses. It therefore sets `paperless_token_needs_server` in the config, before the URL, and paperflow then refuses a token without the server line for that URL. A service that sets the URL itself, with a flag or an environment variable, is not affected.

## Alternatives Considered

- **Token in config.toml:** Simpler to implement but mixes secrets with shareable configuration. Users who version-control their dotfiles would risk leaking credentials.
- **System keychain (libsecret/Keychain):** More secure but requires CGO or platform-specific binaries, conflicting with the single-binary goal (ADR-001). Also adds setup friction.
- **Environment variable only:** Viable but less ergonomic for service mode where env vars must be embedded in service definitions. The file approach works naturally with both interactive and service usage.
- **A check value for the token in the config:** Was tried first. It also covers a file with only a token, but it is lost when `init` is interrupted or switches ingestion off, while a flag of a service can still name another server.
- **Always refusing a file with only a token:** Would break setups with a secrets manager and every upgrade.

## Consequences

- Users can safely share or version-control `config.toml` without leaking credentials.
- After changing the URL by hand, users have to run `paperflow init` again, or, once they are sure that the token belongs to the server, change the server line. The error says so.
- With a config from `init`, a token from a secrets manager needs the server line too, or the setting removed.
- A program other than paperflow that reads the token file has to use only its first line. An earlier version of paperflow rejects the two lines as an invalid token and sends nothing.
- The token file permission check provides defense-in-depth against misconfiguration.
- For CI, container, or secrets-manager use, the token file path can be overridden with `--paperless-token-file` or `PAPERFLOW_PAPERLESS_TOKEN_FILE`. There is no environment variable holding the token itself.
