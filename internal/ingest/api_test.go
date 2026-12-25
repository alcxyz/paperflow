package ingest

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestCheckAPI_Success(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Token test-token" {
			t.Errorf("unexpected auth header: %s", r.Header.Get("Authorization"))
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	if err := CheckAPI(server.URL, "test-token"); err != nil {
		t.Errorf("CheckAPI: %v", err)
	}
}

func TestCheckAPI_Unauthorized(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()

	err := CheckAPI(server.URL, "bad-token")
	if err == nil {
		t.Error("expected error for unauthorized response")
	}
}

func TestCheckAPI_Forbidden(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer server.Close()

	err := CheckAPI(server.URL, "bad-token")
	if err == nil {
		t.Error("expected error for forbidden response")
	}
}

func TestCheckAPI_ServerError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	err := CheckAPI(server.URL, "test-token")
	if err == nil {
		t.Error("expected error for 500 response")
	}
}

func TestCheckAPI_Unreachable(t *testing.T) {
	err := CheckAPI("http://127.0.0.1:1", "test-token")
	if err == nil {
		t.Error("expected error for unreachable server")
	}
}

func TestIngestAPI_Success(t *testing.T) {
	var receivedFilename string
	var receivedTitle string
	var receivedContent []byte

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/documents/post_document/" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Token test-token" {
			t.Errorf("unexpected auth: %s", r.Header.Get("Authorization"))
		}

		if err := r.ParseMultipartForm(10 << 20); err != nil {
			t.Fatalf("ParseMultipartForm: %v", err)
		}

		receivedTitle = r.FormValue("title")

		file, header, err := r.FormFile("document")
		if err != nil {
			t.Fatalf("FormFile: %v", err)
		}
		defer func() { _ = file.Close() }()
		receivedFilename = header.Filename
		receivedContent, _ = io.ReadAll(file)

		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	tmp := t.TempDir()
	srcFile := filepath.Join(tmp, "invoice.pdf")
	if err := os.WriteFile(srcFile, []byte("pdf data"), 0644); err != nil {
		t.Fatal(err)
	}

	if err := IngestAPI(openFile(t, srcFile), filepath.Base(srcFile), server.URL, "test-token"); err != nil {
		t.Fatalf("IngestAPI: %v", err)
	}

	if receivedFilename != "invoice.pdf" {
		t.Errorf("filename = %q, want %q", receivedFilename, "invoice.pdf")
	}
	if receivedTitle != "invoice" {
		t.Errorf("title = %q, want %q", receivedTitle, "invoice")
	}
	if string(receivedContent) != "pdf data" {
		t.Errorf("content = %q, want %q", string(receivedContent), "pdf data")
	}
}

func TestIngestAPI_ServerRejectsUpload(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte("No file was submitted"))
	}))
	defer server.Close()

	tmp := t.TempDir()
	srcFile := filepath.Join(tmp, "test.pdf")
	if err := os.WriteFile(srcFile, []byte("data"), 0644); err != nil {
		t.Fatal(err)
	}

	err := IngestAPI(openFile(t, srcFile), filepath.Base(srcFile), server.URL, "test-token")
	if err == nil {
		t.Error("expected error for rejected upload")
	}
}

func TestIngestAPI_TrailingSlashURL(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/documents/post_document/" {
			t.Errorf("unexpected path: %s (double slash?)", r.URL.Path)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	tmp := t.TempDir()
	srcFile := filepath.Join(tmp, "test.pdf")
	if err := os.WriteFile(srcFile, []byte("data"), 0644); err != nil {
		t.Fatal(err)
	}

	// URL with trailing slash should not cause double slash.
	if err := IngestAPI(openFile(t, srcFile), filepath.Base(srcFile), server.URL+"/", "test-token"); err != nil {
		t.Fatalf("IngestAPI: %v", err)
	}
}

func TestUploadTimeoutScalesWithSize(t *testing.T) {
	if got := uploadTimeout(0); got != minUploadTime {
		t.Errorf("uploadTimeout(0) = %v, want %v", got, minUploadTime)
	}
	// 300 MB at 32 KiB/s needs well over two hours.
	if got := uploadTimeout(300 << 20); got < 2*time.Hour {
		t.Errorf("uploadTimeout(300 MiB) = %v, want at least 2h", got)
	}
}

// loginServer redirects API requests to a login page that answers 200, as an
// authenticating proxy does.
func loginServer(t *testing.T, status int) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/login" {
			t.Error("the login redirect was followed")
			return
		}
		http.Redirect(w, r, "/login?next=synthetic-session", status)
	}))
	t.Cleanup(server.Close)
	return server
}

