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

Once the copy has its final name, the move is done, and the copy is never taken back: another program may have changed it by then. The original is the only file that is removed, and only when its content is the same as the copy:

1. Copy to a hidden file in the destination directory, and take a checksum of what was read. If the size or a time of the original changed meanwhile, the copy can be a mix of versions: discard it and try again later.
2. Give the copy its final name. If that fails, the original has not been touched, so it does not trigger the watcher again.
3. Rename the original to a hidden name in its directory, so that nothing can replace it by name, and compare its checksum. If it is the same, remove it. If not, put it back: it is then moved as a document of its own. The checksum is compared, not the copy, because a program that works on sorted files may have changed the copy.

If the original can be neither removed nor put back, its hidden name is logged. If it cannot be renamed, for example because a program on Windows has opened it meanwhile, it stays in the watch directory beside the finished move, which is logged too.

The document that is ingested is read from the copy, not from the original.

## Alternatives Considered

- **Always copy+remove:** Would work universally but is slower for same-device moves where rename is O(1). The common case (same device) should be fast.
- **Require same filesystem:** Would simplify the code but impose an artificial constraint on users' directory layout. This is a tool for real-world file organization where mixed mount points are common.
- **Use a library for cross-platform file operations:** Available Go libraries either add unnecessary dependencies or don't handle this specific case better than the ~15 lines of fallback code.

## Consequences

- Reading the original again makes a cross-device move slower. File times and identities are not enough: a program can change a file and keep its size and time, and some file systems change identities on a rename.
- If the original changes in the moment between the first two steps and the third, the older version is sorted and ingested too.
- On Linux and macOS, a program that keeps the original open can still write to it between the comparison and the removal, and loses that change, as it does with `mv`. No lock there prevents this, and the settle delay makes it unlikely. On Windows, no other program can write to the original from before the copy until the move and the ingestion are done.
- Same-device moves remain atomic and instantaneous.
- Cross-device moves are not atomic: a crash during copy leaves both source and partial destination. This is acceptable because paperflow operates on non-critical files (documents being organized, not database transactions). A crash while the files are compared leaves the original as a hidden `.paperflow-*.tmp` file in the source directory, and the complete copy in its sorted place but not ingested. For a large file on a slow share this can take as long as reading both.
- Extended attributes, ACLs, and hardlinks are not preserved on cross-device moves. Standard file permissions are preserved.
