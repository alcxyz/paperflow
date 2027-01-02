package fileops

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// TestCopyEmitsMovedTo guards Paperless-ngx's inotify consumer, which only
// reacts to IN_CLOSE_WRITE, IN_MOVED_TO and IN_MODIFY. The final file name
// must receive one of them (a hard link, for example, emits only IN_CREATE).
func TestCopyEmitsMovedTo(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(t.TempDir(), "invoice.pdf")
	writeFile(t, src, "content")

	fd, err := syscall.InotifyInit1(syscall.IN_NONBLOCK | syscall.IN_CLOEXEC)
	if err != nil {
		t.Skipf("inotify unavailable: %v", err)
	}
	defer func() { _ = syscall.Close(fd) }()
	mask := uint32(syscall.IN_CLOSE_WRITE | syscall.IN_MOVED_TO | syscall.IN_MODIFY)
	if _, err := syscall.InotifyAddWatch(fd, dir, mask); err != nil {
		t.Fatal(err)
	}

	if _, err := copyPath(src, filepath.Join(dir, "invoice.pdf")); err != nil {
		t.Fatalf("Copy: %v", err)
	}

	buf := make([]byte, 64*1024)
	n, err := syscall.Read(fd, buf)
	if err != nil {
		t.Fatalf("reading inotify events: %v", err)
	}
	for offset := 0; offset+syscall.SizeofInotifyEvent <= n; {
		event := (*syscall.InotifyEvent)(unsafe.Pointer(&buf[offset]))
		nameStart := offset + syscall.SizeofInotifyEvent
		name := string(bytes.TrimRight(buf[nameStart:nameStart+int(event.Len)], "\x00"))
		if name == "invoice.pdf" && event.Mask&syscall.IN_MOVED_TO != 0 {
			return
		}
		offset = nameStart + int(event.Len)
	}
	t.Error("final file name received no IN_MOVED_TO event")
}

