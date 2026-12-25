package fileops

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestCopy(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.pdf")
	outDir := filepath.Join(dir, "out")
	writeFile(t, src, "content")
	modTime := time.Date(2025, 3, 4, 5, 6, 7, 0, time.UTC)
	if err := os.Chtimes(src, modTime, modTime); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(outDir, 0755); err != nil {
		t.Fatal(err)
	}

	dst := filepath.Join(outDir, "dst.pdf")
	got, err := copyPath(src, dst)
	if err != nil {
		t.Fatalf("Copy: %v", err)
	}

	if got != dst {
		t.Errorf("Copy returned %q, want %q", got, dst)
	}
	if content := readFile(t, dst); content != "content" {
		t.Errorf("content = %q, want content", content)
	}
	info, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if !info.ModTime().Equal(modTime) {
		t.Errorf("ModTime = %v, want %v", info.ModTime(), modTime)
	}
	if names := dirNames(t, outDir); len(names) != 1 {
		t.Errorf("destination dir = %v, want only dst.pdf (no temp files)", names)
	}
}

func TestCopyMissingSourceLeavesNoTempFile(t *testing.T) {
	dir := t.TempDir()

	if _, err := copyPath(filepath.Join(dir, "missing.pdf"), filepath.Join(dir, "dst.pdf")); err == nil {
		t.Fatal("Copy should fail for a missing source")
	}
	if names := dirNames(t, dir); len(names) != 0 {
		t.Errorf("dir = %v, want empty", names)
	}
}

func TestCopyNeverReplacesExistingFile(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.pdf")
	dst := filepath.Join(dir, "out.pdf")
	writeFile(t, src, "new")
	writeFile(t, dst, "old")

	got, err := copyPath(src, dst)
	if err != nil {
		t.Fatalf("Copy: %v", err)
	}
	if got == dst {
		t.Fatal("Copy should pick a new name when dst exists")
	}
	if !strings.HasPrefix(filepath.Base(got), "out_") || !strings.HasSuffix(got, ".pdf") {
		t.Errorf("Copy returned %q, want out_<timestamp>.pdf", got)
	}
	if readFile(t, dst) != "old" || readFile(t, got) != "new" {
		t.Error("existing file was modified")
	}
}

func TestConcurrentCopiesKeepEveryFile(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "invoice.pdf")

	const copies = 20
	var wg sync.WaitGroup
	errs := make(chan error, copies)
	for i := range copies {
		src := filepath.Join(dir, fmt.Sprintf("src%d", i))
		writeFile(t, src, fmt.Sprint(i))
		wg.Go(func() {
			if _, err := copyPath(src, dst); err != nil {
				errs <- err
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("Copy: %v", err)
	}

	seen := make(map[string]bool)
	for _, name := range dirNames(t, dir) {
		if strings.HasPrefix(name, "invoice") {
			seen[readFile(t, filepath.Join(dir, name))] = true
		}
	}
	if len(seen) != copies {
		t.Errorf("found %d distinct copies, want %d", len(seen), copies)
	}
}

func TestMove(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.pdf")
	dst := filepath.Join(dir, "dst.pdf")
	writeFile(t, src, "content")

	got, err := Move(src, dst)
	if err != nil {
		t.Fatalf("Move: %v", err)
	}
	if got != dst {
		t.Errorf("Move returned %q, want %q", got, dst)
	}
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Error("source should be gone after Move")
	}
	if content := readFile(t, dst); content != "content" {
		t.Errorf("content = %q, want content", content)
	}
}

func TestMoveCollisionSequence(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "invoice.pdf")

	var got []string
	for i := range 3 {
		src := filepath.Join(dir, fmt.Sprintf("src%d", i))
		writeFile(t, src, fmt.Sprint(i))
		path, err := Move(src, dst)
		if err != nil {
			t.Fatalf("Move %d: %v", i, err)
		}
		got = append(got, path)
	}

	if got[0] != dst {
		t.Errorf("first Move = %q, want %q", got[0], dst)
	}
	for i, path := range got {
		if content := readFile(t, path); content != fmt.Sprint(i) {
			t.Errorf("%s = %q, want %d", path, content, i)
		}
	}
}

func TestMoveFailsOnLongName(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.pdf")
	writeFile(t, src, "content")

	done := make(chan error, 1)
	go func() {
		_, err := Move(src, filepath.Join(dir, strings.Repeat("x", 300)+".pdf"))
		done <- err
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Error("Move should fail for a name longer than the filesystem allows")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Move did not return")
	}
}

