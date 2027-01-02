# ADR-016: Rescan after lost events, stop when the watch directory is lost

**Status:** Accepted
**Date:** 2026-12-25, updated 2027-01-02 (checks before processing and moving, archive on shutdown, new watch after an error, per [#7](https://github.com/alcxyz/paperflow/issues/7) and [#50](https://github.com/alcxyz/paperflow/pull/50))
**Applies to:** `internal/watcher/watcher.go`

## Context

The operating system drops file events when too many arrive at once, and reports only that some were lost. It also ends the watch when the watched directory is removed, renamed or unmounted. In both cases paperflow kept running and looked healthy while new files stayed unsorted ([#21](https://github.com/alcxyz/paperflow/issues/21)).

## Decision

- **Lost events:** list the watch directory again and process its files as if their events had arrived. Files that were already there when paperflow started, and have not changed since, stay where they are. One that was removed and added again counts as new, if there was an event for the removal or a scan did not find the file. So does a file that already has a sorted copy but could not be removed, or whose copy was changed at once or could not be checked ([ADR-005](ADR-005-cross-device-move-fallback.md)), until it changes or is added again. If the directory cannot be listed, or a file that was there at the start cannot be examined, that is tried again once a minute. A file that is being moved meanwhile is only looked at again once that has ended: a scan says nothing new about it, and could otherwise keep a large file from ever being copied. A file that waits for the end of its quiet period keeps that, unless the scan finds that it has changed. The same scan follows an event for a name that leads to a file but is not listed ([ADR-003](ADR-003-event-deduplication.md)).
- **Any other error of the watch:** watch the directory again with the next check, at most a minute later, and then list it as after lost events. On Windows, the watch does not report anything after an error, for example when the connection to a server was interrupted, and nothing else shows that. The same applies if the watch is gone although the directory is still the same. If the directory cannot be watched again, that is tried once a minute. Files whose quiet period is under way keep it.
- **Lost directory:** stop with an error and a notification. Paperflow notices this from the event for the directory itself, and checks once a minute that the path still names the directory it started with, because an unmount or a renamed parent directory causes no event. On Windows, renaming the directory itself causes none either. Paperflow makes the same check before it processes a file, on the directory it has opened for a move, and before it lists the directory again, so files in a directory that took its place stay where they are. A listing is read from one open directory, so that no description comes from another one.
- **Shutdown:** drop files that are still settling, finish the files being processed and archived and those that have settled and wait for them, then send the notifications. A file that is not due for the archive yet stays in the consume directory ([ADR-014](ADR-014-ingest-archive.md)). A second interrupt ends the process at once.

## Alternatives Considered

- **Wait for the directory and watch it again:** Paperflow would have to decide how long to wait and which files in the returned directory are new. The generated systemd and launchd services restart it after an error anyway.
- **Rescan regularly:** Would also find lost events, but would list large directories for nothing most of the time.
- **Process every file on a rescan:** Simpler, but an overflow would then sort files the user had deliberately left in place before starting paperflow.

## Consequences

- If the directory is replaced while paperflow starts, it does not start. On Linux, the watch is added through the open directory, so it is on the directory that was listed. This needs `/proc`. Elsewhere, a watch can only be added by path. A directory that was there only in that instant would then be watched instead, until paperflow restarts.
- The watched directory is recognized by its identity. On some network shares, that only depends on the path, so another directory at the same path cannot be told apart from the earlier one with new files in it. The time of creation does not help: servers that do not store it report the last change instead. An event there means a new or changed file, whichever directory it is in. A rescan after lost events can also find files that were in that other directory before ([#62](https://github.com/alcxyz/paperflow/issues/62)).
- Files that arrive while the directory is unavailable or paperflow is starting are not processed until they change or are added again, as for any file that is there at startup. One that arrives in the instant between listing the directory and watching it is also found by a rescan after lost events.
- A move works in the directory that it opened at its start, see [ADR-005](ADR-005-cross-device-move-fallback.md). If the directory is replaced during the move, the document is still sorted in the earlier directory and then ingested. If the ingest directory is inside the watch directory, it can be ingested into the new one.
- If the watch directory cannot be examined, or the file itself when its event is handled, the file is tried again every 30 seconds, or every `settle_delay` if that is longer, and each attempt is logged. That includes a server that Windows cannot reach: it does not count as a directory that is gone.
- Shutdown can take as long as the running upload and those queued behind it. A service manager may end the process earlier when its own stop timeout expires.