func TestMoveAcrossFilesystemsPreservesPermissions(t *testing.T) {
	skipOnOverlay(t)
	dir, err := os.MkdirTemp("/dev/shm", "paperflow-test-*")
	if err != nil {
		t.Skipf("second filesystem unavailable: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	src := filepath.Join(t.TempDir(), "source.pdf")
	writeFile(t, src, "synthetic document")
	if err := os.Chmod(src, 0600); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, "copy.pdf")
	// Prove the move must take the copy fallback on this host.
	if err := os.Rename(src, dst); !errors.Is(err, syscall.EXDEV) {
		t.Skipf("cross-device rename unavailable: %v", err)
	}
	got, err := Move(src, dst)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(got)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 || readFile(t, got) != "synthetic document" {
		t.Error("move did not preserve permissions and content")
	}
	if _, err := os.Lstat(src); !os.IsNotExist(err) {
		t.Errorf("source still present: %v", err)
	}
	if names := dirNames(t, dir); len(names) != 1 {
		t.Errorf("destination directory = %v, want only final file", names)
	}
}

func TestMoveOpenAcrossFilesystems(t *testing.T) {
	skipOnOverlay(t)
	dir, err := os.MkdirTemp("/dev/shm", "paperflow-test-*")
	if err != nil {
		t.Skipf("second filesystem unavailable: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	src := filepath.Join(t.TempDir(), "source.pdf")
	writeFile(t, src, "synthetic document")
	dst := filepath.Join(dir, "copy.pdf")
	// Prove the move must take the copy fallback on this host.
	if err := os.Rename(src, dst); !errors.Is(err, syscall.EXDEV) {
		t.Skipf("cross-device rename unavailable: %v", err)
	}
	in, err := Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close() }()

	got, moved, _, err := MoveOpen(in, statOpen(t, in), dst, noCheck, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = moved.Close() }()
	data, err := io.ReadAll(moved)
	if err != nil || string(data) != "synthetic document" || readFile(t, got) != "synthetic document" {
		t.Errorf("open file = %q, %v; want the moved file from its start", data, err)
	}
	if _, err := os.Lstat(src); !os.IsNotExist(err) {
		t.Errorf("source still present: %v", err)
	}
}

// A program that can still write to the original would lose what it writes after
// the original is removed. A writable memory mapping is the hardest case: a write
// to it may change no file time.
func TestMoveCopyWaitsForWriters(t *testing.T) {
	tests := []struct {
		name string
		open func(t *testing.T, path string) (closeWriter func())
	}{
		{"open for writing", func(t *testing.T, path string) func() {
			writer, err := os.OpenFile(path, os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			return func() { _ = writer.Close() }
		}},
		{"mapped", func(t *testing.T, path string) func() {
			data := mapFile(t, path)
			data[0] = 'D'
			return func() { _ = syscall.Munmap(data) }
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src, sorted := filepath.Join(t.TempDir(), "scan.pdf"), t.TempDir()
			writeFile(t, src, "document")
			in, err := Open(src)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = in.Close() }()
			requireLease(t, in)

			closeWriter := tt.open(t, src)
			if _, _, err := moveCopyTo(t, in, filepath.Join(sorted, "scan.pdf")); !errors.Is(err, ErrInUse) {
				t.Errorf("moveCopy = %v, want %v", err, ErrInUse)
			}
			if names := dirNames(t, sorted); len(names) != 0 || !fileExists(src) {
				t.Errorf("sorted directory = %v, source exists = %v; want nothing moved", names, fileExists(src))
			}

			closeWriter()
			_, moved, err := moveCopyTo(t, in, filepath.Join(sorted, "scan.pdf"))
			if err != nil {
				t.Fatalf("moveCopy without a writer: %v", err)
			}
			_ = moved.Close()
			if fileExists(src) {
				t.Error("source still present")
			}
		})
	}
}

// A program that starts to open the original for writing during the move waits,
// and then writes to a file that is still there.
func TestMoveCopyYieldsToWaitingWriters(t *testing.T) {
	tests := []struct {
		step    string
		wantErr error
		sorted  int
	}{
		{"copied", ErrChanged, 0},
		// The older version is already sorted.
		{"placed", nil, 1},
		{"claimed", nil, 1},
		{"compared", nil, 1},
	}
	for _, tt := range tests {
		t.Run(tt.step, func(t *testing.T) {
			src, sorted := filepath.Join(t.TempDir(), "scan.pdf"), t.TempDir()
			writeFile(t, src, "document")
			in, err := Open(src)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = in.Close() }()
			requireLease(t, in)

			written := make(chan error, 1)
			atStep = func(at string) {
				if at != tt.step {
					return
				}
				go func() {
					// This path works whatever the name of the file is.
					written <- os.WriteFile(fmt.Sprintf("/proc/self/fd/%d", in.Fd()), []byte("edited document"), 0)
				}()
				time.Sleep(100 * time.Millisecond)
			}
			t.Cleanup(func() { atStep = func(string) {} })

			_, moved, err := moveCopyTo(t, in, filepath.Join(sorted, "scan.pdf"))
			if !errors.Is(err, tt.wantErr) {
				t.Errorf("moveCopy = %v, want %v", err, tt.wantErr)
			}
			if err == nil {
				_ = moved.Close()
			}
			if err := <-written; err != nil {
				t.Fatal(err)
			}
			if left := fileContent(src); left != "edited document" {
				t.Errorf("original = %q, want the edit", left)
			}
			if names := dirNames(t, sorted); len(names) != tt.sorted {
				t.Errorf("sorted directory = %v, want %d files", names, tt.sorted)
			}
		})
	}
}

// Without a lease, a program that has mapped the copy can change it without changing its
// times. The content is read again after the rename then.
func TestMoveReadsThePlacedCopyAgain(t *testing.T) {
	t.Run("in place", func(t *testing.T) { testChangedCopy(t, func(string) error { return nil }) })
	t.Run("moved on", func(t *testing.T) {
		testChangedCopy(t, func(path string) error { return os.Rename(path, path+".moved") })
	})
	t.Run("removed", func(t *testing.T) { testChangedCopy(t, os.Remove) })
}

func testChangedCopy(t *testing.T, placed func(path string) error) {
	skipOnOverlay(t)
	withoutLeases(t)
	src, sorted := filepath.Join(t.TempDir(), "scan.pdf"), t.TempDir()
	writeFile(t, src, "document")
	in, err := Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close() }()
	var data []byte
	atStep = func(at string) {
		switch at {
		case "copied":
			path := filepath.Join(sorted, dirNames(t, sorted)[0])
			data = mapFile(t, path)
			data[0] = 'd' // the first write can change the times
		case "placed":
			if err := placed(filepath.Join(sorted, "scan.pdf")); err != nil {
				t.Error(err)
			}
		}
	}
	t.Cleanup(func() {
		atStep = func(string) {}
		_ = syscall.Munmap(data)
	})
	afterLastCheck(t, func() { copy(data, "DOC") })
	if _, _, err := moveCopyTo(t, in, filepath.Join(sorted, "scan.pdf")); !errors.Is(err, ErrPlaced) || fileContent(src) != "document" {
		t.Errorf("move = %v, original = %q; want %v and the document", err, fileContent(src), ErrPlaced)
	}
}