func TestCopyFailsOnUnsearchableDir(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permissions are not enforced for root")
	}
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not apply mode bits to directories")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "src.pdf")
	locked := filepath.Join(dir, "locked")
	writeFile(t, src, "content")
	if err := os.Mkdir(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0755) })

	done := make(chan error, 1)
	go func() {
		_, err := copyPath(src, filepath.Join(locked, "dst.pdf"))
		done <- err
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Error("Copy into an unsearchable directory should fail")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Copy did not return")
	}
}

func TestCandidate(t *testing.T) {
	tests := []struct {
		n    int
		want string
	}{
		{0, "/d/invoice.pdf"},
		{1, "/d/invoice_42.pdf"},
		{2, "/d/invoice_42_2.pdf"},
	}
	for _, tt := range tests {
		if got := candidate("/d/invoice.pdf", 42, tt.n); got != tt.want {
			t.Errorf("candidate(%d) = %q, want %q", tt.n, got, tt.want)
		}
	}
}

func TestCopyPreservesPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows keeps only the read-only bit of a mode")
	}
	for _, mode := range []os.FileMode{0600, 0400, 0640, 0644, 0750} {
		t.Run(fmt.Sprintf("%04o", mode), func(t *testing.T) {
			dir := t.TempDir()
			src := filepath.Join(dir, "source.pdf")
			writeFile(t, src, "synthetic document")
			if err := os.Chmod(src, mode); err != nil {
				t.Fatal(err)
			}
			dst, err := copyPath(src, filepath.Join(dir, "copy.pdf"))
			if err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(dst)
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().Perm() != mode {
				t.Errorf("mode = %04o, want %04o", info.Mode().Perm(), mode)
			}
			if readFile(t, dst) != "synthetic document" {
				t.Error("copy content differs")
			}
		})
	}
}

func TestRemoveCopied(t *testing.T) {
	tests := []struct {
		name   string
		change func(t *testing.T, src string)
		want   string // content left at src; empty if src should be gone
		gone   bool   // removeCopied should report that src is missing
	}{
		{"unchanged", func(*testing.T, string) {}, "", false},
		{"already removed", func(t *testing.T, src string) {
			if err := os.Remove(src); err != nil {
				t.Fatal(err)
			}
		}, "", true},
		{"replaced", func(t *testing.T, src string) {
			other := src + ".new"
			writeFile(t, other, "another document")
			if err := os.Rename(other, src); err != nil {
				t.Fatal(err)
			}
		}, "another document", false},
		{"rewritten", func(t *testing.T, src string) {
			writeFile(t, src, "longer document")
		}, "longer document", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			src := filepath.Join(dir, "invoice.pdf")
			writeFile(t, src, "document")
			in, err := os.Open(src)
			if err != nil {
				t.Fatal(err)
			}
			placed, copied, err := copyUnique(in, filepath.Join(t.TempDir(), "invoice.pdf"))
			if err != nil {
				t.Fatal(err)
			}

			_ = in.Close()

			tt.change(t, src)
			err = removeCopied(src, copied)
			if (tt.gone && !errors.Is(err, fs.ErrNotExist)) || (!tt.gone && err != nil) {
				t.Fatalf("removeCopied: %v", err)
			}

			if content := readFile(t, placed); content != "document" {
				t.Errorf("copy = %q, want document", content)
			}
			names := dirNames(t, dir)
			if tt.want == "" {
				if len(names) != 0 {
					t.Errorf("source directory = %v, want empty", names)
				}
				return
			}
			if len(names) != 1 || readFile(t, src) != tt.want {
				t.Errorf("source directory = %v, want only invoice.pdf with %q", names, tt.want)
			}
		})
	}
}

func copyPath(src, dst string) (string, error) {
	in, err := os.Open(src)
	if err != nil {
		return "", err
	}
	defer func() { _ = in.Close() }()
	return Copy(in, dst)
}

