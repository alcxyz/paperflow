# ADR-009: Buffer multipart form in memory instead of streaming

**Status:** Accepted
**Date:** 2026-04-21
**Updated:** 2026-12-25 (upload limits and corrected rationale, per [#21](https://github.com/alcxyz/paperflow/issues/21))
**History:** [replaced text](archive/ADR-009-buffered-multipart-upload-history.md)
**Applies to:** `internal/ingest/api.go`

## Context

The API ingester uploads files to Paperless-ngx via multipart form POST. The initial implementation used `io.Pipe` to stream the form into the HTTP request, and Paperless rejected uploads with "No file was submitted" errors. The cause was not established. An earlier version of this ADR blamed a race between the pipe's writer and the request, but `io.Pipe` synchronizes readers and writers: starting the request before all data is written is how a pipe is meant to be used.

Paperflow uploads documents, typically well under 50 MB.

## Decision

Buffer the entire multipart form body in memory before sending the HTTP request. The file content and multipart boundaries are written to a `bytes.Buffer`, then the buffer is used as the request body.

Bound the memory this takes:

- Files over 50 MiB are not uploaded. The sorted original is kept, and the log and the notification say why it was not uploaded.
- One upload runs at a time. Others wait before reading their file, and the log names them.

Errors in reading the file, building the form and sending the request are returned separately. Each request has a deadline that grows with its size, and a shutdown waits for the running upload and those queued behind it ([ADR-016](ADR-016-watcher-recovery.md)).

## Alternatives Considered

- **Stream through `io.Pipe`:** Uses little memory at any file size, but needs a goroutine for the writer and has to pass its errors and cancellation to the request. Waiting for the writer to finish before the request starts reading would block, since a pipe holds no data. The size limit makes the savings small.
- **Temporary file on disk:** Write the multipart form to a temp file, then stream from disk. Avoids memory pressure but adds I/O and cleanup logic for no practical benefit at typical document sizes.
- **Chunked/resumable upload:** Paperless-ngx doesn't support this, so not an option.

## Consequences

- The request has a known length, and its body is complete before it is sent.
- Memory for uploads is bounded by the size limit and the growth of the buffer, not by the number or size of files.
- Files over 50 MiB have to be uploaded to Paperless-ngx another way, or ingested through a directory.
- A slow upload delays the ones waiting behind it. If the service manager ends paperflow while uploads wait, those files are sorted but not uploaded. The log names them.