// A program that has mapped a file into memory can change it without changing its times,
// so nothing shows a change behind the read position. It must not be lost.
func TestMoveRefKeepsMappedChanges(t *testing.T) {
	for _, step := range []string{"opened both", "read", "claiming", "claimed", "placing"} {
		t.Run(step, func(t *testing.T) {
			withoutLeases(t)
			doc, dir, archive := filepath.Join(t.TempDir(), "scan.pdf"), t.TempDir(), t.TempDir()
			writeFile(t, doc, "document")
			in, err := Open(doc)
			if err != nil {
				t.Fatal(err)
			}
			path, ref, err := Copy(in, filepath.Join(dir, "scan.pdf"))
			_ = in.Close()
			if err != nil {
				t.Fatal(err)
			}
			data := mapFile(t, path)
			defer func() { _ = syscall.Munmap(data) }()
			data[0] = 'd'
			atStep = func(at string) {
				if at == step {
					atStep = func(string) {}
					copy(data, "DOC")
				}
			}
			t.Cleanup(func() { atStep = func(string) {} })
			_, err = MoveRef(path, ref, filepath.Join(archive, "scan.pdf"))
			if !holds(t, dir, "DOCument") && !holds(t, archive, "DOCument") {
				t.Errorf("MoveRef = %v, and the change is lost", err)
			}
		})
	}
}

// A new document that takes the name of an archived one right before it is claimed must be
// back at that name afterwards, also if only Paperless-ngx may read it.
func TestMoveRefPutsUnreadableFileBack(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read every file")
	}
	doc, dir, archive := filepath.Join(t.TempDir(), "scan.pdf"), t.TempDir(), t.TempDir()
	writeFile(t, doc, "document")
	in, err := Open(doc)
	if err != nil {
		t.Fatal(err)
	}
	path, ref, err := Copy(in, filepath.Join(dir, "scan.pdf"))
	_ = in.Close()
	if err != nil {
		t.Fatal(err)
	}
	atStep = func(at string) {
		if at == "claiming" {
			other := filepath.Join(t.TempDir(), "other.pdf")
			writeFile(t, other, "another file")
			if err := errors.Join(os.Chmod(other, 0), os.Rename(other, path)); err != nil {
				t.Error(err)
			}
		}
	}
	t.Cleanup(func() { atStep = func(string) {} })
	_, err = MoveRef(path, ref, filepath.Join(archive, "scan.pdf"))
	if !errors.Is(err, ErrMoved) || !fileExists(path) || len(dirNames(t, dir)) != 1 || len(dirNames(t, archive)) != 0 {
		t.Errorf("MoveRef = %v, files = %v, archive = %v; want %v and only the new file", err, dirNames(t, dir), dirNames(t, archive), ErrMoved)
	}
}

