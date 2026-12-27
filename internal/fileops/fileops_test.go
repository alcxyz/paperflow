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

// Another program can create a file at the chosen name right before the rename.
func TestMoveKeepsLateArrival(t *testing.T) {
	moves := map[string]func(src, dst string) (string, error){
		"rename": Move,
		"copy": func(src, dst string) (string, error) {
			in, err := Open(src)
			if err != nil {
				return "", err
			}
			defer func() { _ = in.Close() }()
			path, moved, err := moveCopy(in, dst)
			if err == nil {
				_ = moved.Close()
			}
			return path, err
		},
	}
	for name, move := range moves {
		t.Run(name, func(t *testing.T) {
			if name == "copy" {
				skipOnOverlay(t)
			}
			src, dst := filepath.Join(t.TempDir(), "scan.pdf"), filepath.Join(t.TempDir(), "scan.pdf")
			writeFile(t, src, "document")
			arrived := false
			atStep = func(at string) {
				if at == "placing" && !arrived {
					arrived = true
					writeFile(t, dst, "from another program")
				}
			}
			t.Cleanup(func() { atStep = func(string) {} })
			path, err := move(src, dst)
			if err != nil {
				t.Fatal(err)
			}
			if path == dst || readFile(t, path) != "document" || readFile(t, dst) != "from another program" {
				t.Errorf("moved to %s with %q, and %s = %q; want both files", path, readFile(t, path), dst, readFile(t, dst))
			}
			if fileExists(src) {
				t.Error("source still present")
			}
		})
	}
}

func TestRenameNew(t *testing.T) {
	for name, rename := range map[string]func(src, dst string) error{"renameNew": renameNew, "renameChecked": renameChecked} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			src, dst := filepath.Join(dir, "a"), filepath.Join(dir, "b")
			writeFile(t, src, "a")
			writeFile(t, dst, "b")
			if err := rename(src, dst); !errors.Is(err, fs.ErrExist) {
				t.Errorf("rename to an existing file = %v, want %v", err, fs.ErrExist)
			}
			if readFile(t, src) != "a" || readFile(t, dst) != "b" {
				t.Error("a file was changed")
			}
			free := filepath.Join(dir, "c")
			if err := rename(src, free); err != nil || readFile(t, free) != "a" || fileExists(src) {
				t.Errorf("rename to a free name = %v", err)
			}
			if err := rename(src, free+"2"); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("rename of a missing file = %v, want %v", err, fs.ErrNotExist)
			}
		})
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

// The original can change between copying it and removing it.
func TestRemoveOriginal(t *testing.T) {
	skipOnOverlay(t)
	tests := []struct {
		name   string
		change func(t *testing.T, src string)
		want   string // part of the error
		left   string // content left at src; empty if src should be gone
	}{
		{"unchanged", func(*testing.T, string) {}, "", ""},
		{"already removed", func(t *testing.T, src string) {
			if err := os.Remove(src); err != nil {
				t.Fatal(err)
			}
		}, "the original stays", ""},
		{"replaced", func(t *testing.T, src string) {
			replaceKeepingTime(t, src, "DOCUMENT")
		}, ErrChanged.Error(), "DOCUMENT"},
		{"rewritten", func(t *testing.T, src string) {
			writeFile(t, src, "longer document")
		}, ErrChanged.Error(), "longer document"},
		{"rewritten with the same size and time", func(t *testing.T, src string) {
			info, err := os.Stat(src)
			if err != nil {
				t.Fatal(err)
			}
			writeFile(t, src, "DOCUMENT")
			if err := os.Chtimes(src, info.ModTime(), info.ModTime()); err != nil {
				t.Fatal(err)
			}
		}, ErrChanged.Error(), "DOCUMENT"},
		{"replaced by a directory", func(t *testing.T, src string) {
			if err := os.Rename(src, src+".old"); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(src, 0755); err != nil {
				t.Fatal(err)
			}
		}, ErrChanged.Error(), ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir, sorted := t.TempDir(), t.TempDir()
			src := filepath.Join(dir, "invoice.pdf")
			writeFile(t, src, "document")
			in, err := Open(src)
			if err != nil {
				t.Fatal(err)
			}
			copied, sum, err := copyToTemp(in, sorted)
			_ = in.Close()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = copied.Close() }()

			tt.change(t, src)
			err = removeOriginal(src, sum)
			if (err == nil) != (tt.want == "") || (err != nil && !strings.Contains(err.Error(), tt.want)) {
				t.Fatalf("removeOriginal = %v, want %q", err, tt.want)
			}
			if gone := tt.name == "already removed"; errors.Is(err, fs.ErrNotExist) != gone {
				t.Errorf("errors.Is(%v, fs.ErrNotExist) = %v, want %v", err, !gone, gone)
			}
			if left := fileContent(src); left != tt.left {
				t.Errorf("file at the source = %q, want %q", left, tt.left)
			}
			for _, name := range dirNames(t, dir) {
				if strings.HasPrefix(name, ".") {
					t.Errorf("%s was left in the source directory", name)
				}
			}
		})
	}
}

