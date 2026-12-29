package fileops

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Without an exclusive rename, the name is taken before the rename, and Paperless-ngx
// must only see the document arrive.
func TestRenameCheckedTakesTheName(t *testing.T) {
	t.Cleanup(func() { atStep = func(string) {} })
	from, to := t.TempDir(), t.TempDir()
	src, dst := filepath.Join(from, "scan.pdf"), filepath.Join(to, "scan.pdf")
	writeFile(t, src, "document")

	fd, err := syscall.InotifyInit1(syscall.IN_NONBLOCK | syscall.IN_CLOEXEC)
	if err != nil {
		t.Skipf("inotify unavailable: %v", err)
	}
	defer func() { _ = syscall.Close(fd) }()
	if _, err := syscall.InotifyAddWatch(fd, to, syscall.IN_CLOSE_WRITE|syscall.IN_MOVED_TO|syscall.IN_MODIFY); err != nil {
		t.Fatal(err)
	}
	reached := false
	atStep = func(at string) {
		if at != "renaming" {
			return
		}
		reached = true
		file, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
		if !errors.Is(err, fs.ErrExist) {
			_ = file.Close()
			t.Errorf("another program can create the file right before the rename: %v", err)
		}
	}
	if err := renameChecked(entryAt(t, src), entryAt(t, dst)); err != nil || !reached {
		t.Fatalf("renameChecked = %v, reached = %v", err, reached)
	}
	if readFile(t, dst) != "document" || fileExists(src) {
		t.Error("the document was not moved")
	}

	buf := make([]byte, 64*1024)
	n, err := syscall.Read(fd, buf)
	if err != nil {
		t.Fatalf("reading inotify events: %v", err)
	}
	var masks []uint32
	for offset := 0; offset+syscall.SizeofInotifyEvent <= n; {
		event := (*syscall.InotifyEvent)(unsafe.Pointer(&buf[offset]))
		name := buf[offset+syscall.SizeofInotifyEvent:][:event.Len]
		if string(bytes.TrimRight(name, "\x00")) == "scan.pdf" {
			masks = append(masks, event.Mask)
		}
		offset += syscall.SizeofInotifyEvent + int(event.Len)
	}
	if len(masks) != 1 || masks[0] != syscall.IN_MOVED_TO {
		t.Errorf("events = %x, want only IN_MOVED_TO", masks)
	}
}