// A scanner can replace an archived document right before it is claimed, and go on writing
// to the new one at any time after that. The new one must be complete and at its name.
func TestMoveRefPutsGrowingFileBack(t *testing.T) {
	for name, renameFile := range renames {
		arrival := "claiming"
		if name == "renameChecked" {
			arrival = "renaming" // the last step before the rename
		}
		if name == "newIdentity" {
			continue // the scanner would write to a file without a name
		}
		// It returns the steps from the claim on.
		run := func(t *testing.T, writeAt int) (steps []string) {
			withoutLeases(t)
			useRename(t, renameFile, false)
			doc, dir, archive := filepath.Join(t.TempDir(), "scan.pdf"), t.TempDir(), t.TempDir()
			writeFile(t, doc, "document")
			in, err := Open(doc)
			if err != nil {
				t.Fatal(err)
			}
			path, ref, err := Copy(in, filepath.Join(dir, "scan.pdf"))
			_ = in.Close()
			if err != nil {
				t.Fatal(err)
			}
			var scanner *os.File
			atStep = func(at string) {
				if at == arrival && scanner == nil {
					other := filepath.Join(t.TempDir(), "other.pdf")
					writeFile(t, other, "")
					scanner, err = os.OpenFile(other, os.O_WRONLY, 0)
					if err := errors.Join(err, os.Rename(other, path)); err != nil {
						t.Fatal(err)
					}
				}
				if scanner == nil {
					return
				}
				if steps = append(steps, at); len(steps) > writeAt {
					if _, err := scanner.WriteString("page "); err != nil {
						t.Error(err)
					}
				}
			}
			_, err = MoveRef(path, ref, filepath.Join(archive, "scan.pdf"))
			atStep = func(string) {}
			if scanner == nil {
				t.Fatalf("MoveRef = %v without a claim", err)
			}
			_ = scanner.Close()
			want := strings.Repeat("page ", max(0, len(steps)-writeAt))
			if !errors.Is(err, ErrMoved) || fileContent(path) != want || len(dirNames(t, dir)) != 1 || len(dirNames(t, archive)) != 0 {
				t.Errorf("MoveRef = %v, files = %v, new file = %q, archive = %v; want %v and %q", err, dirNames(t, dir), fileContent(path), dirNames(t, archive), ErrMoved, want)
			}
			return steps
		}
		for n, step := range run(t, 100) {
			t.Run(fmt.Sprintf("%s/%d %s", name, n, step), func(t *testing.T) { run(t, n) })
		}
	}
}

// A program that starts to write to the copy, when it is hidden or right after, waits
// until the move is done. What it writes then is a change to a sorted file.
func TestMoveKeepsWritersFromTheCopy(t *testing.T) {
	for _, name := range []string{"copied", "placing", "placed", "claimed", "compared", "claimed with new identity", "compared with new identity"} {
		t.Run(name, func(t *testing.T) {
			step, newIdentity := strings.CutSuffix(name, " with new identity")
			if newIdentity { // the copy is opened again
				useRename(t, renameWithNewIdentity, false)
			}
			src, sorted := filepath.Join(t.TempDir(), "scan.pdf"), t.TempDir()
			writeFile(t, src, "document")
			in, err := Open(src)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = in.Close() }()
			requireLease(t, in)

			written := make(chan error, 1)
			atStep = func(at string) {
				if at != step {
					return
				}
				atStep = func(string) {}
				names := dirNames(t, sorted)
				if len(names) != 1 {
					t.Fatalf("destination directory = %v, want the copy", names)
				}
				file, err := os.Open(filepath.Join(sorted, names[0]))
				if err != nil {
					t.Fatal(err)
				}
				go func() {
					// This path works whatever the name of the file is.
					written <- os.WriteFile(fmt.Sprintf("/proc/self/fd/%d", file.Fd()), nil, 0)
					_ = file.Close()
				}()
				time.Sleep(50 * time.Millisecond)
				if got := readFile(t, filepath.Join(sorted, names[0])); got != "document" {
					t.Errorf("content of the copy during the move = %q", got)
				}
			}
			t.Cleanup(func() { atStep = func(string) {} })
			_, moved, err := moveCopyTo(t, in, filepath.Join(sorted, "scan.pdf"))
			if err == nil {
				_ = moved.Close()
			} else if !errors.Is(err, ErrChanged) && !errors.Is(err, ErrPlaced) {
				t.Error(err)
			}
			if err := <-written; err != nil {
				t.Error(err)
			}
			if step == "copied" && (!errors.Is(err, ErrChanged) || len(dirNames(t, sorted)) != 0) {
				t.Errorf("move = %v, destination directory = %v; want %v and no file", err, dirNames(t, sorted), ErrChanged)
			}
			// The original is only removed after the copy was complete under its name.
			if step != "claimed" && step != "compared" && fileContent(src) != "document" {
				t.Errorf("original = %q, want the document", fileContent(src))
			}
		})
	}
}