func fileExists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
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
		// The opened file can still be changed under its other name.
		{"replaced with the same content", func(t *testing.T, src string) {
			replaceKeepingTime(t, src, "document")
		}, ErrMoved, "", "document"},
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
				_, _, err := MoveOpen(in, filepath.Join(sorted, "scan.pdf"))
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
	skipOnOverlay(t)
	src, sorted := filepath.Join(t.TempDir(), "scan.pdf"), t.TempDir()
	writeFile(t, src, "document")
	in, err := Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close() }()
	path, moved, err := moveCopy(in, filepath.Join(sorted, "scan.pdf"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = moved.Close() }()
	if _, err := os.Lstat(src); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("source still present: %v", err)
	}
	data, err := io.ReadAll(moved)
	if err != nil || string(data) != "document" || readFile(t, path) != "document" {
		t.Errorf("returned file = %q, %v, and %s = %q; want the sorted document", data, err, path, readFile(t, path))
	}
	if names := dirNames(t, sorted); len(names) != 1 {
		t.Errorf("destination directory = %v, want only the document", names)
	}
}

// A copy of a file that changes meanwhile can be a mix of versions, so it is not
// used. The change causes an event of its own.
func TestCheckUnchanged(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "scan.pdf")
	writeFile(t, path, "document")
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := checkUnchanged(path, before); err != nil {
		t.Errorf("unchanged file: %v", err)
	}
	writeFile(t, path, "longer document")
	if err := checkUnchanged(path, before); !errors.Is(err, ErrChanged) {
		t.Errorf("changed file: %v, want %v", err, ErrChanged)
	}
	if runtime.GOOS != "windows" {
		// A program can restore the size and modification time of a file.
		time.Sleep(50 * time.Millisecond) // file times have a coarse clock
		writeFile(t, path, "DOCUMENT")
		if err := os.Chtimes(path, before.ModTime(), before.ModTime()); err != nil {
			t.Fatal(err)
		}
		if err := checkUnchanged(path, before); !errors.Is(err, ErrChanged) {
			t.Errorf("changed file with the same size and time: %v, want %v", err, ErrChanged)
		}
	}
	if err := checkUnchanged(filepath.Join(dir, "missing.pdf"), before); !errors.Is(err, ErrMoved) {
		t.Errorf("missing file: %v, want %v", err, ErrMoved)
	}
}

// Whatever another program does to the original while it is moved to another file
// system, and whenever: if its write succeeds, what it wrote is still there after
// the move. The exception is a known limit (ADR-005): without a lease, a program
// that has kept the original open can write to it after the comparison.
func TestMoveCopyKeepsEveryEdit(t *testing.T) {
	skipOnOverlay(t)
	for _, step := range []string{"copied", "placed", "claimed", "compared", "removing"} {
		for _, writer := range writers() {
			for _, leased := range []bool{false, true} {
				if leased && !useLeases {
					continue
				}
				if !leased && writer.keepsOpen && (step == "compared" || step == "removing") {
					continue
				}
				t.Run(fmt.Sprintf("%s/%s/lease=%v", step, writer.name, leased), func(t *testing.T) {
					testMoveCopyKeepsEdit(t, step, leased, writer)
				})
			}
		}
	}
}

