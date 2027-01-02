package fileops

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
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
	if err := renameChecked(entryAt(t, src), entryAt(t, dst), noLastCheck); err != nil || !reached {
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
			want := fs.ErrNotExist
			if content != "" {
				want = fs.ErrExist // the name belongs to the other program
			}
			if err := renameChecked(entryAt(t, src), entryAt(t, dst), noLastCheck); !errors.Is(err, want) {
				t.Errorf("renameChecked = %v, want %v", err, want)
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
		if err := renameNew(from, to, noLastCheck); err != nil || !taken || readFile(t, dst) != "document" {
			t.Errorf("renameNew = %v, name taken first = %v, want the document there", err, taken)
		}
	}
}

// The empty file only keeps the name as long as it is there: another program can move it
// away, and a third one then creates its own file.
func TestRenameCheckedLosesTheName(t *testing.T) {
	var made time.Time // the time of the first empty file
	for _, tt := range []struct {
		name  string
		then  func(dst string) error
		other string // content of the file at the name after that
		quirk bool   // the file system changes the time
		lost  bool
	}{
		{"moved away", func(string) error { return nil }, "", false, true},
		{"another document", func(dst string) error { return os.WriteFile(dst, []byte("other"), 0644) }, "other", false, true},
		{"another empty file", func(dst string) error { return os.WriteFile(dst, nil, 0644) }, "", false, true},
		{"written to", nil, "other", false, true},
		{"another time", nil, "", true, false},
		{"another empty file with the same time", func(dst string) error {
			return errors.Join(os.WriteFile(dst, nil, 0644), os.Chtimes(dst, time.Time{}, made))
		}, "", false, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			src, dir := filepath.Join(t.TempDir(), "scan.pdf"), t.TempDir()
			dst, away := filepath.Join(dir, "scan.pdf"), filepath.Join(t.TempDir(), "queued.pdf")
			writeFile(t, src, "document")
			last := func() error {
				made = statPath(t, dst).ModTime()
				if tt.quirk {
					return os.Chtimes(dst, time.Time{}, made.Truncate(time.Second).Add(-time.Second))
				}
				if tt.then == nil && tt.other != "" {
					return os.WriteFile(dst, []byte(tt.other), 0600)
				}
				if tt.then == nil {
					return nil
				}
				if err := os.Rename(dst, away); err != nil {
					return err
				}
				time.Sleep(20 * time.Millisecond) // for file systems with coarse times
				return tt.then(dst)
			}
			err := renameChecked(entryAt(t, src), entryAt(t, dst), lastCheck{files: last})
			if errors.Is(err, fs.ErrExist) != tt.lost || (err != nil) != tt.lost || fileExists(src) != tt.lost {
				t.Errorf("renameChecked = %v, original there: %v; want the name lost: %v", err, fileExists(src), tt.lost)
			}
			if tt.lost && fileContent(dst) != tt.other {
				t.Errorf("the other file has %q, want %q", fileContent(dst), tt.other)
			}
		})
	}
}

// The document then gets another name, and is not left at a hidden one.
func TestPlaceFileAfterLosingTheName(t *testing.T) {
	t.Cleanup(func() { rename = renameNew })
	rename = renameChecked
	src, dir := filepath.Join(t.TempDir(), "scan.pdf"), t.TempDir()
	dst := filepath.Join(dir, "scan.pdf")
	writeFile(t, src, "document")
	calls := 0
	placed, err := placeFile(entryAt(t, src), entryAt(t, dst), lastCheck{files: func() error {
		if calls++; calls != 2 { // the second is the first one after a name was taken
			return nil
		}
		return errors.Join(os.Remove(dst), os.WriteFile(dst, []byte("other"), 0644))
	}})
	if err != nil || readFile(t, dst) != "other" || placed.name == "scan.pdf" || readFile(t, placed.path()) != "document" {
		t.Errorf("placeFile = %v, %v, other file = %q; want both files", placed.name, err, fileContent(dst))
	}
}

// A program that takes each empty file must not get a thousand of them.
func TestPlaceFileEndsWhenNamesAreLost(t *testing.T) {
	t.Cleanup(func() { rename = renameNew })
	rename = renameChecked
	src, dir := filepath.Join(t.TempDir(), "scan.pdf"), t.TempDir()
	writeFile(t, src, "document")
	lost := 0
	_, err := placeFile(entryAt(t, src), entryAt(t, filepath.Join(dir, "scan.pdf")), lastCheck{files: func() error {
		for _, name := range dirNames(t, dir) {
			lost++
			if err := os.Remove(filepath.Join(dir, name)); err != nil {
				return err
			}
		}
		return nil
	}})
	if !errors.Is(err, ErrInUse) || lost != maxLost || !fileExists(src) {
		t.Errorf("placeFile = %v after %d names, want %v after %d", err, lost, ErrInUse, maxLost)
	}
}

