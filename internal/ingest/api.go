package ingest

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	// checkTimeout bounds the startup/validation API check.
	checkTimeout = 30 * time.Second
	// responseTimeout bounds how long Paperless may take to answer once a
	// request has been sent.
	responseTimeout = 2 * time.Minute
	// minUploadTime and minUploadRate bound a whole upload, including a
	// stalled body transfer, while allowing large files over slow links.
	minUploadTime = 5 * time.Minute
	minUploadRate = 32 << 10 // bytes per second
	// maxUploadSize is the largest file that is uploaded. Uploads are built in
	// memory, so this and uploadMu bound the memory they use.
	maxUploadSize = 50 << 20
	// maxErrorBody limits how much of an error response is read and reported.
	maxErrorBody = 4 << 10
)

// ErrTooLarge reports a file over the upload limit.
var ErrTooLarge = fmt.Errorf("larger than the %d MiB upload limit", maxUploadSize>>20)

// uploadMu allows one upload at a time.
var uploadMu sync.Mutex

// client is shared by all Paperless requests. Unlike http.DefaultClient it
// cannot hang forever waiting for a response, and it does not follow redirects:
// a login page reached through one answers 200, which would pass for success.
var client = newClient()

func newClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = responseTimeout
	return &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// CheckAPI verifies that the Paperless-ngx API is reachable and the token is valid.
func CheckAPI(paperlessURL string, token string) error {
	ctx, cancel := context.WithTimeout(context.Background(), checkTimeout)
	defer cancel()

	root := strings.TrimRight(paperlessURL, "/") + "/api/"
	resp, err := getAPI(ctx, root, token)
	if err != nil {
		return err
	}
	// Current Paperless-ngx versions redirect the API root to the schema view,
	// before checking the token. Only that redirect is followed.
	if schema, ok := schemaRedirect(resp); ok {
		_ = resp.Body.Close()
		if resp, err = getAPI(ctx, schema, token); err != nil {
			return err
		}
	}
	defer func() { _ = resp.Body.Close() }()

	if isRedirect(resp) {
		return redirectError(resp)
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return fmt.Errorf("authentication failed (HTTP %d)", resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected response (HTTP %d)", resp.StatusCode)
	}

	return nil
}

// schemaRedirect returns the address of the schema view if resp redirects there.
func schemaRedirect(resp *http.Response) (string, bool) {
	location, err := resp.Location()
	if err != nil || !isRedirect(resp) {
		return "", false
	}
	schema, err := resp.Request.URL.Parse("schema/view/")
	if err != nil || location.String() != schema.String() {
		return "", false
	}
	return schema.String(), true
}

func getAPI(ctx context.Context, url, token string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("creating request: %w", err)
	}
	req.Header.Set("Authorization", "Token "+token)

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("connecting to paperless: %w", err)
	}
	return resp, nil
}

func isRedirect(resp *http.Response) bool {
	return resp.StatusCode >= 300 && resp.StatusCode < 400
}

// redirectError describes a redirect that was not followed. The query is left
// out because login redirects can carry session details.
func redirectError(resp *http.Response) error {
	target := "an unknown location"
	if location, err := resp.Location(); err == nil {
		target = location.Scheme + "://" + location.Host + location.Path
	}
	return fmt.Errorf("unexpected redirect to %s (HTTP %d): check that paperless_url is the final address and is not behind a login page", target, resp.StatusCode)
}

// IngestAPI uploads a file to Paperless-ngx via the REST API. It waits for an
// upload that is already running. A file over maxUploadSize is not uploaded and
// gives ErrTooLarge.
func IngestAPI(filePath string, paperlessURL string, token string) error {
	file, err := os.Open(filePath)
	if err != nil {
		return fmt.Errorf("opening file: %w", err)
	}
	defer func() { _ = file.Close() }()

	// Answer for a file that is too large without waiting or reading it.
	info, err := file.Stat()
	if err != nil {
		return fmt.Errorf("reading file size: %w", err)
	}
	if info.Size() > maxUploadSize {
		return ErrTooLarge
	}

	filename := filepath.Base(filePath)
	// The log shows which uploads were still waiting if the process is ended.
	if !uploadMu.TryLock() {
		log.Printf("%s waits for other uploads", filename)
		uploadMu.Lock()
	}
	defer uploadMu.Unlock()

	ext := filepath.Ext(filename)
	title := strings.TrimSuffix(filename, ext)

	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)

	part, err := writer.CreateFormFile("document", filename)
	if err != nil {
		return fmt.Errorf("creating form file: %w", err)
	}
	// The file can still grow. One byte more than allowed shows that it did.
	n, err := io.Copy(part, io.LimitReader(file, maxUploadSize+1))
	if err != nil {
		return fmt.Errorf("copying file data: %w", err)
	}
	if n > maxUploadSize {
		return ErrTooLarge
	}
	if err := writer.WriteField("title", title); err != nil {
		return fmt.Errorf("writing title field: %w", err)
	}
	if err := writer.Close(); err != nil {
		return fmt.Errorf("closing multipart writer: %w", err)
	}

	url := strings.TrimRight(paperlessURL, "/") + "/api/documents/post_document/"
	ctx, cancel := context.WithTimeout(context.Background(), uploadTimeout(int64(buf.Len())))
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, &buf)
	if err != nil {
		return fmt.Errorf("creating request: %w", err)
	}

	req.Header.Set("Content-Type", writer.FormDataContentType())
	req.Header.Set("Authorization", "Token "+token)

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("uploading to paperless: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if isRedirect(resp) {
		return redirectError(resp)
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
		return fmt.Errorf("paperless API returned %d: %s", resp.StatusCode, string(body))
	}

	return nil
}

// uploadTimeout returns the deadline for uploading size bytes: minUploadTime
// plus the time the upload takes at minUploadRate.
func uploadTimeout(size int64) time.Duration {
	return minUploadTime + time.Duration(size/minUploadRate)*time.Second
}