// A lease must not outlast the move: the organizer keeps the file open during the
// ingestion.
func TestMoveCopyReleasesTheOriginal(t *testing.T) {
	src := filepath.Join(t.TempDir(), "scan.pdf")
	writeFile(t, src, "document")
	in, err := Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close() }()
	requireLease(t, in)
	if _, _, err := moveCopyTo(t, in, filepath.Join(t.TempDir(), strings.Repeat("x", 300)+".pdf")); err == nil {
		t.Fatal("moveCopy should fail for a name that is too long")
	}
	writer, err := os.OpenFile(src, os.O_WRONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		t.Fatalf("opening the file for writing after the move: %v", err)
	}
	_ = writer.Close()
}

// mapFile returns a writable shared mapping of the file at path, which is closed.
func mapFile(t *testing.T, path string) []byte {
	t.Helper()
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		t.Fatal(err)
	}
	data, err := syscall.Mmap(int(file.Fd()), 0, int(info.Size()), syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
	if err != nil {
		t.Skipf("no shared mapping: %v", err)
	}
	return data
}

func platformWriters() []writer {
	return []writer{{"has it mapped", true, func(t *testing.T, path string) func() error {
		data := mapFile(t, path)
		t.Cleanup(func() { _ = syscall.Munmap(data) })
		// The first write to a page can change file times, later ones may not.
		copy(data, oldContent)
		return func() error {
			copy(data, newContent)
			return nil
		}
	}}}
}

// A write to a mapped page may change no file time. Even without a lease, a mix of
// two versions must not be sorted.
func TestMoveCopyDiscardsMixedCopies(t *testing.T) {
	skipOnOverlay(t)
	useLeases = false
	t.Cleanup(func() { useLeases, atStep = true, func(string) {} })
	const size = 64 << 20
	raced := 0
	for range 20 {
		src, sorted := filepath.Join(t.TempDir(), "scan.pdf"), t.TempDir()
		writeFile(t, src, string(make([]byte, size)))
		in, err := Open(src)
		if err != nil {
			t.Fatal(err)
		}
		data := mapFile(t, src)
		data[0], data[size-1] = 1, 1 // dirty both pages
		copied := make(chan struct{})
		atStep = func(at string) {
			if at == "copied" {
				close(copied)
			}
		}
		inTime := make(chan bool, 1)
		done := make(chan struct{})
		go func() {
			for { // until the first part has been copied
				select {
				case <-done:
					inTime <- false
					return
				default:
				}
				if entries, _ := os.ReadDir(sorted); len(entries) > 0 {
					if info, err := entries[0].Info(); err == nil && info.Size() > 0 {
						break
					}
				}
			}
			data[0] = 2
			data[size-1] = 2
			select {
			case <-copied:
				inTime <- false
			default:
				inTime <- true
			}
		}()
		path, moved, err := moveCopyTo(t, in, filepath.Join(sorted, "scan.pdf"))
		close(done)
		if <-inTime {
			raced++
		}
		if err == nil {
			got := readFile(t, path)
			if got[0] != got[size-1] {
				t.Errorf("a mix of versions %d and %d was sorted", got[0], got[size-1])
			}
			_ = moved.Close()
		} else if !errors.Is(err, ErrChanged) && !errors.Is(err, ErrPlaced) {
			t.Fatal(err)
		}
		_ = in.Close()
		_ = syscall.Munmap(data)
		_ = os.RemoveAll(filepath.Dir(src))
		_ = os.RemoveAll(sorted)
		if raced == 3 {
			return
		}
	}
	t.Skipf("only %d copies were changed in time", raced)
}