// What can take long comes first, then a quick look at each file, also at the empty one. An event
// can arrive during any of that, so the events are checked after it, and nothing but the rename
// comes after that.
func TestRenameChecksEventsLast(t *testing.T) {
	t.Cleanup(func() { renameAt = unix.Renameat })
	for _, lost := range []bool{false, true} {
		src, dst := filepath.Join(t.TempDir(), "scan.pdf"), filepath.Join(t.TempDir(), "scan.pdf")
		writeFile(t, src, "document")
		var steps []string
		renameAt = func(a int, from string, b int, to string) error {
			steps = append(steps, "rename")
			return unix.Renameat(a, from, b, to)
		}
		check := func(of string) lastCheck {
			step := func(name string) func() error {
				return func() error {
					steps = append(steps, name+of)
					return nil
				}
			}
			return lastCheck{step("long"), step("files"), step("events")}
		}
		err := renameChecked(entryAt(t, src), entryAt(t, dst), check("1").and(check("2")).and(lastCheck{files: func() error {
			if lost {
				return os.Remove(dst)
			}
			return nil
		}}))
		want := "long1 long2 files1 files2 events1 events2 rename"
		if lost {
			want = "long1 long2 files1 files2" // the look at the empty file comes before the events
		}
		if got := strings.Join(steps, " "); got != want || (err != nil) != lost {
			t.Errorf("name lost = %v: steps = %q, %v; want %q", lost, got, err, want)
		}
	}
}

