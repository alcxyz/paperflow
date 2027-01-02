package fileops

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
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
	moves := map[string]func(t *testing.T, src, dst string) (string, error){
		"rename": func(_ *testing.T, src, dst string) (string, error) { return Move(src, dst) },
		"copy": func(t *testing.T, src, dst string) (string, error) {
			in, err := Open(src)
			if err != nil {
				return "", err
			}
			defer func() { _ = in.Close() }()
			path, moved, err := moveCopyTo(t, in, dst)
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
			path, err := move(t, src, dst)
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

// A move to another file system opens the file after it was described. Another file
// that is there by then, or the target of a link, is not copied anywhere.
func TestMoveCopiesOnlyTheDescribedFile(t *testing.T) {
	skipOnOverlay(t)
	tests := map[string]func(t *testing.T, src, other string) func(){
		"replaced": func(t *testing.T, src, other string) func() {
			writeFile(t, src, "document")
			return func() {
				if err := os.Rename(other, src); err != nil {
					t.Error(err)
				}
			}
		},
		"link": func(t *testing.T, src, other string) func() {
			if err := os.Symlink(other, src); err != nil {
				t.Skip(err)
			}
			return func() {}
		},
	}
	for name, prepare := range tests {
		t.Run(name, func(t *testing.T) {
			dir, sorted := t.TempDir(), t.TempDir()
			src, other := filepath.Join(dir, "scan.pdf"), filepath.Join(dir, "other.pdf")
			writeFile(t, other, "private")
			change := prepare(t, src, other)
			atStep = func(at string) {
				switch at {
				case "opening":
					change()
				case "creating":
					t.Error("a copy was started")
				}
			}
			rename = func(_, _ entry, _ lastCheck) error { return syscall.EXDEV }
			if runtime.GOOS == "windows" {
				rename = func(_, _ entry, _ lastCheck) error { return syscall.Errno(17) }
			}
			t.Cleanup(func() { atStep, rename = func(string) {}, renameNew })
			if _, err := Move(src, filepath.Join(sorted, "scan.pdf")); !errors.Is(err, ErrMoved) {
				t.Errorf("Move = %v, want %v", err, ErrMoved)
			}
			if names := dirNames(t, sorted); len(names) != 0 {
				t.Errorf("destination directory = %v, want empty", names)
			}
		})
	}
}

// Only a move to another file system may write a copy. A file that is gone when it
// is renamed was moved or removed on purpose, or its directory was replaced.
func TestMoveOpenDoesNotCopyAfterOtherErrors(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("an open file keeps its name until it is closed")
	}
	src, sorted := filepath.Join(t.TempDir(), "scan.pdf"), t.TempDir()
	writeFile(t, src, "document")
	in, err := Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close() }()
	atStep = func(at string) {
		switch at {
		case "placing":
			if err := os.Remove(src); err != nil {
				t.Error(err)
			}
		case "copied":
			t.Error("a copy was written")
		}
	}
	t.Cleanup(func() { atStep = func(string) {} })
	if _, _, _, err := MoveOpen(in, statOpen(t, in), filepath.Join(sorted, "scan.pdf"), noCheck, nil); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("MoveOpen = %v, want %v", err, fs.ErrNotExist)
	}
	if names := dirNames(t, sorted); len(names) != 0 {
		t.Errorf("destination directory = %v, want empty", names)
	}
}