func TestAPIRejectsLoginRedirects(t *testing.T) {
	src := filepath.Join(t.TempDir(), "invoice.pdf")
	if err := os.WriteFile(src, []byte("data"), 0644); err != nil {
		t.Fatal(err)
	}

	for _, status := range []int{http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			server := loginServer(t, status)
			for name, err := range map[string]error{
				"CheckAPI":  CheckAPI(server.URL, "test-token"),
				"IngestAPI": IngestAPI(openFile(t, src), filepath.Base(src), server.URL, "test-token"),
			} {
				if err == nil {
					t.Errorf("%s accepted a redirect to a login page", name)
					continue
				}
				if !strings.Contains(err.Error(), server.URL+"/login") {
					t.Errorf("%s error should name the redirect target: %v", name, err)
				}
				if strings.Contains(err.Error(), "synthetic-session") {
					t.Errorf("%s error should leave out the query: %v", name, err)
				}
			}
		})
	}
}

// Paperless-ngx redirects /api/ to the schema view without checking the token;
// the view itself rejects a bad one.
func TestCheckAPI_SchemaRedirect(t *testing.T) {
	for _, prefix := range []string{"", "/paperless"} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case prefix + "/api/":
				w.Header().Set("Location", "schema/view/")
				w.WriteHeader(http.StatusFound)
			case prefix + "/api/schema/view/":
				if r.Header.Get("Authorization") != "Token test-token" {
					w.WriteHeader(http.StatusUnauthorized)
				}
			default:
				t.Errorf("unexpected path: %s", r.URL.Path)
			}
		}))
		defer server.Close()

		if err := CheckAPI(server.URL+prefix, "test-token"); err != nil {
			t.Errorf("CheckAPI(%q) with a valid token: %v", prefix, err)
		}
		if err := CheckAPI(strings.Replace(server.URL, "http", "HTTP", 1)+prefix, "test-token"); err != nil {
			t.Errorf("CheckAPI(%q) with an uppercase scheme: %v", prefix, err)
		}
		if err := CheckAPI(server.URL+prefix, "bad-token"); err == nil {
			t.Errorf("CheckAPI(%q) accepted a bad token", prefix)
		}
	}
}

func TestIngestAPI_SizeLimit(t *testing.T) {
	var received atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		file, _, err := r.FormFile("document")
		if err != nil {
			t.Errorf("FormFile: %v", err)
			return
		}
		n, _ := io.Copy(io.Discard, file)
		received.Store(n)
	}))
	defer server.Close()

	src := filepath.Join(t.TempDir(), "scan.pdf")
	if err := os.WriteFile(src, nil, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(src, maxUploadSize); err != nil {
		t.Fatal(err)
	}
	if err := IngestAPI(openFile(t, src), filepath.Base(src), server.URL, "test-token"); err != nil {
		t.Errorf("upload at the limit: %v", err)
	}
	if received.Load() != maxUploadSize {
		t.Errorf("server received %d bytes, want %d", received.Load(), maxUploadSize)
	}

	received.Store(0)
	if err := os.Truncate(src, maxUploadSize+1); err != nil {
		t.Fatal(err)
	}
	if err := IngestAPI(openFile(t, src), filepath.Base(src), server.URL, "test-token"); !errors.Is(err, ErrTooLarge) {
		t.Errorf("upload over the limit: %v, want ErrTooLarge", err)
	}
	if received.Load() != 0 {
		t.Error("a file over the limit was uploaded")
	}

	// It gets its answer even while another upload runs.
	uploadMu.Lock()
	done := make(chan error, 1)
	go func() { done <- IngestAPI(openFile(t, src), filepath.Base(src), server.URL, "test-token") }()
	select {
	case err := <-done:
		if !errors.Is(err, ErrTooLarge) {
			t.Errorf("upload over the limit: %v, want ErrTooLarge", err)
		}
	case <-time.After(5 * time.Second):
		t.Error("a file over the limit waits for other uploads")
	}
	uploadMu.Unlock()
	if _, err := os.Stat(src); err != nil {
		t.Errorf("the original should be kept: %v", err)
	}
}

func TestIngestAPI_OneUploadAtATime(t *testing.T) {
	var running, most atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		if now := running.Add(1); now > most.Load() {
			most.Store(now)
		}
		time.Sleep(20 * time.Millisecond)
		running.Add(-1)
	}))
	defer server.Close()

	src := filepath.Join(t.TempDir(), "invoice.pdf")
	if err := os.WriteFile(src, []byte("data"), 0644); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			if err := IngestAPI(openFile(t, src), filepath.Base(src), server.URL, "test-token"); err != nil {
				t.Errorf("IngestAPI: %v", err)
			}
		})
	}
	wg.Wait()
	if most.Load() != 1 {
		t.Errorf("%d uploads ran at the same time, want 1", most.Load())
	}
}