const (
	oldContent = "the old content"
	newContent = "the new content" // of the same length
)

// writer changes the content of a file to newContent.
type writer struct {
	name      string
	keepsOpen bool // from before the move
	// start is called before the move. The result is called during the move, and
	// returns an error if the write did not succeed.
	start func(t *testing.T, path string) (write func() error)
}

func writers() []writer {
	return append(platformWriters(), []writer{
		{"rewrites it", false, func(_ *testing.T, path string) func() error {
			return func() error {
				file, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0)
				if err != nil {
					return err
				}
				_, err = file.WriteString(newContent)
				return errors.Join(err, file.Close())
			}
		}},
		{"creates it if needed", false, func(_ *testing.T, path string) func() error {
			return func() error { return os.WriteFile(path, []byte(newContent), 0644) }
		}},
		{"replaces it", false, func(_ *testing.T, path string) func() error {
			return func() error {
				if err := os.WriteFile(path+".new", []byte(newContent), 0644); err != nil {
					return err
				}
				return os.Rename(path+".new", path)
			}
		}},
		{"moves it away and writes to it", false, func(_ *testing.T, path string) func() error {
			return func() error {
				if err := os.Rename(path, path+".old"); err != nil {
					return err
				}
				return os.WriteFile(path+".old", []byte(newContent), 0644)
			}
		}},
		{"has it open", true, func(t *testing.T, path string) func() error {
			file, err := os.OpenFile(path, os.O_WRONLY, 0)
			if err != nil { // on Windows
				return func() error { return err }
			}
			t.Cleanup(func() { _ = file.Close() })
			return func() error {
				_, err := file.WriteAt([]byte(newContent), 0)
				return err
			}
		}},
	}...)
}

func testMoveCopyKeepsEdit(t *testing.T, step string, leased bool, writer writer) {
	oldLeases := useLeases
	t.Cleanup(func() {
		useLeases, removeFile, atStep = oldLeases, os.Remove, func(string) {}
	})
	useLeases = leased
	dir, sorted := t.TempDir(), t.TempDir()
	src := filepath.Join(dir, "scan.pdf")
	writeFile(t, src, oldContent)
	in, err := Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close() }()
	if leased {
		requireLease(t, in)
	}
	write := writer.start(t, src)

	// The writer may have to wait until the move is done.
	written := make(chan error, 1)
	started := false
	atStep = func(at string) {
		if at != step {
			return
		}
		started = true
		go func() { written <- write() }()
		time.Sleep(30 * time.Millisecond)
	}
	removeFile = func(path string) error {
		atStep("removing")
		return os.Remove(path)
	}
	_, moved, moveErr := moveCopy(in, filepath.Join(sorted, "scan.pdf"))
	if moveErr == nil {
		_ = moved.Close()
	}
	if !started {
		if !leased || !errors.Is(moveErr, ErrInUse) || fileContent(src) != oldContent {
			t.Fatalf("the move ended before the step %q: %v", step, moveErr)
		}
		return // moved later, when the writer is done
	}
	if err := <-written; err != nil {
		return // the other program knows that it did not write
	}
	for _, d := range []string{dir, sorted} {
		for _, name := range dirNames(t, d) {
			if readFile(t, filepath.Join(d, name)) == newContent {
				return
			}
		}
	}
	t.Errorf("the edit is gone (move: %v): %v, %v", moveErr, dirNames(t, dir), dirNames(t, sorted))
}

