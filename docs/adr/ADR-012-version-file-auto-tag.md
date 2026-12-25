# ADR-012: VERSION file with CI auto-tagging

**Status:** Accepted
**Date:** 2026-04-21
**Updated:** 2026-12-25 (resuming, per [#21](https://github.com/alcxyz/paperflow/issues/21))
**History:** [replaced text](archive/ADR-012-version-file-auto-tag-history.md)
**Applies to:** `VERSION`, `.github/workflows/ci.yml`, `.goreleaser.yml`, `flake.nix`

## Context

The previous approach ([ADR-011](archive/ADR-011-git-derived-version.md)) derived versions from git metadata at build time, with releases requiring manual tag creation and pushing. This meant cutting a release was a multi-step process (`git tag vX.Y.Z && git push origin vX.Y.Z`) that was easy to fat-finger or forget. The grove project solved this with a `VERSION` file and CI auto-tagging, making releases a matter of bumping one file and merging.

## Decision

Adopt the same release workflow as grove:

1. A `VERSION` file at the repo root is the single source of truth for the current version.
2. CI (`ci.yml`) reads `VERSION` on every push to `main`. If the corresponding `v`-prefixed tag doesn't exist, it creates the tag and runs GoReleaser.
3. GoReleaser handles all distribution: GitHub Releases, Homebrew tap, and AUR (via native `aurs` section).
4. Releases are only published by the auto-tag step in `ci.yml`; there is no separate tag-triggered release workflow.
5. Nix flake reads version from `VERSION` instead of `self.shortRev`; branch builds add the source revision ([ADR-015](ADR-015-development-build-identity.md)).

A re-run of the workflow run that created a tag resumes its release if publishing did not finish. It never moves or deletes the tag: `.github/scripts/prepare-release.sh` resumes only when the tag still names the commit being built and no earlier attempt of the run finished the release. It neither tags nor publishes a version that is older than a tagged one, and the workflow releases one version at a time. If several wait, GitHub keeps only the latest and cancels the others, which can be run again. Archives are reproducible with the same Go version, and a resumed release raises the AUR `pkgrel`.

The release process becomes: bump `VERSION` on `dev`, merge `dev` into `main`, done.

## Alternatives Considered

- **Keep manual tagging:** Works but adds friction and diverges from how grove operates. Consistency across projects reduces cognitive load.
- **GitHub Release UI:** Creates tags but doesn't integrate with the existing GoReleaser pipeline.
- **Commit-message-based version bumps (e.g. semantic-release):** Adds a heavy dependency and convention that the project doesn't need at this scale.

## Consequences

- Releasing is a one-step merge instead of a multi-step tag dance.
- The `VERSION` file must be bumped before merging to `main`; forgetting means no new release (a safe failure mode: CI just skips tagging).
- AUR publishing moves from a custom CI job with manual PKGBUILD/SRCINFO generation to GoReleaser's native `aurs` publisher, removing the `aur/` directory.
- Both paperflow and grove now follow the same release workflow, reducing context-switching.