// A failed rename leaves neither the empty file, nor removes one that is not empty.
func TestRenameCheckedCleansUp(t *testing.T) {
	for _, content := range []string{"", "from another program"} {
		t.Run(content, func(t *testing.T) {
			t.Cleanup(func() { atStep = func(string) {} })
			src, dir := filepath.Join(t.TempDir(), "scan.pdf"), t.TempDir()
			writeFile(t, src, "document")
			dst := filepath.Join(dir, "scan.pdf")
			atStep = func(at string) {
				if at == "renaming" {
					err := os.Remove(src)
					if content != "" {
						err = errors.Join(err, os.WriteFile(dst, []byte(content), 0644))
					}
					if err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := renameChecked(entryAt(t, src), entryAt(t, dst)); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("renameChecked = %v, want %v", err, fs.ErrNotExist)
			}
			if got := strings.Join(dirNames(t, dir), " "); (got != "") != (content != "") || fileContent(dst) != content {
				t.Errorf("files = %q with %q, want %q", got, fileContent(dst), content)
			}
		})
	}
}

// The SMB client accepts the flag for an exclusive rename, but does not pass it on.
func TestRenameTakesTheNameOnSMB(t *testing.T) {
	t.Cleanup(func() { fstatfs, atStep = unix.Fstatfs, func(string) {} })
	for _, failure := range []error{nil, unix.EIO} { // it could be SMB if that is unknown
		src, dst := filepath.Join(t.TempDir(), "scan.pdf"), filepath.Join(t.TempDir(), "scan.pdf")
		writeFile(t, src, "document")
		from, to := entryAt(t, src), entryAt(t, dst)
		fstatfs = func(_ int, stat *unix.Statfs_t) error {
			if failure == nil {
				stat.Type = unix.SMB2_SUPER_MAGIC
			}
			return failure
		}
		taken := false
		atStep = func(at string) { taken = taken || at == "renaming" && fileExists(dst) }
		if err := renameNew(from, to); err != nil || !taken || readFile(t, dst) != "document" {
			t.Errorf("renameNew = %v, name taken first = %v, want the document there", err, taken)
		}
	}
}

// A file that has to be copied anyway must not leave a trace at its destination before.
func TestRenameCheckedToOtherFileSystem(t *testing.T) {
	src := filepath.Join(t.TempDir(), "scan.pdf")
	writeFile(t, src, "document")
	dir, err := os.MkdirTemp("/dev/shm", "paperflow-test-*")
	if err != nil {
		t.Skipf("no second file system: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	from, to := entryAt(t, src), entryAt(t, filepath.Join(dir, "scan.pdf"))
	if onSameVolume(from.dir, to.dir) {
		t.Skip("no second file system")
	}
	atStep = func(at string) { t.Errorf("a rename was tried: %q", at) }
	t.Cleanup(func() { atStep = func(string) {} })
	if err := renameChecked(from, to); !crossDevice(err) || len(dirNames(t, dir)) != 0 {
		t.Errorf("renameChecked = %v, files = %v; want %v and none", err, dirNames(t, dir), syscall.EXDEV)
	}
}

// If the rename over the empty file is refused, for whatever reason, there must be no other
// attempt without it: another file could arrive in between. The error must not mean that
// the name is taken, or each other name would be tried too.
func TestRenameCheckedTriesOnce(t *testing.T) {
	t.Cleanup(func() { renameAt = unix.Renameat })
	for _, refusal := range []error{unix.EPERM, unix.EEXIST, unix.EIO} {
		src, dir := filepath.Join(t.TempDir(), "scan.pdf"), t.TempDir()
		writeFile(t, src, "document")
		calls := 0
		renameAt = func(int, string, int, string) error {
			calls++
			return refusal
		}
		err := renameChecked(entryAt(t, src), entryAt(t, filepath.Join(dir, "scan.pdf")))
		if err == nil || errors.Is(err, fs.ErrExist) || calls != 1 || !fileExists(src) || len(dirNames(t, dir)) != 0 {
			t.Errorf("%v: renameChecked = %v after %d renames, files = %v; want an error, one rename and only the original", refusal, err, calls, dirNames(t, dir))
		}
	}
}

// A directory that took the place of a file must be put back, and cannot replace one.
func TestRenameCheckedMovesDirectory(t *testing.T) {
	src, dst := filepath.Join(t.TempDir(), "claimed"), filepath.Join(t.TempDir(), "scan.pdf")
	if err := os.Mkdir(src, 0755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, dst, "document")
	if err := renameChecked(entryAt(t, src), entryAt(t, dst)); !errors.Is(err, fs.ErrExist) {
		t.Errorf("over a file: %v, want %v", err, fs.ErrExist)
	}
	if err := errors.Join(os.Remove(dst), renameChecked(entryAt(t, src), entryAt(t, dst))); err != nil || fileExists(src) {
		t.Errorf("to a free name: %v", err)
	}
}

// Without a lease, a change that could not be written to disk may go unnoticed.
func TestMoveCopyNeedsFlush(t *testing.T) {
	skipOnOverlay(t)
	withoutLeases(t)
	t.Cleanup(func() { syncFile = (*os.File).Sync })
	for _, tt := range []struct {
		err    error
		failAt int // 0 for each time
		copied bool
		gone   bool // the original
	}{
		{unix.EIO, 0, false, false}, // no copy, so another attempt does not add one more
		{unix.EIO, 2, true, false},
		{unix.EIO, 3, true, false},
		{unix.EINVAL, 0, true, true}, // not supported there
		{unix.ENOTSUP, 0, true, true},
	} {
		src, dir := filepath.Join(t.TempDir(), "scan.pdf"), t.TempDir()
		writeFile(t, src, "document")
		in, err := Open(src)
		if err != nil {
			t.Fatal(err)
		}
		calls := 0
		syncFile = func(*os.File) error {
			if calls++; tt.failAt == 0 || calls == tt.failAt {
				return tt.err
			}
			return nil
		}
		_, moved, err := moveCopyTo(t, in, filepath.Join(dir, "scan.pdf"))
		if err == nil {
			_ = moved.Close()
		}
		_ = in.Close()
		if (err == nil) != tt.copied || (len(dirNames(t, dir)) == 1) != tt.copied || (fileContent(src) != "document") != tt.gone {
			t.Errorf("%v at %d: move = %v, copies = %v, original = %q", tt.err, tt.failAt, err, dirNames(t, dir), fileContent(src))
		}
	}
}