// Another program changes the copy at any step, also while it is written out or during the last
// looks at the original, and on file systems without distinct identities. The original must
// stay. Up to the last check, what the other program leaves must not get the name of the document
// either. Only a write through a memory mapping can go unnoticed there, if the file system does
// not show it and it comes after the copy was read in the last check.
func TestChangedCopyIsNeverUsed(t *testing.T) {
	skipOnOverlay(t)
	withoutLeases(t)
	t.Cleanup(func() { sameIdentity = os.SameFile })
	var mapped map[string][]byte
	replace := func(content string, late time.Duration) func(t *testing.T, path string) {
		return func(t *testing.T, path string) {
			info, err := os.Lstat(path)
			if err != nil {
				t.Fatal(err)
			}
			other := filepath.Join(t.TempDir(), "other")
			writeFile(t, other, content)
			if err := errors.Join(os.Chtimes(other, time.Time{}, info.ModTime().Add(late)), os.Rename(other, path)); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, change := range []struct {
		name string
		act  func(t *testing.T, path string)
	}{
		{"other size", replace("other", 0)},
		{"other time", replace("DOCUMENT", time.Hour)},
		{"rewritten", func(t *testing.T, path string) {
			if err := rewrite(path); err != nil {
				t.Fatal(err)
			}
		}},
		{"unreadable", func(t *testing.T, path string) {
			replace("DOCUMENT", time.Hour)(t, path)
			if err := os.Chmod(path, 0); err != nil {
				t.Fatal(err)
			}
		}},
		{"mapped", func(_ *testing.T, path string) {
			for _, data := range mapped {
				copy(data, "DOC")
			}
		}},
	} {
		for _, identities := range []bool{true, false} {
			for _, action := range []string{"Copy", "MoveOpen", "MoveFile"} {
				t.Run(fmt.Sprintf("%s/%s/identities=%v", change.name, action, identities), func(t *testing.T) {
					shown := change.name != "mapped" || showsMappedWrites(t)
					sameIdentity = os.SameFile
					if !identities {
						sameIdentity = func(_, _ fs.FileInfo) bool { return true }
					}
					useRename(t, renameChecked, true)
					inner := rename
					seen := map[string]bool{}
					for step := 0; ; step++ {
						src, sorted := filepath.Join(t.TempDir(), "scan.pdf"), t.TempDir()
						dst := filepath.Join(sorted, "scan.pdf")
						writeFile(t, src, "document")
						root, err := StatDir(filepath.Dir(src))
						if err != nil {
							t.Fatal(err)
						}
						mapped = map[string][]byte{}
						// Until the original is about to be taken, which is after the last look at the copy.
						checked, published, over, taken, unseen, readPlaced, late, n, at := false, false, false, false, false, false, false, 0, ""
						atStep = func(name string) {
							over = over || name == "claiming"
							readPlaced = readPlaced || checked && name == "read"
							taken = taken || name == "renaming"
							var path string
							for _, file := range dirNames(t, sorted) {
								file = filepath.Join(sorted, file)
								if info, err := os.Lstat(file); err == nil && info.Size() > 0 {
									path = file
								}
							}
							if over || path == "" {
								return
							}
							if len(mapped) == 0 && change.name == "mapped" {
								data := mapFile(t, path)
								t.Cleanup(func() { _ = syscall.Munmap(data) })
								data[0] = 'd' // the first write can change the times
								mapped[path] = data
							}
							if n++; n-1 == step {
								at, published, late = name, checked, readPlaced
								unseen = !shown && taken && (name == "read" || name == "verified" || name == "listed" || name == "looking" || name == "described")
								seen[name] = true
								if change.name == "mapped" || change.name == "rewritten" {
									time.Sleep(20 * time.Millisecond) // for file systems with coarse times
								}
								change.act(t, path)
							}
						}
						rename = func(src, dst entry, last lastCheck) error {
							if strings.HasPrefix(dst.name, hiddenPrefix) {
								return inner(src, dst, last)
							}
							return inner(src, dst, last.and(lastCheck{events: func() error { checked = true; return nil }}))
						}
						if action == "Copy" {
							_, err = copyPath(src, dst)
						} else {
							err = moves[action](src, dst, root)
						}
						atStep = func(string) {}
						if at == "" {
							if err != nil {
								t.Errorf("without a change after %d steps: %v", step, err)
							}
							break
						}
						// After the placed copy was read, it is an edit of a sorted file.
						if (err == nil || fileContent(src) != "document") && !late {
							t.Errorf("changed at step %d (%s): %v, original = %q", step, at, err, fileContent(src))
						}
						// After another error, the watcher would not try again.
						if identities && !published && !unseen && !errors.Is(err, ErrChanged) {
							t.Errorf("changed at step %d (%s): %v, want %v", step, at, err, ErrChanged)
						}
						if fileExists(dst) && !published && !unseen {
							t.Errorf("changed at step %d (%s), and published: %v", step, at, err)
						}
					}
					for _, name := range []string{"flushing", "read", "verified", "described", "placing", "renaming", "placed"} {
						if !seen[name] {
							t.Errorf("never changed at %q: %v", name, seen)
						}
					}
					if action != "Copy" && (!seen["listed"] || !seen["looking"]) {
						t.Errorf("not changed during the last looks at the original: %v", seen)
					}
				})
			}
		}
	}
}

// On FAT, for example, only the directory shows that a file got another name that differs in case.
// So it is listed after everything else that can take long, also after the copy was read again.
func TestNameIsCheckedAfterReading(t *testing.T) {
	skipOnOverlay(t)
	withoutLeases(t)
	for _, action := range []string{"MoveOpen", "MoveFile"} {
		useRename(t, renameChecked, true)
		inner := rename
		src := filepath.Join(t.TempDir(), "scan.pdf")
		writeFile(t, src, "document")
		root, err := StatDir(filepath.Dir(src))
		if err != nil {
			t.Fatal(err)
		}
		var steps []string
		atStep = func(at string) { steps = append(steps, at) }
		var before []string
		rename = func(src, dst entry, last lastCheck) error {
			if strings.HasPrefix(dst.name, hiddenPrefix) {
				return inner(src, dst, last)
			}
			steps = nil
			return inner(src, dst, last.and(lastCheck{events: func() error { before = steps; return nil }}))
		}
		if err := moves[action](src, filepath.Join(t.TempDir(), "scan.pdf"), root); err != nil {
			t.Fatal(err)
		}
		if read, listed := slices.Index(before, "verified"), slices.Index(before, "listed"); read < 0 || listed < read {
			t.Errorf("%s: steps of the last check = %q, want the listing after the reading", action, before)
		}
	}
}

// showsMappedWrites reports whether a write through a memory mapping, after the earlier ones
// were written out, sets the times of the file. It does not on tmpfs, for example.
func showsMappedWrites(t *testing.T) bool {
	path := filepath.Join(t.TempDir(), "file")
	writeFile(t, path, "document")
	data := mapFile(t, path)
	defer func() { _ = syscall.Munmap(data) }()
	data[0] = 'd'
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	if err := file.Sync(); err != nil {
		t.Fatal(err)
	}
	before, err := Describe(path)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	data[0] = 'D'
	after, err := Describe(path)
	if err != nil {
		t.Fatal(err)
	}
	return !unchanged(after, before)
}

// Whatever is renamed, the file is looked at once more after the name at the destination has
// been taken, which can take long on a share. Another program replaces it here in between.
func TestRenameChecksSourceLast(t *testing.T) {
	skipOnOverlay(t)
	document := func(t *testing.T) string {
		path := filepath.Join(t.TempDir(), "scan.pdf")
		writeFile(t, path, "document")
		return path
	}
	move := func(name string) func(t *testing.T, dst string) error {
		return func(t *testing.T, dst string) error {
			src := document(t)
			root, err := StatDir(filepath.Dir(src))
			if err != nil {
				t.Fatal(err)
			}
			return moves[name](src, dst, root)
		}
	}
	copyTo := func(t *testing.T, dst string) (string, Ref, error) {
		in, err := Open(document(t))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = in.Close() }()
		return Copy(in, dst)
	}
	armed := true
	for name, act := range map[string]func(t *testing.T, dst string) error{
		"MoveOpen": move("MoveOpen"),
		"MoveFile": move("MoveFile"),
		"Copy": func(t *testing.T, dst string) error {
			_, _, err := copyTo(t, dst)
			return err
		},
		"MoveRef": func(t *testing.T, dst string) error {
			armed = false
			path, ref, err := copyTo(t, filepath.Join(t.TempDir(), "scan.pdf"))
			armed = true
			if err != nil {
				t.Fatal(err)
			}
			_, err = MoveRef(path, ref, dst)
			return err
		},
		"putBack": func(t *testing.T, dst string) error {
			writeFile(t, dst, "document")
			taken, err := claim(entryAt(t, dst))
			if err != nil {
				t.Fatal(err)
			}
			defer taken.close()
			_, err = taken.putBack()
			return err
		},
	} {
		for _, crossDevice := range []bool{false, true} {
			if name == "putBack" && crossDevice {
				continue // stays in its directory
			}
			t.Run(fmt.Sprintf("%s cross-device=%v", name, crossDevice), func(t *testing.T) {
				useRename(t, renameChecked, crossDevice)
				armed = true
				replaced := 0
				inner := rename
				rename = func(src, dst entry, last lastCheck) error {
					if !armed || strings.HasPrefix(dst.name, hiddenPrefix) {
						return inner(src, dst, last) // what gets a hidden name is only looked at then
					}
					atStep = func(at string) {
						if at != "renaming" {
							return
						}
						if _, err := dst.lstat(); err != nil {
							t.Errorf("the name is not taken: %v", err)
						}
						info, err := src.lstat()
						if err != nil {
							t.Fatal(err)
						}
						other := filepath.Join(t.TempDir(), "other")
						writeFile(t, other, "DOCUMENT")
						if err := errors.Join(os.Chtimes(other, time.Time{}, info.ModTime()), os.Rename(other, src.path())); err != nil {
							t.Fatal(err)
						}
						replaced++
					}
					defer func() { atStep = func(string) {} }()
					return inner(src, dst, last)
				}
				dir := t.TempDir()
				err := act(t, filepath.Join(dir, "scan.pdf"))
				if err == nil || replaced == 0 {
					t.Errorf("error = %v, replaced %d times", err, replaced)
				}
				for _, file := range dirNames(t, dir) {
					if !strings.HasPrefix(file, hiddenPrefix) {
						t.Errorf("%s has %q", file, fileContent(filepath.Join(dir, file)))
					}
				}
			})
		}
	}
}

// While a server is gone, nothing shows where the original is. That must not make it a new
// document once the server is back. The directory of the original fails here from each step
// until each later one.
func TestMoveCopyDuringOutage(t *testing.T) {
	skipOnOverlay(t)
	t.Cleanup(func() { atStep = func(string) {} })
	closed := entryAt(t, filepath.Join(t.TempDir(), "gone")).dir
	closed.close()
	stayed, hidden := 0, 0
	for begin := 1; ; begin++ {
		began := false
		for end := begin + 1; ; end++ {
			dir := t.TempDir()
			src := entryAt(t, filepath.Join(dir, "scan.pdf"))
			writeFile(t, src.path(), "document")
			in, err := Open(src.path())
			if err != nil {
				t.Fatal(err)
			}
			to := entryAt(t, filepath.Join(t.TempDir(), "scan.pdf"))
			root, self := src.dir.root, src.dir.self
			restore := func() { src.dir.root, src.dir.self = root, self }
			steps, ended := 0, false
			atStep = func(at string) {
				if steps > 0 || at == "placed" {
					steps++
				}
				switch steps {
				case begin:
					src.dir.root, src.dir.self, began = closed.root, closed.self, true
				case end:
					restore()
					ended = true
				}
			}
			_, moved, left, err := moveCopy(in, statOpen(t, in), nil, src, to, nil, noLastCheck, nil)
			atStep = func(string) {}
			restore()
			if err != nil {
				t.Fatalf("from step %d to %d: %v, want the copy", begin, end, err)
			}
			_, _ = moved.Close(), in.Close()
			for _, name := range dirNames(t, dir) {
				stayed++
				if left == nil || left.Sum != sha256.Sum256([]byte("document")) {
					t.Errorf("from step %d to %d: %s is there, but not returned", begin, end, name)
				} else if left.Path != "" && left.Path != filepath.Join(dir, name) {
					t.Errorf("from step %d to %d: returned as %s, but it is %s", begin, end, left.Path, name)
				} else if name != "scan.pdf" {
					hidden++
				}
			}
			if !ended {
				break
			}
		}
		if !began {
			break
		}
	}
	if stayed == hidden || hidden == 0 {
		t.Errorf("the original stayed %d times, %d of them hidden, want some of both", stayed, hidden)
	}
}

// A server can carry out a rename and then report an error, or fail right after it. The
// original is returned where it is, whichever rename that was.
func TestMoveCopyFindsOriginalAfterFailure(t *testing.T) {
	t.Cleanup(func() { rename, atStep = renameNew, func(string) {} })
	for _, tt := range []struct {
		name    string
		failure error  // of a rename that was carried out
		back    bool   // whether that is the one that gives the original its name back
		another bool   // whether another document has that name by then
		stays   string // start of its name, or "" if that is not known
	}{
		{"no look after claiming", nil, false, false, hiddenPrefix},
		{"server gone after claiming", nil, false, false, ""},
		{"claiming", unix.EIO, false, false, hiddenPrefix},
		{"claiming twice", unix.ENOENT, false, false, hiddenPrefix}, // the request was sent again
		{"putting back", unix.EIO, true, false, "scan.pdf"},
		{"putting back twice", unix.EEXIST, true, false, "scan.pdf"},
		{"putting back to another name", unix.EIO, true, true, ""},
		{"putting back to another name twice", unix.EEXIST, true, true, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			src := entryAt(t, filepath.Join(dir, "scan.pdf"))
			writeFile(t, src.path(), "document")
			in, err := Open(src.path())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = in.Close() }()
			requireLease(t, in)
			gone, root, self := entryAt(t, filepath.Join(t.TempDir(), "gone")).dir, src.dir.root, src.dir.self
			gone.close()
			rename = func(from, to entry, last lastCheck) error {
				if err := renameNew(from, to, last); err != nil || from.dir != src.dir {
					return err
				}
				if claiming := strings.HasPrefix(to.name, hiddenPrefix); claiming == tt.back {
					return nil
				}
				if tt.failure == nil {
					src.dir.self = gone.self // for the look at the file after the rename
					if tt.stays == "" {
						src.dir.root = gone.root // and for any other
					}
				}
				return tt.failure
			}
			atStep = func(at string) {
				if at != "compared" {
					return
				}
				for _, name := range dirNames(t, dir) { // ends the lease, so that the original is put back
					file, err := os.OpenFile(filepath.Join(dir, name), os.O_WRONLY|unix.O_NONBLOCK, 0)
					if err == nil {
						_ = file.Close()
					} else if !errors.Is(err, unix.EWOULDBLOCK) {
						t.Error(err)
					}
				}
				if tt.another {
					writeFile(t, src.path(), "another one")
				}
			}
			_, moved, left, err := moveCopy(in, statOpen(t, in), nil, src, entryAt(t, filepath.Join(t.TempDir(), "scan.pdf")), nil, noLastCheck, nil)
			src.dir.root, src.dir.self = root, self
			if err != nil {
				t.Fatal(err)
			}
			_ = moved.Close()
			if left == nil || left.Sum != sha256.Sum256([]byte("document")) || (left.Path == "") != (tt.stays == "") {
				t.Fatalf("files = %v, returned %v; want the original", dirNames(t, dir), left)
			}
			if left.Path != "" && (!strings.HasPrefix(filepath.Base(left.Path), tt.stays) || fileContent(left.Path) != "document") {
				t.Errorf("files = %v, returned %s", dirNames(t, dir), left.Path)
			}
		})
	}
}

