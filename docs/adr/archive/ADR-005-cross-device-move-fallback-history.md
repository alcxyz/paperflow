**History of** [ADR-005](../ADR-005-cross-device-move-fallback.md): text replaced on 2026-12-25.

# ADR-005: Cross-device move fallback to copy+remove

**Status:** Accepted
**Date:** 2026-04-21, updated 2026-12-25 (checked removal, per [#21](https://github.com/alcxyz/paperflow/issues/21))
**Applies to:** `internal/organizer/organizer.go`, `internal/fileops/fileops.go`

## Context

`os.Rename` performs an atomic move on the same filesystem but fails with `EXDEV` (cross-device link) when source and destination are on different mount points. This is a realistic scenario: users may watch a download directory on one partition and sort into a NAS-mounted destination, or use tmpfs for incoming files.

## Decision

Attempt `os.Rename` first. If it fails with a cross-device link error, fall back to copying the file content and then removing the original. The copy preserves file content but not filesystem-level metadata like extended attributes.

Before removing the original, rename it to a hidden name in its directory and check that it is still the unchanged file that was copied. If another file has replaced it, or it has changed, put it back instead of deleting it. The rename comes after the copy, so a failed copy leaves the original alone and does not trigger the watcher again.

## Alternatives Considered

- **Always copy+remove:** Would work universally but is slower for same-device moves where rename is O(1). The common case (same device) should be fast.
- **Require same filesystem:** Would simplify the code but impose an artificial constraint on users' directory layout. This is a tool for real-world file organization where mixed mount points are common.
- **Use a library for cross-platform file operations:** Available Go libraries either add unnecessary dependencies or don't handle this specific case better than the ~15 lines of fallback code.

## Consequences

- Same-device moves remain atomic and instantaneous.
- Cross-device moves are not atomic: a crash during copy leaves both source and partial destination. This is acceptable because paperflow operates on non-critical files (documents being organized, not database transactions). A crash in the moment between the rename and the removal can leave a hidden `.paperflow-*.tmp` file in the source directory.
- Extended attributes, ACLs, and hardlinks are not preserved on cross-device moves. Standard file permissions are preserved.