// The copy stays when the original cannot be removed.
func TestMoveCopyKeepsTheCopy(t *testing.T) {
	skipOnOverlay(t)
	removeFile = func(string) error { return errors.New("synthetic failure") }
	t.Cleanup(func() { removeFile = os.Remove })
	dir, sorted := t.TempDir(), t.TempDir()
	src := filepath.Join(dir, "scan.pdf")
	writeFile(t, src, "document")
	in, err := Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close() }()

	path, moved, err := moveCopy(in, filepath.Join(sorted, "scan.pdf"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = moved.Close() }()
	data, err := io.ReadAll(moved)
	if err != nil || string(data) != "document" || readFile(t, path) != "document" {
		t.Errorf("returned file = %q, %v; want the copy", data, err)
	}
	if names := dirNames(t, dir); len(names) != 1 || readFile(t, filepath.Join(dir, names[0])) != "document" {
		t.Errorf("source directory = %v, want the original under a hidden name", names)
	}
}

// A program that works on newly sorted files must not make the original look
// changed: it would be moved again, without end.
func TestRemoveOriginalIgnoresChangesToTheCopy(t *testing.T) {
	skipOnOverlay(t)
	src, sorted := filepath.Join(t.TempDir(), "scan.pdf"), t.TempDir()
	writeFile(t, src, "document")
	in, err := Open(src)
	if err != nil {
		t.Fatal(err)
	}
	copied, sum, err := copyToTemp(in, sorted)
	_ = in.Close()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = copied.Close() }()
	writeFile(t, copied.Name(), "document with metadata")
	if err := removeOriginal(src, sum); err != nil || fileExists(src) {
		t.Errorf("removeOriginal = %v, want the original removed", err)
	}
	if readFile(t, copied.Name()) != "document with metadata" {
		t.Error("the change to the copy is gone")
	}
}

// Touching the source would make a watcher try again, without end.
func TestMoveCopyFailureLeavesTheSource(t *testing.T) {
	skipOnOverlay(t)
	src, sorted := filepath.Join(t.TempDir(), "scan.pdf"), t.TempDir()
	writeFile(t, src, "document")
	in, err := Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close() }()

	before, err := os.Stat(filepath.Dir(src))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := moveCopy(in, filepath.Join(sorted, strings.Repeat("x", 300)+".pdf")); err == nil {
		t.Fatal("moveCopy should fail for a name that is too long")
	}
	after, err := os.Stat(filepath.Dir(src))
	if err != nil {
		t.Fatal(err)
	}
	if fileContent(src) != "document" || !after.ModTime().Equal(before.ModTime()) {
		t.Error("the source directory was changed")
	}
	if names := dirNames(t, sorted); len(names) != 0 {
		t.Errorf("destination directory = %v, want empty", names)
	}
}

func TestOpenMoved(t *testing.T) {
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
	if got, err := openMoved(path, in, want); err != nil || got != in {
		t.Errorf("the same file: %v, want the open file itself", err)
	}
	other := filepath.Join(dir, "other.pdf")
	writeFile(t, other, "another document")
	if _, err := openMoved(other, in, want); !errors.Is(err, ErrMoved) || errors.Is(err, fs.ErrNotExist) {
		t.Errorf("another file: %v", err)
	}
	if got, err := openMoved(filepath.Join(dir, "missing.pdf"), in, want); err != nil || got != in {
		t.Errorf("no file: %v, want the open file", err)
	}

	// What a file system that changes identities on a rename looks like, and also
	// a replacement with the same content. Edits to either file must not reach the
	// ingestion.
	same := filepath.Join(dir, "same.pdf")
	writeFile(t, same, "document")
	got, err := openMoved(same, in, want)
	if err != nil {
		t.Fatalf("a file with the same content: %v", err)
	}
	defer func() { _ = got.Close() }()
	for _, edited := range []string{path, same} {
		// Open keeps writers out of the first one on Windows.
		if err := os.WriteFile(edited, []byte("private"), 0644); err != nil && runtime.GOOS != "windows" {
			t.Fatal(err)
		}
	}
	if data, err := io.ReadAll(got); err != nil || string(data) != "document" {
		t.Errorf("returned file = %q, %v; want the sorted document", data, err)
	}
	_ = got.Close() // Windows can show a removed file until it is closed
	if names := dirNames(t, dir); len(names) != 3 {
		t.Errorf("directory = %v, want no temporary file", names)
	}
}
