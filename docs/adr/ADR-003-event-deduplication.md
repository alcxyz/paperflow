# ADR-003: Filesystem event deduplication with quiet period

**Status:** Accepted
**Date:** 2026-04-21
**Updated:** 2027-01-02 (file must be unchanged after the quiet period, one attempt at a time, only under the name that the directory lists)
**Applies to:** `internal/watcher/watcher.go`

## Context

fsnotify delivers raw filesystem events, and a single user action (e.g., saving a file) can produce multiple events. macOS is particularly noisy, emitting Create, Write, and Chmod events for a single file drop. Without deduplication, paperflow would attempt to sort and ingest the same file multiple times, causing errors or duplicate uploads.

## Decision

Deduplicate events using a per-file timer with a configurable quiet period (`settle_delay`, default `2s`). When a create, rename, write or remove event arrives for a file, any pending timer for that file is reset, before anything looks at the file. The file is only processed after the quiet period elapses, and only if its size and times are still those from the start of the period: another file can have taken its name, or it can have changed, before the event for that arrives. Otherwise the period starts again. From then on, the move only accepts the file with that size and those times. On Windows and on file systems without a time of the last change of any kind, a file with the same size and modification time as the earlier one is not noticed by that. If its event arrives before the move, it is still only processed after its own quiet period: an attempt that is already under way checks for a newer event right before the file, or its copy on another file system, gets its sorted name.

Only one attempt for a name runs at a time, until its file is moved. If a quiet period ends meanwhile, or an event arrives with `settle_delay = "0s"`, the next attempt starts right after that. The one under way ends without moving the file if it has not come to the rename yet, also without a delay: the file can have got a name that is excluded. Two of them could otherwise copy the same file twice, or one could move the file that the other one is for. A new file does not wait until an earlier one with its name is ingested.

A file is only processed under the name that its directory lists. Windows, macOS and some Linux file systems can ignore case or take two forms of a character for the same, and Windows can also give a file a second, short name. After `private.pdf` was renamed to `PRIVATE.pdf`, the event for the earlier name still leads to the file then, and the exclude patterns, the quiet period and the limit to one attempt would apply to the wrong name. Paperflow does not try to find out which file another name belongs to, because no rule for that holds on every file system. It moves nothing under such a name, but lists the watch directory again and processes what has changed, as after lost events ([ADR-016](ADR-016-watcher-recovery.md)). While paperflow finds out whether the name of an event is listed, no file gets its sorted name: the event could be for any of them. If the name is not listed, or that cannot be found out, the quiet period starts again for every file that is waiting or being moved. Right before the file, or its copy, gets its sorted name, paperflow checks once more that the directory lists its name. This does not apply to the archive: paperflow itself gave the files in the ingest directory their names. Exclude patterns themselves are case-sensitive on every system.

The quiet period coalesces bursts of events into a single processing action and gives placeholder files time to receive their content before paperflow moves or ingests them.

## Alternatives Considered

- **Process every event idempotently:** Let the organizer handle duplicates by checking if the file was already moved. This would work but wastes I/O on stat calls and complicates error handling when a file disappears mid-processing.
- **Debounce globally (single timer for all events):** Simpler but delays processing of unrelated files. A burst of events for file A would delay processing of file B.
- **Longer/shorter window:** `2s` avoids common zero-byte placeholder races while keeping the tool responsive. Slower storage, scanners, or sync clients can increase `settle_delay`; users who prefer immediate local-only processing can reduce it.

## Consequences

- Except on Windows, which finds a name directly, paperflow lists the watch directory for each event, when the quiet period of a file has ended, and for each check in the move. With 10,000 files in it, one listing took half a millisecond on a local disk. A server can give an outdated listing right after another computer has changed something. A file that is missing in it stays where it is until it changes again or events are lost.
- A program that keeps writing to a file under another name than the listed one can keep other files waiting. If an event arrives right before a file would get its sorted name, that file waits for another quiet period, and a copy to another file system is made again.
- Each watched file has a small memory footprint (timer + path string) during the debounce window.
- Files that are still being written to when `settle_delay` expires may be processed before writing completes. This remains possible for very slow writers that do not emit write events, but the default greatly reduces the common placeholder race.
- The quiet period is configurable through `settle_delay`, `PAPERFLOW_SETTLE_DELAY`, or `--settle-delay`.
