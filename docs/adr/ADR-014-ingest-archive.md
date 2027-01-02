# ADR-014: Archive ingested files from consume directory

**Status:** Accepted
**Date:** 2026-04-21
**Updated:** 2027-01-02 (nothing is archived early, per [#50](https://github.com/alcxyz/paperflow/pull/50))
**History:** [replaced text](archive/ADR-014-ingest-archive-history.md)
**Applies to:** `internal/ingest/archiver.go`, `internal/config/config.go`

## Context

When using directory-mode ingestion, paperflow copies files into Paperless-ngx's consume directory. If Paperless restarts (e.g. container redeployment, auto-update), it re-scans the consume directory and re-ingests any files still present, potentially creating duplicates. API mode does not have this problem since uploads are fire-and-forget.

## Decision

Add an optional archiver that moves files from the consume directory to a separate archive directory after a configurable delay. The delay gives Paperless time to pick up the file first.

Configuration:
- `ingest_archive_dir`: path to the archive directory (empty = disabled, the default)
- `ingest_archive_after`: delay before archiving (default: `"5m"`)

Archive filenames use a flat layout with timestamp prefix: `20260421-164532_invoice.pdf`. The original organized copy in the watch directory is untouched.

Files are copied to the consume directory one at a time, and none is archived meanwhile. A new one could otherwise get the name of an earlier one with the same content, and be archived at the end of the delay of that one. And of two files with the same name, the earlier one could be scheduled last, in place of the other.

If the file is already gone when the timer fires (Paperless consumed and deleted it), the archiver silently skips. On shutdown, a file whose delay has not ended stays in the consume directory, and this is logged. Paperless-ngx may not have seen it yet, above all if it polls the directory, and would never ingest it from the archive.

## Alternatives Considered

- **Delete from consume dir after delay:** Simpler but loses the safety net. If Paperless missed a file, it's gone.
- **Document only, no mitigation:** Honest but doesn't solve the problem for users who can't switch to API mode.
- **Use API mode instead:** Sidesteps the problem entirely but requires network access to Paperless. Some deployments use local directory mounts by design.

## Consequences

- A document is only archived if the file with its name still has its content, in the same directory. Another file can have the name after the delay, and even the identity, which file systems use again. It is left for Paperless-ngx, and this is logged. On one file system, the file is renamed: first to a hidden name in the ingest directory, so that no other file can take its place, and then into the archive. If it turns out to be another file, or cannot be moved, it is put back. A program that has the document open can still change it after the check, and the change goes with the file into the archive. If both directories are on one volume but a rename is still impossible, as between two mounts of it, the file is copied from its hidden name. It is only put back if it cannot be archived, because Paperless-ngx then sees it as a new file. A crash after the first rename leaves the document as a hidden `.paperflow-*.tmp` file in the ingest directory. To another file system, only the content of the document is ever written, because each part of a file is checked in memory before it is written, and the file in the ingest directory is removed as after any copy ([ADR-005](ADR-005-cross-device-move-fallback.md)). Nothing is ever moved from the archive to the ingest directory: Paperless-ngx would ingest it.
- A file that was left in the consume directory on shutdown is not archived after the next start. If Paperless-ngx does not remove it, it can ingest it again after a restart. That is better than a document that never gets there.
- Directory-mode users can opt in to archive and avoid re-ingestion on Paperless restart.
- The archive directory serves as an audit trail of what was sent to Paperless.
- Files can be manually re-ingested from the archive if needed.
- Disabled by default — zero behavior change for existing users.
- Adds a per-file timer goroutine; memory is bounded by the number of files ingested within the delay window.