func TestRenameNew(t *testing.T) {
	for name, renameFile := range renames {
		t.Run(name, func(t *testing.T) {
			rename := func(src, dst string) error { return renameFile(entryAt(t, src), entryAt(t, dst), noLastCheck) }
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

// renameWithNewIdentity is a rename on a file system that changes the identity.
func renameWithNewIdentity(src, dst entry, last lastCheck) error {
	if err := renameNew(src, dst, last); err != nil {
		return err
	}
	if info, err := dst.lstat(); err != nil || !info.Mode().IsRegular() {
		return err
	}
	old := entry{dst.dir, dst.name + ".old"}
	if err := renameNew(dst, old, noLastCheck); err != nil {
		return err
	}
	data, err := dst.dir.root.ReadFile(old.name)
	if err != nil {
		return err
	}
	info, err := old.lstat()
	if err != nil {
		return err
	}
	return errors.Join(dst.dir.root.WriteFile(dst.name, data, info.Mode().Perm()), dst.dir.root.Chtimes(dst.name, info.ModTime(), info.ModTime()), old.remove())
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

// The document can belong to another user and be readable for a group only.
func TestCopyIsReadableForOwner(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows keeps only the read-only bit of a mode")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "source.pdf")
	writeFile(t, src, "synthetic document")
	in, err := Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close() }()
	if err := os.Chmod(src, 0240); err != nil {
		t.Fatal(err)
	}
	dst, _, err := Copy(in, filepath.Join(dir, "copy.pdf"))
	if err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(dst); err != nil || info.Mode().Perm() != 0640 {
		t.Errorf("copy = %v, %v; want mode 0640", info, err)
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
		{"replaced by a new file with the same content", func(t *testing.T, src string) {
			writeFile(t, src+".new", "document")
			later := time.Now().Add(time.Hour)
			if err := errors.Join(os.Chtimes(src+".new", later, later), os.Rename(src+".new", src)); err != nil {
				t.Fatal(err)
			}
		}, ErrChanged.Error(), "document"},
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
		{"replaced by a link", func(t *testing.T, src string) {
			other := filepath.Join(t.TempDir(), "other.pdf")
			writeFile(t, other, "document")
			if err := os.Remove(src); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(other, src); err != nil {
				t.Skip(err)
			}
		}, ErrChanged.Error(), "document"},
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
			copied, err := copyToTemp(in, entryAt(t, filepath.Join(sorted, "scan.pdf")).dir, nil)
			_ = in.Close()
			if err != nil {
				t.Fatal(err)
			}
			defer copied.discard()
			want := statPath(t, src)
			tt.change(t, src)
			err = claimAndRemove(entryAt(t, src), want, copied.sum)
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

// Whatever is claimed gets its name back unless it is the document. What replaces it at
// the hidden name at any later time does not, whatever either of them is.
func TestClaimPutsBackOnlyWhatItTook(t *testing.T) {
	skipOnOverlay(t)
	document := Sum(sha256.Sum256([]byte("document")))
	claimed := map[string]func(path string) error{
		"document":     func(path string) error { return os.WriteFile(path, []byte("document"), 0644) },
		"another file": func(path string) error { return os.WriteFile(path, []byte("another"), 0644) },
		"unreadable file": func(path string) error {
			if err := os.WriteFile(path, []byte("document"), 0); err != nil {
				return err
			}
			if file, err := os.Open(path); err == nil {
				_ = file.Close()
				return errors.New("every file can be read here")
			}
			return nil
		},
		"link":      func(path string) error { return os.Symlink("somewhere", path) },
		"directory": func(path string) error { return os.Mkdir(path, 0755) },
	}
	addPipe(claimed)
	other := filepath.Join(t.TempDir(), "other.pdf")
	writeFile(t, other, "document") // the same content, so that only the identity differs
	replacements := map[string]func(path string) error{
		"file": claimed["document"],
		"link": func(path string) error { return os.Symlink(other, path) },
	}
	for first, create := range claimed {
		for second, replace := range replacements {
			t.Run(first+" replaced by a "+second, func(t *testing.T) {
				t.Cleanup(func() { atStep = func(string) {} })
				for step := 0; ; step++ {
					dir := t.TempDir()
					src := filepath.Join(dir, "scan.pdf")
					if err := create(src); err != nil {
						t.Skip(err)
					}
					want, err := Describe(src)
					if err != nil {
						t.Fatal(err)
					}
					var steps []string
					replaced, refused := false, false
					atStep = func(at string) {
						// No system call renames only a certain file, see ADR-005.
						if at != "claiming" && at != "placing" && at != "renaming" {
							steps = append(steps, at)
						}
						if len(steps) != step+1 || replaced {
							return
						}
						for _, name := range dirNames(t, dir) {
							if hidden := filepath.Join(dir, name); strings.HasPrefix(name, hiddenPrefix) {
								replaced = true
								err := errors.Join(os.Remove(hidden), replace(hidden))
								info, lstatErr := Describe(hidden)
								if err = errors.Join(err, lstatErr); err == nil && !os.SameFile(info, want) {
									continue
								} else if runtime.GOOS == "windows" { // an open file cannot always be replaced
									refused = true
								} else {
									t.Errorf("no other file at step %q: %v", at, err)
								}
							}
						}
					}
					err = claimAndRemove(entryAt(t, src), statPath(t, src), document)
					atStep = func(string) {}
					info, lstatErr := os.Lstat(src)
					if refused {
						t.Logf("a program cannot replace the file at step %d", step)
					} else if !replaced && first == "document" {
						if err != nil || lstatErr == nil {
							t.Errorf("removeOriginal = %v, original: %v; want it removed", err, lstatErr)
						}
					} else if !replaced && (lstatErr != nil || !os.SameFile(info, want)) {
						t.Errorf("removeOriginal = %v, %v; want the file at its name", err, lstatErr)
					} else if replaced && lstatErr == nil {
						t.Errorf("replaced at step %d of %q: removeOriginal = %v, and the replacement has the name", step, steps, err)
					}
					if step >= len(steps) {
						break
					}
				}
			})
		}
	}
}

// entryAt returns the entry for path, whose directory stays open until the test ends.
func entryAt(t *testing.T, path string) entry {
	t.Helper()
	dir, err := openFolder(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(dir.close)
	return entry{dir, filepath.Base(path)}
}

func moveCopyTo(t *testing.T, in *os.File, dst string) (string, *os.File, error) {
	t.Helper()
	path, moved, _, err := moveCopy(in, statOpen(t, in), nil, entryAt(t, in.Name()), entryAt(t, dst), nil, noLastCheck, nil)
	return path, moved, err
}

func statOpen(t *testing.T, file *os.File) fs.FileInfo {
	t.Helper()
	info, err := file.Stat()
	if err != nil {
		t.Fatal(err)
	}
	return info
}

func statPath(t *testing.T, path string) fs.FileInfo {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info
}

func claimAndRemove(src entry, want fs.FileInfo, sum Sum) error {
	taken, err := claim(src)
	if err != nil {
		return fmt.Errorf("the original stays: %w", err)
	}
	defer taken.close()
	_, err = taken.removeOriginal(want, sum)
	return err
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
	path, _, err := Copy(in, dst)
	return path, err
}

func noCheck(fs.FileInfo) error { return nil }

// Move moves whatever file is at src.
func Move(src, dst string) (string, error) {
	want, err := Describe(src)
	if err != nil {
		return "", err
	}
	path, _, err := MoveFile(src, want, dst, noCheck, nil)
	return path, err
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
			want, done, begun := statOpen(t, in), make(chan error, 1), make(chan struct{})
			t.Cleanup(func() { atStep = func(string) {} })
			atStep = func(step string) {
				if step == "opening source" {
					close(begun) // a rename before this would look like a change
				}
			}
			go func() {
				_, _, _, err := MoveOpen(in, want, filepath.Join(sorted, "scan.pdf"), noCheck, nil)
				done <- err
			}()
			<-begun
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
	path, moved, err := moveCopyTo(t, in, filepath.Join(sorted, "scan.pdf"))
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
	if err := checkUnchanged(entryAt(t, path), before); err != nil {
		t.Errorf("unchanged file: %v", err)
	}
	writeFile(t, path, "longer document")
	if err := checkUnchanged(entryAt(t, path), before); !errors.Is(err, ErrChanged) {
		t.Errorf("changed file: %v, want %v", err, ErrChanged)
	}
	if runtime.GOOS != "windows" {
		// A program can restore the size and modification time of a file.
		time.Sleep(50 * time.Millisecond) // file times have a coarse clock
		writeFile(t, path, "DOCUMENT")
		if err := os.Chtimes(path, before.ModTime(), before.ModTime()); err != nil {
			t.Fatal(err)
		}
		if err := checkUnchanged(entryAt(t, path), before); !errors.Is(err, ErrChanged) {
			t.Errorf("changed file with the same size and time: %v, want %v", err, ErrChanged)
		}
	}
	if err := checkUnchanged(entryAt(t, filepath.Join(dir, "missing.pdf")), before); !errors.Is(err, ErrMoved) {
		t.Errorf("missing file: %v, want %v", err, ErrMoved)
	}
}

// Whatever another program does to the original while it is moved to another file
// system, and whenever: if its write succeeds, what it wrote is still there after
// the move. The exception is a known limit (ADR-005): without a lease, a program
// that has kept the original open can write to it after the comparison.
func TestMoveCopyKeepsEveryEdit(t *testing.T) {
	skipOnOverlay(t)
	for _, step := range []string{"copied", "placed", "claimed", "read original", "compared", "removing"} {
		if step == "read original" && runtime.GOOS == "windows" {
			continue // writers are always kept out there
		}
		for _, writer := range writers() {
			for _, leased := range []bool{false, true} {
				if leased && (!useLeases || step == "read original") {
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
		useLeases, removeFile, atStep = oldLeases, entry.remove, func(string) {}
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
	if step == "read original" && writer.name == "has it mapped" {
		skipOnTmpfs(t, dir)
	}
	write := writer.start(t, src)
	hourAgo := time.Now().Add(-time.Hour) // file times have a coarse clock
	if err := os.Chtimes(src, hourAgo, hourAgo); err != nil {
		t.Fatal(err)
	}

	// The writer may have to wait until the move is done.
	written := make(chan error, 1)
	started, claimed := false, false
	atStep = func(at string) {
		if claimed = claimed || at == "claimed"; claimed && at == "read" {
			at = "read original"
		}
		if at != step || started {
			return
		}
		started = true
		go func() { written <- write() }()
		time.Sleep(30 * time.Millisecond)
	}
	removeFile = func(file entry) error {
		atStep("removing")
		return file.remove()
	}
	_, moved, moveErr := moveCopyTo(t, in, filepath.Join(sorted, "scan.pdf"))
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
	removeFile = func(entry) error { return errors.New("synthetic failure") }
	t.Cleanup(func() { removeFile = entry.remove })
	dir, sorted := t.TempDir(), t.TempDir()
	src := filepath.Join(dir, "scan.pdf")
	writeFile(t, src, "document")
	in, err := Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close() }()

	path, moved, left, err := moveCopy(in, statOpen(t, in), nil, entryAt(t, src), entryAt(t, filepath.Join(sorted, "scan.pdf")), nil, noLastCheck, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = moved.Close() }()
	data, err := io.ReadAll(moved)
	if err != nil || string(data) != "document" || readFile(t, path) != "document" {
		t.Errorf("returned file = %q, %v; want the copy", data, err)
	}
	names := dirNames(t, dir)
	if len(names) != 1 || readFile(t, filepath.Join(dir, names[0])) != "document" {
		t.Fatalf("source directory = %v, want the original under a hidden name", names)
	}
	if left == nil || left.Path != filepath.Join(dir, names[0]) {
		t.Errorf("returned original = %v, want %s, so that the user is told", left, names[0])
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
	copied, err := copyToTemp(in, entryAt(t, filepath.Join(sorted, "scan.pdf")).dir, nil)
	_ = in.Close()
	if err != nil {
		t.Fatal(err)
	}
	copied.release()
	_ = copied.file.Close() // it keeps writers out on Windows
	writeFile(t, copied.at.path(), "document with metadata")
	if err := claimAndRemove(entryAt(t, src), statPath(t, src), copied.sum); err != nil || fileExists(src) {
		t.Errorf("removeOriginal = %v, want the original removed", err)
	}
	if readFile(t, copied.at.path()) != "document with metadata" {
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
	if _, _, err := moveCopyTo(t, in, filepath.Join(sorted, strings.Repeat("x", 300)+".pdf")); err == nil {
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
	if got, err := openMoved(entryAt(t, path), in, want); err != nil || got != in {
		t.Errorf("the same file: %v, want the open file itself", err)
	}
	other := filepath.Join(dir, "other.pdf")
	for _, content := range []string{"another document", "DOCUMENT"} {
		writeFile(t, other, content)
		if _, err := openMoved(entryAt(t, other), in, want); !errors.Is(err, ErrMoved) || errors.Is(err, fs.ErrNotExist) {
			t.Errorf("another file with %q: %v, want %v", content, err, ErrMoved)
		}
	}
	if got, err := openMoved(entryAt(t, filepath.Join(dir, "missing.pdf")), in, want); err != nil || got != in {
		t.Errorf("no file: %v, want the open file", err)
	}

	// What a file system that changes identities on a rename looks like, and also a
	// replacement with the same content. The sorted file is the one to ingest.
	same := filepath.Join(dir, "same.pdf")
	writeFile(t, same, "document")
	got, err := openMoved(entryAt(t, same), in, want)
	if err != nil {
		t.Fatalf("a file with the same content: %v", err)
	}
	defer func() { _ = got.Close() }()
	gotInfo, err := got.Stat()
	sameInfo, sameErr := Describe(same)
	if err := errors.Join(err, sameErr); err != nil || !os.SameFile(gotInfo, sameInfo) {
		t.Errorf("returned file is not the sorted one (%v)", err)
	}
}

// What is ingested is the sorted file: a program that changes any other file must not
// get that into Paperless-ngx, also not through a file it opened long before. If the
// copy is changed before the original is removed, the original stays. A change to the
// original is not lost.
func TestMoveOpenReturnsTheSortedFile(t *testing.T) {
	skipOnOverlay(t)
	const aside = ".aside"
	replaceSame := func(path string) error {
		other := filepath.Join(t.TempDir(), "same.pdf")
		writeFile(t, other, "document")
		return os.Rename(other, path)
	}
	changes := map[string]func(src, sorted string, hidden []string) error{
		"nothing":        func(_, _ string, _ []string) error { return nil },
		"change hidden":  func(_, _ string, hidden []string) error { return each(hidden, rewrite) },
		"replace hidden": func(_, _ string, hidden []string) error { return each(hidden, replaceSame) },
		"change original": func(src, _ string, hidden []string) error {
			return each(append(inDir(hidden, filepath.Dir(src)), src), rewrite)
		},
		"change sorted":  func(_, sorted string, _ []string) error { return each([]string{sorted}, rewrite) },
		"replace sorted": func(_, sorted string, _ []string) error { return each([]string{sorted}, replaceSame) },
		"move sorted": func(_, sorted string, _ []string) error {
			return each([]string{sorted}, func(path string) error { return os.Rename(path, path+aside) })
		},
	}
	for name, renameFile := range renames {
		for _, crossDevice := range []bool{false, true} {
			// It returns the steps.
			move := func(t *testing.T, change func(src, sorted string, hidden []string) error, changeAt int) (steps []string) {
				withoutLeases(t)
				useRename(t, renameFile, crossDevice)
				src, sorted := filepath.Join(t.TempDir(), "scan.pdf"), filepath.Join(t.TempDir(), "scan.pdf")
				writeFile(t, src, "document")
				hourAgo := time.Now().Add(-time.Hour) // file times have a coarse clock
				if err := os.Chtimes(src, hourAgo, hourAgo); err != nil {
					t.Fatal(err)
				}
				in, err := Open(src)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = in.Close() }()

				var held []*os.File
				changedCopy, changedOriginal := false, false
				defer func() {
					for _, file := range held {
						_ = file.Close()
					}
				}()
				atStep = func(at string) {
					if steps = append(steps, at); len(steps) != changeAt {
						return
					}
					var hidden []string
					for _, dir := range []string{filepath.Dir(src), filepath.Dir(sorted)} {
						for _, name := range dirNames(t, dir) {
							path := filepath.Join(dir, name)
							if strings.HasPrefix(name, hiddenPrefix) {
								hidden = append(hidden, path)
							}
							// On Windows, an open file keeps the move from being done.
							if runtime.GOOS != "windows" {
								if file, err := os.OpenFile(path, os.O_WRONLY, 0); err == nil {
									held = append(held, file)
								}
							}
						}
					}
					before := fileContent(sorted)
					if err := change(src, sorted, hidden); err != nil && runtime.GOOS != "windows" {
						t.Fatal(err)
					}
					changedOriginal = holds(t, filepath.Dir(src), "DOCument")
					// Without content it is no copy: an empty file only takes the name, see
					// renameChecked.
					changedCopy = crossDevice && before != "" && fileExists(sorted) && fileContent(sorted) != before
				}
				path, got, _, err := MoveOpen(in, statOpen(t, in), sorted, noCheck, nil)
				atStep = func(string) {}
				if claimed := slices.Index(steps, "claiming"); changedCopy && (claimed < 0 || changeAt <= claimed) && fileContent(src) != "document" {
					t.Errorf("MoveOpen = %v, original = %q; want it in place", err, fileContent(src))
				}
				if changedOriginal && !holds(t, filepath.Dir(src), "DOCument") && !holds(t, filepath.Dir(sorted), "DOCument") {
					t.Errorf("MoveOpen = %v, and the change to the original is lost", err)
				}
				if err != nil {
					return steps // nothing is ingested
				}
				defer func() { _ = got.Close() }()
				for _, file := range held {
					if _, err := file.WriteAt([]byte("HELD"), 0); err != nil {
						t.Fatal(err)
					}
				}
				if !fileExists(path) {
					path += aside
				}
				if data, err := io.ReadAll(got); err != nil || string(data) != readFile(t, path) {
					t.Errorf("returned file = %q, %v; want the sorted one, %q", data, err, readFile(t, path))
				}
				return steps
			}
			steps := move(t, changes["nothing"], 0)
			for n, step := range steps {
				for what, change := range changes {
					// Once it is compared, another file at the name is a later one, as after
					// the move.
					if what == "replace sorted" && step != "placed" && step != "opening moved" {
						continue
					}
					// Too late to be noticed without a lease, see ADR-005.
					if (what == "change original" || what == "change hidden") && step == "compared" {
						continue
					}
					t.Run(fmt.Sprintf("%s/cross-device=%v/%d %s/%s", name, crossDevice, n, step, what), func(t *testing.T) {
						move(t, change, n+1)
					})
				}
			}
		}
	}
}

// holds reports whether a file in dir has the content.
func holds(t *testing.T, dir, content string) bool {
	return slices.ContainsFunc(dirNames(t, dir), func(name string) bool {
		return fileContent(filepath.Join(dir, name)) == content
	})
}

func inDir(paths []string, dir string) (found []string) {
	for _, path := range paths {
		if filepath.Dir(path) == dir {
			found = append(found, path)
		}
	}
	return found
}

// each calls do for each of the files that exist.
func each(paths []string, do func(string) error) error {
	for _, path := range paths {
		if fileExists(path) {
			if err := do(path); err != nil {
				return err
			}
		}
	}
	return nil
}

// On some network shares, all files look like the same one. Another file that gets the
// hidden name of the original while that is read must still not be removed with it.
func TestRemoveOriginalWithoutIdentities(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("an open file cannot always be replaced")
	}
	skipOnOverlay(t)
	withoutLeases(t)
	sameIdentity = func(_, _ fs.FileInfo) bool { return true }
	t.Cleanup(func() { sameIdentity, atStep = os.SameFile, func(string) {} })
	src := filepath.Join(t.TempDir(), "scan.pdf")
	writeFile(t, src, "document")
	replaced := false
	atStep = func(at string) {
		if at != "read" || replaced {
			return
		}
		for _, name := range dirNames(t, filepath.Dir(src)) {
			time.Sleep(20 * time.Millisecond) // change times have a coarse clock
			replaceKeepingTime(t, filepath.Join(filepath.Dir(src), name), "DOCUMENT")
			replaced = true
		}
	}
	err := claimAndRemove(entryAt(t, src), statPath(t, src), sha256.Sum256([]byte("document")))
	if err == nil || !replaced || fileContent(src) != "DOCUMENT" {
		t.Errorf("removeOriginal = %v, replaced = %v, file at the source = %q; want the other file there", err, replaced, fileContent(src))
	}
}

// Another file that takes the hidden name while the copy is read back must not get the final
// name, where Paperless-ngx could take it at once. On Windows, only its identity shows it.
func TestCopyRejectsReplacedHiddenFile(t *testing.T) {
	withoutLeases(t)
	src, dir := filepath.Join(t.TempDir(), "scan.pdf"), t.TempDir()
	writeFile(t, src, "document")
	in, err := Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close() }()
	replaced := false
	atStep = func(at string) {
		if at == "placed" {
			t.Error("the other file got the final name")
		}
		if at != "read" || replaced {
			return
		}
		for _, name := range dirNames(t, dir) {
			replaceKeepingTime(t, filepath.Join(dir, name), "DOCUMENT")
			replaced = true
		}
	}
	t.Cleanup(func() { atStep = func(string) {} })
	if path, _, err := Copy(in, filepath.Join(dir, "scan.pdf")); !errors.Is(err, ErrChanged) || !replaced {
		t.Errorf("Copy = %q, %v, replaced = %v; want %v", path, err, replaced, ErrChanged)
	}
}

// A sorted file with another size is not the document, also where all files look the same.
func TestMoveKeepsOriginalIfOtherFileWasPlaced(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("an open file cannot always be replaced")
	}
	skipOnOverlay(t)
	withoutLeases(t)
	sameIdentity = func(_, _ fs.FileInfo) bool { return true }
	t.Cleanup(func() { sameIdentity, atStep = os.SameFile, func(string) {} })
	for _, after := range []bool{false, true} {
		for name, replace := range map[string]func(t *testing.T, path string){
			"other size": func(t *testing.T, path string) { replaceKeepingTime(t, path, "other") },
			"other time": func(t *testing.T, path string) {
				replaceKeepingTime(t, path, "DOCUMENT")
				if err := os.Chtimes(path, time.Time{}, time.Now().Add(time.Hour)); err != nil {
					t.Fatal(err)
				}
			},
		} {
			t.Run(fmt.Sprintf("%s after the last check=%v", name, after), func(t *testing.T) {
				src, dir := filepath.Join(t.TempDir(), "scan.pdf"), t.TempDir()
				writeFile(t, src, "document")
				in, err := Open(src)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = in.Close() }()
				act := func() {
					for _, name := range dirNames(t, dir) {
						replace(t, filepath.Join(dir, name))
					}
				}
				want := ErrChanged
				if after {
					want = ErrPlaced
					afterLastCheck(t, act)
				} else {
					atStep = func(at string) {
						if at == "placing" {
							act()
						}
					}
				}
				_, _, err = moveCopyTo(t, in, filepath.Join(dir, "scan.pdf"))
				atStep = func(string) {}
				if !errors.Is(err, want) || fileContent(src) != "document" {
					t.Errorf("moveCopy = %v, original = %q; want %v and the original", err, fileContent(src), want)
				}
				if placed := fileExists(filepath.Join(dir, "scan.pdf")); placed != after {
					t.Errorf("the other file has the name of the document: %v", placed)
				}
			})
		}
	}
}

func TestCheckOpened(t *testing.T) {
	for name, tt := range map[string]struct {
		change func(path string) error
		want   error
	}{
		"unchanged": {func(string) error { return nil }, nil},
		"replaced": {func(path string) error {
			return errors.Join(os.Rename(path, path+".old"), os.WriteFile(path, []byte("document"), 0644))
		}, ErrMoved},
		"written to": {func(path string) error { return os.WriteFile(path, []byte("longer document"), 0644) }, ErrChanged},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "scan.pdf")
			writeFile(t, path, "document")
			described, err := Describe(path)
			if err := errors.Join(err, tt.change(path)); err != nil {
				t.Fatal(err)
			}
			file, err := Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = file.Close() }()
			if err := checkOpened(file, described); !errors.Is(err, tt.want) {
				t.Errorf("checkOpened = %v, want %v", err, tt.want)
			}
		})
	}
}

// A file that is written to while its move is prepared has not settled yet.
func TestMoveLeavesFileThatIsWritten(t *testing.T) {
	for name, move := range map[string]func(src, dst string, change func()) error{
		"MoveFile": func(src, dst string, change func()) error {
			described, err := Describe(src)
			if err != nil {
				return err
			}
			change()
			_, _, err = MoveFile(src, described, dst, noCheck, nil)
			return err
		},
		"MoveOpen": func(src, dst string, change func()) error {
			in, err := Open(src)
			if err != nil {
				return err
			}
			defer func() { _ = in.Close() }()
			atStep = func(at string) {
				if at == "opened both" {
					change()
				}
			}
			defer func() { atStep = func(string) {} }()
			_, sorted, _, err := MoveOpen(in, statOpen(t, in), dst, noCheck, nil)
			if err == nil {
				_ = sorted.Close()
			}
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			if name == "MoveOpen" && runtime.GOOS == "windows" {
				t.Skip("an open file cannot be written to")
			}
			src, dst := filepath.Join(t.TempDir(), "scan.pdf"), filepath.Join(t.TempDir(), "scan.pdf")
			writeFile(t, src, "document")
			err := move(src, dst, func() { writeFile(t, src, "longer document") })
			if !errors.Is(err, ErrChanged) || fileContent(src) != "longer document" || fileExists(dst) {
				t.Errorf("move = %v, file = %q; want %v and the file in place", err, fileContent(src), ErrChanged)
			}
		})
	}
}

// The file must still be the one that was described at the start once it has to be copied.
func TestMoveToOtherFileSystemKeepsDescription(t *testing.T) {
	skipOnOverlay(t)
	t.Cleanup(func() { rename = renameNew })
	for name, move := range moves {
		t.Run(name, func(t *testing.T) {
			src, dir := filepath.Join(t.TempDir(), "scan.pdf"), t.TempDir()
			writeFile(t, src, "document")
			root, err := StatDir(filepath.Dir(src))
			if err != nil {
				t.Fatal(err)
			}
			rename = func(from, to entry, last lastCheck) error {
				if from.dir.path == to.dir.path {
					return renameNew(from, to, last)
				}
				if runtime.GOOS == "windows" {
					// The open file cannot be written to.
					later := time.Now().Add(time.Hour)
					if err := os.Chtimes(src, later, later); err != nil {
						t.Error(err)
					}
				} else if err := os.WriteFile(src, []byte("document, more"), 0644); err != nil {
					t.Error(err)
				}
				if runtime.GOOS == "windows" {
					return syscall.Errno(17)
				}
				return syscall.EXDEV
			}
			if err := move(src, filepath.Join(dir, "scan.pdf"), root); !errors.Is(err, ErrChanged) || !fileExists(src) || len(dirNames(t, dir)) != 0 {
				t.Errorf("move = %v, destination = %v; want %v and the file in place", err, dirNames(t, dir), ErrChanged)
			}
		})
	}
}

// A file that takes the name of the original at any time before that is claimed stays, even
// if only its identity and change time show that it is another one: it can be incomplete.
func TestMoveCopyKeepsReplacedOriginal(t *testing.T) {
	skipOnOverlay(t)
	if runtime.GOOS == "windows" {
		t.Skip("an open file cannot be replaced in all steps")
	}
	withoutLeases(t)
	t.Cleanup(func() { atStep = func(string) {} })
	for changeAt, claimed := 1, false; !claimed; changeAt++ {
		src, dir := filepath.Join(t.TempDir(), "scan.pdf"), t.TempDir()
		writeFile(t, src, "document")
		in, err := Open(src)
		if err != nil {
			t.Fatal(err)
		}
		var replacement fs.FileInfo
		steps := 0
		atStep = func(step string) {
			if steps++; steps == changeAt {
				replaceKeepingTime(t, src, "document")
				replacement = statPath(t, src)
				claimed = step == "claiming" // the last one with this name
			}
		}
		_, moved, err := moveCopyTo(t, in, filepath.Join(dir, "scan.pdf"))
		atStep = func(string) {}
		if err == nil {
			_ = moved.Close()
		}
		_ = in.Close()
		if replacement == nil {
			t.Fatal("no step before the original is claimed")
		}
		if info, statErr := os.Lstat(src); statErr != nil || !os.SameFile(info, replacement) || !changeTime(info).Equal(changeTime(replacement)) {
			t.Errorf("replaced at step %d: move = %v, and the new file was touched (%v)", changeAt, err, statErr)
		}
	}
}

// The open file is what gets ingested, so it must be the described one, which is moved.
func TestMoveOpenRejectsOtherOpenFile(t *testing.T) {
	src, dir := filepath.Join(t.TempDir(), "scan.pdf"), t.TempDir()
	writeFile(t, src, "document")
	want, err := Describe(src)
	if err != nil {
		t.Fatal(err)
	}
	// Another file has the name only while it is opened.
	if err := os.Rename(src, src+".aside"); err != nil {
		t.Fatal(err)
	}
	writeFile(t, src, "another")
	in, err := Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close() }()
	if err := errors.Join(os.Rename(src, src+".other"), os.Rename(src+".aside", src)); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := MoveOpen(in, want, filepath.Join(dir, "scan.pdf"), noCheck, nil); !errors.Is(err, ErrMoved) || !fileExists(src) {
		t.Errorf("MoveOpen = %v, want %v and the file in place", err, ErrMoved)
	}
}

// What check looks at can change at any time during a move, for example while another move
// or a slow disk keeps it waiting. Until the document has its name at the destination, that
// ends the move, and nothing stays there. The same goes for an original that something else
// moved, such as another attempt: its copy would be a second one. And another file that took
// its name is not moved in its place.
func TestMoveChecksUntilPlaced(t *testing.T) {
	skipOnOverlay(t)
	errLate := errors.New("synthetic change")
	for name, renameFile := range renames {
		for n := range 12 {
			crossDevice, open, change := n&1 != 0, n&2 != 0, []string{"check", "gone", "replaced"}[n/4]
			if change != "check" && runtime.GOOS == "windows" {
				continue // an open file cannot be moved in all steps
			}
			t.Run(fmt.Sprintf("%s, cross-device: %v, open: %v, %s", name, crossDevice, open, change), func(t *testing.T) {
				useRename(t, renameFile, crossDevice)
				refused := 0
				for changeAt, late := 1, true; late; changeAt++ {
					src, dir := filepath.Join(t.TempDir(), "scan.pdf"), t.TempDir()
					dst := filepath.Join(dir, "scan.pdf")
					writeFile(t, src, "document")
					want := statPath(t, src)
					steps, placed, event := 0, false, false
					late = false
					atStep = func(at string) {
						if steps++; steps == changeAt {
							// During the look at the copy, which comes after the one at the
							// original, only the event for the change shows it.
							event = change == "check" || at == "described"
							info, err := os.Lstat(dst)
							late, placed = true, err == nil && info.Size() != 0
							if placed || change == "check" {
								return
							}
							if err := os.Rename(src, src+".elsewhere"); err != nil {
								t.Error(err)
							}
							if change == "replaced" {
								writeFile(t, src, "another document")
							}
						}
					}
					check := func(fs.FileInfo) error {
						if event {
							return errLate
						}
						return nil
					}
					err := moveChecked(t, src, want, dst, check, open)
					atStep = func(string) {}
					if late && !placed {
						refused++
						// Several errors tell that the original is no longer there.
						expected := err != nil && (change != "check" || errors.Is(err, errLate))
						if names := dirNames(t, dir); !expected || fileExists(src) == (change == "gone") || len(names) != 0 {
							t.Fatalf("step %d: move = %v, destination = %v; want an error and nothing there", changeAt, err, names)
						}
					} else if err != nil {
						t.Fatalf("step %d: %v, want the move to end", changeAt, err)
					}
				}
				if refused < 4 {
					t.Errorf("only %d steps before the document was placed", refused)
				}
			})
		}
	}
}

func moveChecked(t *testing.T, src string, want fs.FileInfo, dst string, check CheckDir, open bool) error {
	t.Helper()
	if !open {
		_, _, err := MoveFile(src, want, dst, check, nil)
		return err
	}
	in, err := Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close() }()
	_, sorted, _, err := MoveOpen(in, want, dst, check, nil)
	if err == nil {
		_ = sorted.Close()
	}
	return err
}