func TestMoveOpen(t *testing.T) {
	tests := []struct {
		name    string
		change  func(t *testing.T, src string)
		wantErr error
		sorted  string
		left    string
	}{
		{"unchanged", func(*testing.T, string) {}, nil, "document", ""},
		{"gone", func(t *testing.T, src string) {
			if err := os.Rename(src, src+".old"); err != nil {
				t.Fatal(err)
			}
		}, ErrMoved, "", ""},
		{"replaced", func(t *testing.T, src string) {
			if err := os.Rename(src, src+".old"); err != nil {
				t.Fatal(err)
			}
			writeFile(t, src, "newer document")
		}, ErrMoved, "", "newer document"},
		{"replaced with the same size and time", func(t *testing.T, src string) {
			replaceKeepingTime(t, src, "DOCUMENT")
		}, ErrMoved, "", "DOCUMENT"},
		// Also what a file system that changes identities on a rename looks like.
		{"replaced with the same content", func(t *testing.T, src string) {
			replaceKeepingTime(t, src, "document")
		}, nil, "document", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir, sorted := t.TempDir(), t.TempDir()
			src := filepath.Join(dir, "scan.pdf")
			writeFile(t, src, "document")
			in, err := Open(src)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = in.Close() }()

			// The change happens while the move waits for its turn.
			placeMu.Lock()
			done := make(chan error, 1)
			go func() {
				_, err := MoveOpen(in, filepath.Join(sorted, "scan.pdf"))
				done <- err
			}()
			tt.change(t, src)
			placeMu.Unlock()
			if err := <-done; !errors.Is(err, tt.wantErr) {
				t.Fatalf("MoveOpen = %v, want %v", err, tt.wantErr)
			}

			if tt.wantErr != nil {
				if names := dirNames(t, sorted); len(names) != 0 {
					t.Errorf("sorted directory = %v, want empty", names)
				}
				if left := fileContent(src); left != tt.left {
					t.Errorf("file at the source = %q, want %q", left, tt.left)
				}
				return
			}
			data, err := io.ReadAll(in)
			if err != nil || string(data) != tt.sorted || readFile(t, filepath.Join(sorted, "scan.pdf")) != tt.sorted {
				t.Errorf("open file = %q, %v; want the moved file", data, err)
			}
		})
	}
}

// replaceKeepingTime puts another file with the given content at path, with the
// modification time of the file that was there.
func replaceKeepingTime(t *testing.T, path, content string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	writeFile(t, path, content)
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
}

// fileContent returns the content of path, or nothing if it does not exist.
func fileContent(path string) string {
	data, _ := os.ReadFile(path)
	return string(data)
}

// Moving to another file system copies the file and then removes the source,
// which must not be blocked by the handle it was copied from.
func TestMoveCopy(t *testing.T) {
	src := filepath.Join(t.TempDir(), "scan.pdf")
	writeFile(t, src, "document")
	in, err := Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close() }()
	path, err := moveCopy(in, filepath.Join(t.TempDir(), "scan.pdf"))
	if err != nil || readFile(t, path) != "document" {
		t.Errorf("moveCopy = %q, %v", path, err)
	}
	if _, err := os.Lstat(src); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("source still present: %v", err)
	}
}

func TestCheckFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "scan.pdf")
	writeFile(t, path, "document")
	in, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close() }()
	want, err := in.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if err := checkFile(path, in, want); err != nil {
		t.Errorf("the same file: %v", err)
	}
	other := filepath.Join(dir, "other.pdf")
	writeFile(t, other, "another document")
	if err := checkFile(other, in, want); !errors.Is(err, ErrMoved) || errors.Is(err, fs.ErrNotExist) {
		t.Errorf("another file: %v", err)
	}
	if err := checkFile(filepath.Join(dir, "missing.pdf"), in, want); !errors.Is(err, ErrMoved) || !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("no file: %v", err)
	}
}

func TestSameContent(t *testing.T) {
	block := strings.Repeat("x", 64<<10)
	tests := []struct {
		name string
		a, b string
		want bool
	}{
		{"empty", "", "", true},
		{"one block", block, block, true},
		{"several blocks", block + block + "end", block + block + "end", true},
		{"different last byte", block + "a", block + "b", false},
		{"shorter at a block end", block, block + "b", false},
		{"longer at a block end", block + "a", block, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a, b := filepath.Join(t.TempDir(), "a"), filepath.Join(t.TempDir(), "b")
			writeFile(t, a, tt.a)
			writeFile(t, b, tt.b)
			in, err := Open(a)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = in.Close() }()
			got, err := sameContent(b, in)
			if err != nil || got != tt.want {
				t.Errorf("sameContent = %v, %v; want %v", got, err, tt.want)
			}
		})
	}
}