// Whatever another program does once the copy has its name: an original that is still there
// with the content of the copy is returned as such, or each attempt would add a copy. One
// with another content is a new document.
func TestMoveCopyReturnsOriginal(t *testing.T) {
	skipOnOverlay(t)
	t.Cleanup(func() { atStep, syncFile, sameIdentity = func(string) {}, (*os.File).Sync, os.SameFile })
	disturb := map[string]func(path string) error{
		"open for writing": func(path string) error {
			file, err := os.OpenFile(path, os.O_WRONLY|unix.O_NONBLOCK, 0)
			if err == nil {
				err = file.Close()
			}
			if errors.Is(err, unix.EWOULDBLOCK) {
				return nil // the lease is being broken
			}
			return err
		},
		"set time": func(path string) error { return os.Chtimes(path, time.Time{}, time.Now()) },
		"change":   func(path string) error { return os.WriteFile(path, []byte("DOCUMENT"), 0644) },
		"replace": func(path string) error {
			return errors.Join(os.WriteFile(path+".new", []byte("document"), 0644), os.Rename(path+".new", path))
		},
		"disk error": nil,
	}
	for name, act := range disturb {
		for _, leases := range []bool{true, false} {
			if name == "open for writing" && !leases {
				continue // disturbs nothing
			}
			t.Run(name+map[bool]string{true: "", false: " without lease"}[leases], func(t *testing.T) {
				if !leases {
					withoutLeases(t)
				}
				kept := 0
				for step := 0; ; step++ {
					dir := t.TempDir()
					src := filepath.Join(dir, "scan.pdf")
					writeFile(t, src, "document")
					in, err := Open(src)
					if err != nil {
						t.Fatal(err)
					}
					steps, placed, acted := 0, false, false
					syncFile = (*os.File).Sync
					atStep = func(at string) {
						placed = placed || at == "placed"
						if !placed || acted {
							return
						}
						if steps++; steps != step+1 {
							return
						}
						acted = true
						if act == nil {
							syncFile = func(*os.File) error { return unix.EIO }
							return
						}
						for _, file := range dirNames(t, dir) {
							if leases && name == "change" {
								continue // would wait for this test itself
							}
							if err := act(filepath.Join(dir, file)); err != nil {
								t.Errorf("step %q: %v", at, err)
							}
						}
					}
					_, moved, left, err := moveCopy(in, statOpen(t, in), nil, entryAt(t, src), entryAt(t, filepath.Join(t.TempDir(), "scan.pdf")), nil, noLastCheck, nil)
					atStep = func(string) {}
					if err == nil {
						_ = moved.Close()
					}
					_ = in.Close()
					if err == nil && fileExists(src) {
						kept++
						known := left != nil && left.Path == src && left.Sum == sha256.Sum256([]byte("document"))
						if same := fileContent(src) == "document"; same != known {
							t.Errorf("step %d: original has %q, returned = %v", step, fileContent(src), known)
						}
					} else if left != nil && (err != nil || fileContent(left.Path) != "document") {
						t.Errorf("step %d: returned %v after %v, which has %q", step, left.Path, err, fileContent(left.Path))
					} else if err == nil && left == nil && len(dirNames(t, dir)) != 0 {
						for _, hidden := range dirNames(t, dir) {
							if fileContent(filepath.Join(dir, hidden)) == "document" {
								t.Errorf("step %d: %s is there, but not returned", step, hidden)
							}
						}
					}
					if !acted {
						break
					}
				}
				if kept == 0 && (!leases || name != "change" && name != "disk error") {
					t.Error("the original never stayed, so nothing was tested")
				}
			})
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
	if err := renameChecked(from, to, noLastCheck); !crossDevice(err) || len(dirNames(t, dir)) != 0 {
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
		err := renameChecked(entryAt(t, src), entryAt(t, filepath.Join(dir, "scan.pdf")), noLastCheck)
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
	if err := renameChecked(entryAt(t, src), entryAt(t, dst), noLastCheck); !errors.Is(err, fs.ErrExist) {
		t.Errorf("over a file: %v, want %v", err, fs.ErrExist)
	}
	if err := errors.Join(os.Remove(dst), renameChecked(entryAt(t, src), entryAt(t, dst), noLastCheck)); err != nil || fileExists(src) {
		t.Errorf("to a free name: %v", err)
	}
}

// Without a lease, a change that could not be written to disk may go unnoticed. The original
// must also stay if its copy, or the name of that, could not be written.
func TestMoveCopyNeedsFlush(t *testing.T) {
	skipOnOverlay(t)
	withoutLeases(t)
	t.Cleanup(func() { syncFile = (*os.File).Sync })
	for _, tt := range []struct {
		err    error
		of     string // what cannot be written, or "" for everything
		failAt int    // 0 for each time
		copied bool
		want   error // nil if there is another one, or none
		gone   bool  // the original
	}{
		{unix.EIO, "original", 1, false, unix.EIO, false}, // no copy, so another attempt does not add one more
		{unix.EIO, "original", 2, true, nil, false},
		{unix.EIO, "original", 3, true, nil, false},
		{unix.EIO, "copy", 1, false, unix.EIO, false},
		{unix.EIO, "2026", 1, true, ErrPlaced, false},
		{unix.EIO, "bucket", 1, true, ErrPlaced, false},
		{unix.EINVAL, "", 0, true, nil, true}, // not supported there
		{unix.ENOTSUP, "", 0, true, nil, true},
		{unix.ENOTTY, "", 0, true, nil, true},
	} {
		src, dir := filepath.Join(t.TempDir(), "scan.pdf"), filepath.Join(t.TempDir(), "bucket", "2026")
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		writeFile(t, src, "document")
		in, err := Open(src)
		if err != nil {
			t.Fatal(err)
		}
		calls := map[string]int{}
		syncFile = func(file *os.File) error {
			var of string
			if info, err := file.Stat(); err != nil {
				t.Error(err)
			} else if original, err := in.Stat(); err == nil && os.SameFile(info, original) {
				of = "original"
			} else if !info.IsDir() {
				of = "copy"
			} else {
				for _, path := range []string{dir, filepath.Dir(dir)} {
					if want, err := os.Stat(path); err == nil && os.SameFile(info, want) {
						of = filepath.Base(path)
					}
				}
				if fileContent(src) != "document" {
					t.Error("a directory was only written after the original was taken")
				}
			}
			if calls[of]++; tt.of == "" || tt.of == of && calls[of] == tt.failAt {
				return tt.err
			}
			return nil
		}
		_, moved, err := moveCopyTo(t, in, filepath.Join(dir, "scan.pdf"))
		if err == nil {
			_ = moved.Close()
		}
		_ = in.Close()
		if !errors.Is(err, tt.want) || (len(dirNames(t, dir)) == 1) != tt.copied || (fileContent(src) != "document") != tt.gone {
			t.Errorf("%v for %q at %d: move = %v, copies = %v, original = %q", tt.err, tt.of, tt.failAt, err, dirNames(t, dir), fileContent(src))
		}
	}
}

// What must be on the disk is the file that has the name and the directories it is in,
// whatever has taken the place of any of them since.
func TestStoreWritesWhatWasPlaced(t *testing.T) {
	skipOnOverlay(t)
	withoutLeases(t)
	t.Cleanup(func() { syncFile, atStep = (*os.File).Sync, func(string) {} })
	src, tree := filepath.Join(t.TempDir(), "scan.pdf"), t.TempDir()
	bucket, link := filepath.Join(tree, "bucket"), filepath.Join(tree, "link")
	if err := errors.Join(os.MkdirAll(filepath.Join(bucket, "2026", "12"), 0755), os.MkdirAll(filepath.Join(tree, "other", "2026", "12"), 0755), os.Symlink(bucket, link)); err != nil {
		t.Fatal(err)
	}
	writeFile(t, src, "document")
	in, err := Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close() }()
	var synced []os.FileInfo
	placed := false
	syncFile = func(file *os.File) error {
		info, err := file.Stat()
		if placed {
			synced = append(synced, info)
		}
		return err
	}
	dst := filepath.Join(bucket, "2026", "12", "scan.pdf")
	atStep = func(step string) {
		if step != "placed" {
			return
		}
		placed = true
		writeFile(t, dst+".new", "document")
		if err := errors.Join(os.Rename(dst+".new", dst), os.Remove(link), os.Symlink(filepath.Join(tree, "other"), link)); err != nil {
			t.Error(err)
		}
	}
	_, moved, err := moveCopyTo(t, in, filepath.Join(link, "2026", "12", "scan.pdf"))
	if err != nil {
		t.Fatal(err)
	}
	_ = moved.Close()
	for _, path := range []string{dst, filepath.Dir(dst), filepath.Join(bucket, "2026"), bucket, tree} {
		want, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(synced, func(info os.FileInfo) bool { return os.SameFile(info, want) }) {
			t.Errorf("%s was not written to disk", path)
		}
	}
}

// A program can write the hidden copy again before a lease keeps it from doing so.
func TestMoveCopyFlushesOnceWritersAreOut(t *testing.T) {
	src, dir := filepath.Join(t.TempDir(), "scan.pdf"), t.TempDir()
	writeFile(t, src, "document")
	in, err := Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close() }()
	if block, err := blockWriters(in); err != nil || !block.held() {
		t.Skipf("no lease here: %v", err)
	} else {
		block.release()
	}
	t.Cleanup(func() { syncFile, atStep = (*os.File).Sync, func(string) {} })
	placed, flushed := false, false
	atStep = func(step string) { placed = placed || step == "placed" }
	syncFile = func(file *os.File) error {
		if info, err := file.Stat(); err == nil && placed && !info.IsDir() {
			flushed = true
		}
		return nil
	}
	_, moved, err := moveCopyTo(t, in, filepath.Join(dir, "scan.pdf"))
	if err != nil {
		t.Fatal(err)
	}
	_ = moved.Close()
	if !flushed {
		t.Error("the copy was not written out once writers were kept out")
	}
}

// Only a directory that paperflow can have created nothing in ends the way up without an error.
func TestOpenAbove(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "a", "b")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	open := func(path string) *os.File {
		file, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = file.Close() })
		return file
	}
	if above, err := openAbove(open("/")); above != nil || err != nil {
		t.Errorf("above the root = %v, %v; want nothing", above, err)
	}
	inner := open(dir)
	defer func() { _ = os.Chmod(filepath.Dir(dir), 0755) }()
	for mode, want := range map[os.FileMode]error{0100: nil, 0300: fs.ErrPermission} { // inner can be new in the second one
		if err := os.Chmod(filepath.Dir(dir), mode); err != nil {
			t.Fatal(err)
		}
		if above, err := openAbove(inner); os.Getuid() != 0 && (above != nil || !errors.Is(err, want)) {
			t.Errorf("above a directory with mode %04o = %v, %v; want %v", mode, above, err, want)
		}
	}
	file := filepath.Join(t.TempDir(), "file") // stands for any other error
	writeFile(t, file, "")
	if above, err := openAbove(open(file)); err == nil {
		t.Errorf("above a file = %v, want an error", above)
	}
}