// A lease on OverlayFS misses a mapping whose file was closed.
func TestMoveRefusesOverlay(t *testing.T) {
	src := filepath.Join(t.TempDir(), "scan.pdf")
	writeFile(t, src, "document")
	in, err := Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close() }()
	if fsType, err := fileSystem(in); err != nil || fsType != unix.OVERLAYFS_SUPER_MAGIC {
		t.Skipf("not on OverlayFS: %v", err)
	}
	sorted := t.TempDir()
	_, _, err = moveCopyTo(t, in, filepath.Join(sorted, "scan.pdf"))
	if err == nil || !strings.Contains(err.Error(), "OverlayFS") {
		t.Errorf("moveCopy = %v, want a refusal", err)
	}
	if names := dirNames(t, sorted); len(names) != 0 || fileContent(src) != "document" {
		t.Errorf("sorted directory = %v, source = %q; want nothing moved", names, fileContent(src))
	}
}

// A file must stay if it could be on OverlayFS.
func TestMoveNeedsTheFileSystem(t *testing.T) {
	calls := 0
	fstatfs = func(int, *unix.Statfs_t) error {
		if calls++; calls == 1 {
			return unix.EINTR
		}
		return unix.EPERM
	}
	t.Cleanup(func() { fstatfs = unix.Fstatfs })
	src, sorted := filepath.Join(t.TempDir(), "scan.pdf"), t.TempDir()
	writeFile(t, src, "document")
	in, err := Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close() }()
	if _, _, err := moveCopyTo(t, in, filepath.Join(sorted, "scan.pdf")); !errors.Is(err, unix.EPERM) || calls != 2 {
		t.Errorf("moveCopy = %v after %d calls, want %v after 2", err, calls, unix.EPERM)
	}
	if names := dirNames(t, sorted); len(names) != 0 || fileContent(src) != "document" {
		t.Errorf("sorted directory = %v, source = %q; want nothing moved", names, fileContent(src))
	}
}

func skipOnOverlay(t *testing.T) {
	t.Helper()
	dir, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dir.Close() }()
	if fsType, err := fileSystem(dir); err == nil && fsType == unix.OVERLAYFS_SUPER_MAGIC {
		t.Skip("files are not moved off OverlayFS; see TestMoveRefusesOverlay")
	}
}

// requireLease skips the test where the file system has no leases.
func requireLease(t *testing.T, file *os.File) {
	t.Helper()
	skipOnOverlay(t)
	block, err := blockWriters(file)
	if err != nil {
		t.Fatal(err)
	}
	if block.file == nil {
		t.Skip("leases unavailable")
	}
	block.release()
}

// skipOnTmpfs skips a test on tmpfs, which never writes pages out, so that only the first
// change to a mapped page sets the file times.
func skipOnTmpfs(t *testing.T, dir string) {
	t.Helper()
	var stat syscall.Statfs_t
	if err := syscall.Statfs(dir, &stat); err != nil {
		t.Fatal(err)
	}
	if stat.Type == 0x01021994 { // TMPFS_MAGIC
		t.Skip("tmpfs does not show this")
	}
}

// A process that was being started when the copy was closed for writing has it open for a
// moment too. That is no other program that changes it.
func TestCopyWaitsForStartingProcess(t *testing.T) {
	src, dir := filepath.Join(t.TempDir(), "scan.pdf"), t.TempDir()
	writeFile(t, src, "document")
	in, err := Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close() }()
	requireLease(t, in)
	atStep = func(at string) {
		if at != "written" {
			return
		}
		held, err := os.OpenFile(filepath.Join(dir, dirNames(t, dir)[0]), os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		time.AfterFunc(10*time.Millisecond, func() { _ = held.Close() })
	}
	t.Cleanup(func() { atStep = func(string) {} })
	if path, _, err := Copy(in, filepath.Join(dir, "scan.pdf")); err != nil || readFile(t, path) != "document" {
		t.Errorf("Copy = %q, %v; want the document", path, err)
	}
}
