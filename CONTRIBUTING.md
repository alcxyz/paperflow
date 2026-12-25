# Contributing to paperflow

## Development setup

Prerequisites: Go 1.26+

```bash
git clone https://github.com/alcxyz/paperflow.git
cd paperflow
go build ./cmd/paperflow
```

## Running tests

```bash
go test -race ./...
```

## Linting

CI runs [golangci-lint](https://golangci-lint.run/). Install it locally to catch issues before pushing:

```bash
golangci-lint run
```

## Project structure

- `cmd/paperflow/` -- entry point, CLI parsing, subcommands
- `internal/config/` -- config loading (TOML, XDG paths)
- `internal/watcher/` -- filesystem watching (fsnotify)
- `internal/organizer/` -- file sorting by type and date
- `internal/ingest/` -- Paperless-ngx ingestion (API and directory)
- `internal/notify/` -- batched desktop notifications
- `internal/bucket/` -- extension-to-bucket mapping
- `internal/fileops/` -- atomic copies, moves, and collision-free paths
- `internal/buildinfo/` -- development build identity
- `internal/powershell/` -- Windows features that need PowerShell

## Making changes

1. Fork the repo and create a branch from `dev`
2. Make your changes
3. Add or update tests as needed
4. Run `gofmt`, `go test -race ./...`, `go vet ./...`, and `golangci-lint run`
5. Open a pull request against `dev`

CI checks formatting, module tidiness, build, vet, lint, race tests, and
`govulncheck`, then builds release snapshots and the Nix package. It also builds,
vets and tests on Windows. All checks must pass before merging.

Without a Windows computer, `GOOS=windows go vet ./...` finds compile errors.
Tests run there through CI, including one that installs a scheduled task and
sorts a file.

If you change Go dependencies, update `vendorHash` in `default.nix`; the CI Nix
job fails with the expected hash when it is stale.

## Commit messages

Use conventional-ish prefixes to keep history scannable:

- `feat:` new feature
- `fix:` bug fix
- `docs:` documentation only
- `chore:` maintenance, CI, dependencies
- `refactor:` code changes that don't add features or fix bugs

## Releasing

Releases are automated via [GoReleaser](https://goreleaser.com/) and GitHub Actions. The `VERSION` file is the single source of truth.

Development builds identify their source revision. Ordinary `go build` output
uses `dev-<commit>[-dirty]`; branch-based Nix packages use
`X.Y.Z-dev.<commit>[.dirty]`. GoReleaser artifacts retain the plain `X.Y.Z`
release version; an intentional Nix release build uses `.#release` from clean,
identified release source.

To cut a release:

1. Bump the `VERSION` file on `dev`
2. Open a same-repository pull request from `dev` to `main`
3. Once its checks pass, merge it by fast-forward: push the pull request's
   head to `main` (`git push origin <head sha>:main`), which GitHub records as
   merging it. Never use GitHub's merge, squash or rebase buttons: they write
   new commits, and `main` must only change through `dev`
4. CI automatically creates the git tag and runs GoReleaser

This builds binaries for linux/darwin/windows x amd64/arm64, creates a GitHub release with changelog, updates the cask in the [Homebrew tap](https://github.com/alcxyz/homebrew-tap), and publishes to the [AUR](https://aur.archlinux.org/packages/paperflow-bin) (`paperflow-bin`).

If publishing fails after the tag was created, use "Re-run failed jobs" on that
workflow run. It continues with the same tag and replaces files that were
already uploaded. If the failure happened before the GitHub release was public,
delete the leftover draft release afterwards. A version is not
released or resumed once a newer one is tagged, because that would downgrade the
packages. A re-run uses the workflow and configuration of the tagged commit; if
those need a fix, release a new patch version instead.

CI builds releases with the latest stable Go release; `go.mod` only states the
minimum supported version.

### Version numbering

Follow [semver](https://semver.org/):

- **Patch** (`v0.2.x`): bug fixes, minor tweaks
- **Minor** (`v0.x.0`): new features, non-breaking changes
- **Major** (`vx.0.0`): breaking changes to config format, CLI flags, or behavior

## License

By contributing, you agree that your contributions will be licensed under the MIT License.