// A named pipe can take the place of a file at any time.
func TestOpenDoesNotWaitForPipe(t *testing.T) {
	path := filepath.Join(t.TempDir(), "scan.pdf")
	if err := unix.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	for name, open := range map[string]func() (*os.File, error){
		"Open": func() (*os.File, error) { return Open(path) }, "open": entryAt(t, path).open, "openShared": entryAt(t, path).openShared,
	} {
		done := make(chan error, 1)
		go func() {
			file, err := open()
			if err == nil {
				_ = file.Close()
			}
			done <- err
		}()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("%s: %v", name, err)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s waits for a writer", name)
		}
	}
}

// As with a file that Samba has given to a client, opening it must not wait or fail for good.
func TestOpenReportsLeaseOfOthers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "scan.pdf")
	writeFile(t, path, "document")
	holder, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Close() }()
	if _, err := unix.FcntlInt(holder.Fd(), unix.F_SETLEASE, unix.F_WRLCK); err != nil {
		t.Skipf("no lease here: %v", err)
	}
	signal.Ignore(unix.SIGIO)
	defer signal.Reset(unix.SIGIO)
	for name, open := range map[string]func() (*os.File, error){
		"Open": func() (*os.File, error) { return Open(path) }, "open": entryAt(t, path).open, "openShared": entryAt(t, path).openShared,
	} {
		if file, err := open(); !errors.Is(err, ErrInUse) {
			t.Errorf("%s = %v, want %v", name, err, ErrInUse)
			_ = file.Close()
		}
	}
}
