# ADR-005: Cross-device move fallback to copy+remove

**Status:** Accepted
**Date:** 2026-04-21
**Updated:** 2026-12-25 (checked removal, per [#21](https://github.com/alcxyz/paperflow/issues/21))
**History:** [replaced text](archive/ADR-005-cross-device-move-fallback-history.md)
**Applies to:** `internal/organizer/organizer.go`, `internal/fileops/fileops.go`

## Context

`os.Rename` performs an atomic move on the same filesystem but fails with `EXDEV` (cross-device link) when source and destination are on different mount points. This is a realistic scenario: users may watch a download directory on one partition and sort into a NAS-mounted destination, or use tmpfs for incoming files.

## Decision

Attempt `os.Rename` first. If it fails with a cross-device link error, fall back to copying the file content and then removing the original. The copy preserves file content but not filesystem-level metadata like extended attributes.

Before removing the original, rename it to a hidden name in its directory and compare its content with the copy. If another file has replaced it, or it has changed, put it back, take back the copy and report an error: the file is then moved again by its next event. If the original can be neither removed nor put back, the copy stays and counts as the moved file, and the hidden name of the original is logged. The rename comes after the copy has its final name, so a failed copy leaves the original alone and does not trigger the watcher again.

The document that is ingested is read from the copy, not from the original.

## Alternatives Considered

- **Always copy+remove:** Would work universally but is slower for same-device moves where rename is O(1). The common case (same device) should be fast.
- **Require same filesystem:** Would simplify the code but impose an artificial constraint on users' directory layout. This is a tool for real-world file organization where mixed mount points are common.
- **Use a library for cross-platform file operations:** Available Go libraries either add unnecessary dependencies or don't handle this specific case better than the ~15 lines of fallback code.

## Consequences

- Reading both files again makes a cross-device move slower. File times and identities are not enough: a program can change a file and keep its size and time, and some file systems change identities on a rename.
- Same-device moves remain atomic and instantaneous.
- Cross-device moves are not atomic: a crash during copy leaves both source and partial destination. This is acceptable because paperflow operates on non-critical files (documents being organized, not database transactions). A crash while the files are compared leaves the original as a hidden `.paperflow-*.tmp` file in the source directory, and the complete copy in its sorted place but not ingested. For a large file on a slow share this can take as long as reading both. A crash while a copy is taken back can leave such a file in the destination directory.
- Extended attributes, ACLs, and hardlinks are not preserved on cross-device moves. Standard file permissions are preserved.
