# ADR-005: Cross-device move fallback to copy+remove

**Status:** Accepted
**Date:** 2026-04-21
**Updated:** 2026-12-25 (checked removal, per [#21](https://github.com/alcxyz/paperflow/issues/21))
**History:** [replaced text](archive/ADR-005-cross-device-move-fallback-history.md)
**Applies to:** `internal/organizer/organizer.go`, `internal/fileops/`

## Context

`os.Rename` performs an atomic move on the same filesystem but fails with `EXDEV` (cross-device link) when source and destination are on different mount points. This is a realistic scenario: users may watch a download directory on one partition and sort into a NAS-mounted destination, or use tmpfs for incoming files.

## Decision

Attempt `os.Rename` first. If it fails because the source and destination are on different file systems, fall back to copying the file content and then removing the original. If the rename fails for lack of permission, the file is not copied, because it could not be removed either. The copy preserves file content but not filesystem-level metadata like extended attributes.

Once the copy has its final name, the move is done, and the copy is never taken back: another program may have changed it by then. The original is the only file that is removed, and only when its content is the same as the copy:

While this happens, other programs are kept from opening the original for writing where the system allows it, and a file that one of them already has open for writing is tried again later. On Windows this is the share mode. On Linux it is a [file lease](https://man7.org/linux/man-pages/man2/F_GETLEASE.2const.html), which also notices writable memory mappings: a program that wants to write waits, and paperflow stops the move or puts the original back.

1. Copy to a hidden file in the destination directory, and take a checksum of what was read. Then read the original again. If the checksum, the size or a time differs, the copy can be a mix of versions: discard it and try again later.
2. Give the copy its final name. If that fails, the original has not been touched, so it does not trigger the watcher again.
3. Rename the original to a hidden name in its directory, so that nothing can replace it by name, and compare its checksum. If it is the same, remove it. If not, put it back: it is then moved as a document of its own. The checksum is compared, not the copy, because a program that works on sorted files may have changed the copy.

If the original can be neither removed nor put back, its hidden name is logged. If it cannot be renamed, for example because a program on Windows has opened it meanwhile, it stays in the watch directory beside the finished move, which is logged too.

The document that is ingested is read from the copy, not from the original.

## Alternatives Considered

- **Always copy+remove:** Would work universally but is slower for same-device moves where rename is O(1). The common case (same device) should be fast.
- **Require same filesystem:** Would simplify the code but impose an artificial constraint on users' directory layout. This is a tool for real-world file organization where mixed mount points are common.
- **Use a library for cross-platform file operations:** Available Go libraries either add unnecessary dependencies or don't handle this specific case better than the ~15 lines of fallback code.

## Consequences

- A file on OverlayFS is not moved to another file system. A lease there does not notice a memory mapping whose file was closed, and nothing else shows it. The file stays where it is and the refusal is logged. The same happens if the file system cannot be determined. This affects a watch directory inside the writable layer of a container: mount a volume there instead.
- Reading the original twice more makes a cross-device move slower. File times and identities are not enough: a program can change a file and keep its size and time, and some file systems change identities on a rename.
- If the original changes in the moment between the first two steps and the third, the older version is sorted and ingested too.
- macOS has no way to keep other programs from writing. Linux has none for a file of another user or on a network share, and on some other file systems. There, a program that has kept the original open can still write to it during the comparison or later, and loses that change, as it does with `mv`. The settle delay makes this unlikely. A program that makes, undoes and repeats the same changes in step with both reads could also cause a mixed copy there. A late change is not looked for after the removal: a program could also have made it later, through another hard link of the file, and it must not be brought into the watch directory then.
- Even with a lease, removing a file cannot be made safe from a program that already has it open for reading and opens it again for writing through `/proc` in the instant of the removal, or whose attempt to open it began before the rename and is still not done after the comparison. It then writes to a file without a name, as after any removal.
- On Linux, a program that wants to write to the original can wait for the move, up to the lease break time of the kernel (45 seconds by default). On Windows, it gets an error until the move and the ingestion are done.
- A program that keeps a file open for writing delays the move to another file system for as long as it does so.
- Same-device moves remain atomic and instantaneous.
- Cross-device moves are not atomic: a crash during copy leaves both source and partial destination. This is acceptable because paperflow operates on non-critical files (documents being organized, not database transactions). A crash while the files are compared leaves the original as a hidden `.paperflow-*.tmp` file in the source directory, and the complete copy in its sorted place but not ingested. For a large file on a slow share this can take as long as reading both.
- Extended attributes, ACLs, and hardlinks are not preserved on cross-device moves. Standard file permissions are preserved.
