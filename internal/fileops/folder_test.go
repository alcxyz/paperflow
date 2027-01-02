package fileops

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// moves are the ways to move a file. The file must be in the directory root.
var moves = map[string]func(src, dst string, root fs.FileInfo) error{
	"MoveOpen": func(src, dst string, root fs.FileInfo) error {
		want, err := Describe(src)
		if err != nil {
			return err
		}
		in, err := Open(src)
		if err != nil {
			return err
		}
		defer func() { _ = in.Close() }()
		_, moved, _, err := MoveOpen(in, want, dst, isDir(root), nil)
		if err != nil {
			return err
		}
		defer func() { _ = moved.Close() }()
		if data, err := io.ReadAll(moved); err != nil || string(data) != "document" {
			return fmt.Errorf("%w: %q, %w", errOtherContent, data, err)
		}
		return nil
	},
	"MoveFile": func(src, dst string, root fs.FileInfo) error {
		want, err := Describe(src)
		if err != nil {
			return err
		}
		_, _, err = MoveFile(src, want, dst, isDir(root), nil)
		return err
	},
}

var (
	errOtherDir     = errors.New("another directory")
	errOtherContent = errors.New("another document would be ingested")
)

func isDir(root fs.FileInfo) CheckDir {
	return func(dir fs.FileInfo) error {
		if !os.SameFile(dir, root) {
			return errOtherDir
		}
		return nil
	}
}

// useRename makes moves use renameFile. If crossDevice is set, only files of
// paperflow itself can be renamed, as if the destination were on another file system.
func useRename(t *testing.T, renameFile func(src, dst entry, last lastCheck) error, crossDevice bool) {
	t.Cleanup(func() { atStep, rename, sameVolume = func(string) {}, renameNew, onSameVolume })
	sameVolume = func(a, b *folder) bool { return !crossDevice && onSameVolume(a, b) }
	rename = func(src, dst entry, last lastCheck) error {
		if crossDevice && src.dir != dst.dir {
			if runtime.GOOS == "windows" {
				return syscall.Errno(17)
			}
			return syscall.EXDEV
		}
		if crossDevice && !canStoreOpen {
			// The open copy must show a new identity too there, which renameWithNewIdentity
			// cannot do: it makes another file.
			return renameNew(src, dst, last)
		}
		return renameFile(src, dst, last)
	}
}

// afterLastCheck runs act in the instant between the last check and the rename that gives a file
// its name. Nothing can close that, so what happens then is only noticed afterwards.
func afterLastCheck(t *testing.T, act func()) {
	t.Cleanup(func() { rename = renameNew })
	rename = func(src, dst entry, last lastCheck) error {
		if strings.HasPrefix(dst.name, hiddenPrefix) {
			return renameNew(src, dst, last)
		}
		return renameNew(src, dst, lastCheck{files: last.run, events: func() error { act(); return nil }})
	}
}

// eachMove runs test for every way to move a file.
func eachMove(t *testing.T, test func(t *testing.T, move func(src, dst string, root fs.FileInfo) error, crossDevice bool)) {
	skipOnOverlay(t)
	for name, move := range moves {
		for renameName, renameFile := range renames {
			for _, crossDevice := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/cross-device=%v", name, renameName, crossDevice), func(t *testing.T) {
					useRename(t, renameFile, crossDevice)
					test(t, move, crossDevice)
				})
			}
		}
	}
}

// tree is a directory with a watched directory, one beside it, and a link to that.
type tree string

func (r tree) join(path string) string { return filepath.Join(string(r), path) }

func makeTree(t *testing.T, path string) tree {
	t.Helper()
	r := tree(path)
	for _, dir := range []string{"in/sorted", "out"} {
		if err := os.MkdirAll(r.join(dir), 0755); err != nil {
			t.Fatal(err)
		}
	}
	return r
}

// files returns the content of every file below dir by its path.
func files(t *testing.T, dir string) map[string]string {
	t.Helper()
	found := make(map[string]string)
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil { // on Windows, see keepRemovable
			file, openErr := Open(path)
			if openErr != nil {
				return errors.Join(err, openErr)
			}
			defer func() { _ = file.Close() }()
			data, err = io.ReadAll(file)
		}
		found[strings.TrimPrefix(path, dir)] = string(data)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return found
}

// Another directory can take the place of any directory at any time, and the earlier
// one can come back at any later time. At whatever steps of a move this happens, it is
// either completed in the directories it started in, or changes nothing there. It
// changes nothing in the other ones.
func TestMoveInReplacedDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("see TestMoveKeepsDirectoriesInPlace")
	}
	eachMove(t, func(t *testing.T, move func(src, dst string, root fs.FileInfo) error, _ bool) {
		temp := t.TempDir()
		runs := 0
		// The directory to replace, and the one to move to.
		for _, replaced := range []string{"", "in"} {
			for _, dstDir := range []string{"in/sorted", "in/link", "out"} {
				for _, content := range []string{"none", "other", "link"} {
					for from := 0; ; from++ {
						last := false
						for to := from + 1; ; to++ {
							runs++
							r := makeTree(t, filepath.Join(temp, fmt.Sprint(runs)))
							steps := moveReplaced(t, r, move, replaced, dstDir, content, from, to)
							last = from >= len(steps)
							if t.Failed() {
								t.Fatalf("replacing %q at step %d and restoring it at step %d of %q, moving to %s with files %q", replaced, from, to, steps, dstDir, content)
							}
							if to >= len(steps) {
								break
							}
						}
						if last {
							break
						}
					}
				}
			}
		}
		if runs < 100 {
			t.Errorf("only %d runs", runs)
		}
	})
}

// moveReplaced replaces a directory before the step with the number from, puts the
// earlier one back before the step to, and returns the steps.
func moveReplaced(t *testing.T, r tree, move func(src, dst string, root fs.FileInfo) error, replaced, dstDir, content string, from, to int) []string {
	src, dir := r.join("in/scan.pdf"), r.join(replaced)
	link := func(root tree) {
		// An absolute link, which leads to whatever is at the path.
		if err := os.Symlink(r.join("out"), root.join("in/link")); err != nil {
			t.Fatal(err)
		}
	}
	link(r)
	writeFile(t, src, "document")
	other := makeTree(t, string(r)+".new")
	link(other)
	if content != "none" {
		for _, file := range []string{"in/scan.pdf", "in/sorted/scan.pdf", "out/scan.pdf"} {
			writeFile(t, other.join(file), "DOCUMENT")
		}
	}
	if content == "link" { // as in a snapshot
		if err := errors.Join(os.Remove(other.join("in/scan.pdf")), os.Link(src, other.join("in/scan.pdf"))); err != nil {
			t.Fatal(err)
		}
	}
	otherBefore := files(t, string(other))
	root, err := Describe(filepath.Dir(src))
	if err != nil {
		t.Fatal(err)
	}

	swap := func() { // exchanges both, each time
		if err := errors.Join(os.Rename(dir, dir+".tmp"), os.Rename(other.join(replaced), dir), os.Rename(dir+".tmp", other.join(replaced))); err != nil {
			t.Fatal(err)
		}
	}
	var steps []string
	swapped := false
	atStep = func(at string) {
		if len(steps) == from || len(steps) == to {
			swap()
			swapped = !swapped
		}
		steps = append(steps, at)
	}
	moveErr := move(src, r.join(filepath.Join(dstDir, "scan.pdf")), root)
	atStep = func(string) {}
	if swapped {
		swap()
	}

	otherAfter, after := files(t, string(other)), files(t, string(r))
	if !maps.Equal(otherAfter, otherBefore) {
		t.Errorf("files in the other directory = %q, want %q", otherAfter, otherBefore)
	}
	want := map[string]string{"/in/scan.pdf": "document"}
	if moveErr == nil {
		want = map[string]string{"/" + strings.Replace(dstDir, "in/link", "out", 1) + "/scan.pdf": "document"}
	} else if !errors.Is(moveErr, ErrMoved) && !errors.Is(moveErr, errOtherDir) {
		t.Errorf("move = %v, want success, %v or %v", moveErr, ErrMoved, errOtherDir)
	}
	if !maps.Equal(after, want) {
		t.Errorf("move = %v, files = %q, want %q", moveErr, after, want)
	}
	// Once both directories are open, nothing can stop the move.
	if i := slices.Index(steps, "opened both"); moveErr != nil && i >= 0 && i < from {
		t.Errorf("move = %v, want success", moveErr)
	}
	return steps
}

// withoutLeases lets a test write to files while they are moved. It would wait otherwise.
func withoutLeases(t *testing.T) {
	old := useLeases
	t.Cleanup(func() { useLeases = old })
	useLeases = false
}

// rewrite changes the content of a file, but not its size.
func rewrite(path string) error {
	file, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	_, err = file.WriteAt([]byte("DOC"), 0)
	return errors.Join(err, file.Close())
}

// Another program, such as a sync client, can change, replace or remove the hidden files
// of a move. The document is still somewhere afterwards, and so is another file that
// has the name of a hidden one.
func TestMoveWithChangedHiddenFiles(t *testing.T) {
	const other = "another file"
	otherTime := time.Date(2001, 2, 3, 4, 5, 6, 0, time.UTC)
	test := func(t *testing.T, move func(src, dst string, root fs.FileInfo) error, crossDevice bool) {
		withoutLeases(t) // see TestMoveKeepsWritersFromTheCopy
		temp := t.TempDir()
		changes := 0
		for _, change := range []string{"replace", "replace and move on", "replace with a copy", "replace with a link", "remove", "truncate", "rewrite"} {
			for step := 0; ; step++ {
				r := makeTree(t, filepath.Join(temp, fmt.Sprint(change, step)))
				src := r.join("in/scan.pdf")
				writeFile(t, src, "document")
				root, err := Describe(filepath.Dir(src))
				hourAgo := time.Now().Add(-time.Hour) // file times have a coarse clock
				if err := errors.Join(err, os.Chtimes(src, hourAgo, hourAgo)); err != nil {
					t.Fatal(err)
				}
				link := string(r) + ".link"
				if change == "replace with a link" {
					if err := os.Symlink(string(r)+".other", link); err != nil {
						t.Logf("not tested with a link: %v", err)
						break
					}
				}
				var steps []string
				replaced := false
				atStep = func(at string) {
					steps = append(steps, at)
					if change == "replace and move on" && replaced && at == "placed" {
						_ = os.Rename(r.join("out/scan.pdf"), r.join("out/moved.pdf")) // refused on Windows while it is open
					}
					if len(steps) != step+1 {
						return
					}
					for file := range files(t, string(r)) {
						if !strings.HasPrefix(filepath.Base(file), hiddenPrefix) {
							continue
						}
						var err error
						if change == "truncate" {
							err = os.Truncate(r.join(file), 0)
						} else if change == "rewrite" {
							err = rewrite(r.join(file))
						} else if err = os.Rename(r.join(file), string(r)+".taken"); err == nil {
							if change != "replace and move on" { // that program keeps it for a while
								err = os.Remove(string(r) + ".taken")
							}
							if err == nil && change == "replace with a link" {
								err = os.Rename(link, r.join(file))
							} else if err == nil && strings.HasPrefix(change, "replace") {
								content := other
								if change == "replace with a copy" {
									content = "document"
								}
								err = errors.Join(os.WriteFile(r.join(file), []byte(content), 0644), os.Chtimes(r.join(file), otherTime, otherTime))
								replaced = err == nil
							}
						}
						if err == nil {
							changes++
						} else if runtime.GOOS != "windows" { // there, an open file cannot always be changed
							t.Error(err)
						}
					}
				}
				err = move(src, r.join("out/scan.pdf"), root)
				atStep = func(string) {}
				after := files(t, string(r))
				left := slices.Collect(maps.Values(after))
				// Another attempt must not make one more copy each time.
				want := errors.Is(err, ErrChanged) || errors.Is(err, ErrInUse)
				if slices.Contains(steps, "placed") {
					want = errors.Is(err, ErrPlaced) && !want
				}
				if err != nil && fileExists(src) && !want {
					t.Errorf("%s at step %d of %q: move = %v, want an error that is tried again only before the copy has its name", change, step, steps, err)
				}
				for file := range after {
					// An edited original must not get stuck at its hidden name.
					if (change == "truncate" || change == "rewrite") && strings.HasPrefix(filepath.Base(file), hiddenPrefix) {
						t.Errorf("%s at step %d of %q: move = %v, and %s is left", change, step, steps, err, file)
					}
				}
				for _, dir := range []string{"in", "in/sorted"} {
					for _, name := range dirNames(t, r.join(dir)) {
						info, err := os.Lstat(r.join(filepath.Join(dir, name)))
						if err == nil && info.Mode().Type() == fs.ModeSymlink && !strings.HasPrefix(name, hiddenPrefix) {
							t.Errorf("%s at step %d of %q: the link is there as %s", change, step, steps, name)
						}
					}
				}
				for file, content := range after {
					if content == other && !strings.HasPrefix(filepath.Base(file), hiddenPrefix) && filepath.Base(filepath.Dir(file)) == "in" {
						t.Errorf("%s at step %d of %q: move = %v, and the other file is there as %s", change, step, steps, err, file)
					}
				}
				if errors.Is(err, errOtherContent) || !slices.Contains(left, "document") || replaced && !slices.ContainsFunc(slices.Collect(maps.Keys(after)), func(file string) bool {
					info, err := os.Lstat(r.join(file))
					return err == nil && info.ModTime().Equal(otherTime)
				}) {
					t.Fatalf("%s at step %d of %q: move = %v, files = %q, want the document and any other file", change, step, steps, err, after)
				}
				if step == len(steps) {
					break
				}
			}
		}
		if crossDevice && changes == 0 {
			t.Error("no hidden file was changed")
		}
	}
	eachMove(t, test)
}

// Paperless must not get another file than the document unnoticed.
func TestCopyWithChangedHiddenFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("an open file cannot always be replaced")
	}
	withoutLeases(t)
	replace := func(hidden string) error {
		return errors.Join(os.Remove(hidden), os.WriteFile(hidden, []byte("another file"), 0644))
	}
	truncate := func(hidden string) error { return os.Truncate(hidden, 0) }
	tests := []struct {
		name, step string
		change     func(hidden string) error
		published  bool
	}{
		{"truncated", "copied", truncate, false},
		{"rewritten", "copied", rewrite, false},
		{"replaced", "copied", replace, false},
		{"truncated before the last check", "placing", truncate, false},
		{"rewritten before the last check", "placing", rewrite, false},
		{"replaced before the last check", "placing", replace, false},
		{"truncated after the last check", "checked", truncate, true},
		{"rewritten after the last check", "checked", rewrite, true},
		{"replaced after the last check", "checked", replace, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src, dir := filepath.Join(t.TempDir(), "scan.pdf"), t.TempDir()
			writeFile(t, src, "document")
			atStep = func(at string) {
				if at != tt.step {
					return
				}
				atStep = func(string) {}
				time.Sleep(20 * time.Millisecond) // for file systems with coarse times
				for file := range files(t, dir) {
					if err := tt.change(filepath.Join(dir, file)); err != nil {
						t.Error(err)
					}
				}
			}
			t.Cleanup(func() { atStep = func(string) {} })
			afterLastCheck(t, func() { atStep("checked") })
			if _, err := copyPath(src, filepath.Join(dir, "scan.pdf")); err == nil {
				t.Error("Copy should fail")
			}
			if got := fileExists(filepath.Join(dir, "scan.pdf")); got != tt.published {
				t.Errorf("file with the name of the document: %v, want %v", got, tt.published)
			}
		})
	}
}

// A program that only sets the time of the hidden copy does not keep the document from Paperless.
func TestTouchedCopyIsUsed(t *testing.T) {
	t.Cleanup(func() { atStep = func(string) {} })
	for _, step := range []string{"copied", "read", "verified", "placing"} {
		src, dir := filepath.Join(t.TempDir(), "scan.pdf"), t.TempDir()
		writeFile(t, src, "document")
		touched := false
		atStep = func(at string) {
			if at != step || touched {
				return
			}
			for _, name := range dirNames(t, dir) {
				touched = os.Chtimes(filepath.Join(dir, name), time.Time{}, time.Now().Add(time.Hour)) == nil
			}
		}
		path, err := copyPath(src, filepath.Join(dir, "scan.pdf"))
		if runtime.GOOS == "windows" && !touched {
			continue // others cannot open it there
		}
		if err != nil || !touched || readFile(t, path) != "document" {
			t.Errorf("touched at %q (%v): Copy = %v", step, touched, err)
		}
	}
}

// A copy that something touches all the time is given up, and does not get its name.
func TestCopyThatChangesAllTheTime(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("others cannot open the copy")
	}
	t.Cleanup(func() { atStep = func(string) {} })
	src, dir := filepath.Join(t.TempDir(), "scan.pdf"), t.TempDir()
	writeFile(t, src, "document")
	times := 0
	atStep = func(at string) {
		if at != "verified" {
			return
		}
		if times++; times > 20 {
			t.Fatal("read again and again")
		}
		for _, name := range dirNames(t, dir) {
			if err := os.Chtimes(filepath.Join(dir, name), time.Time{}, time.Now().Add(time.Duration(times)*time.Hour)); err != nil {
				t.Error(err)
			}
		}
	}
	if _, err := copyPath(src, filepath.Join(dir, "scan.pdf")); !errors.Is(err, ErrChanged) || len(dirNames(t, dir)) != 0 {
		t.Errorf("Copy = %v, directory has %v", err, dirNames(t, dir))
	}
}

// The configured paths can contain links, which can lead elsewhere at any time.
func TestMoveThroughChangedLinks(t *testing.T) {
	eachMove(t, func(t *testing.T, move func(src, dst string, root fs.FileInfo) error, _ bool) {
		temp := t.TempDir()
		for step := 0; ; step++ {
			r, other := makeTree(t, filepath.Join(temp, fmt.Sprint(step))), makeTree(t, filepath.Join(temp, fmt.Sprint(step, "other")))
			writeFile(t, r.join("in/scan.pdf"), "document")
			writeFile(t, other.join("in/scan.pdf"), "DOCUMENT")
			root, err := Describe(r.join("in"))
			if err != nil {
				t.Fatal(err)
			}
			links := filepath.Join(temp, fmt.Sprint(step, "links"))
			if err := os.Mkdir(links, 0755); err != nil {
				t.Fatal(err)
			}
			link := func(to tree) error {
				return errors.Join(os.Symlink(to.join("in"), filepath.Join(links, "in")), os.Symlink(to.join("out"), filepath.Join(links, "out")))
			}
			if err := link(r); err != nil {
				t.Skip(err)
			}
			var steps []string
			atStep = func(at string) {
				steps = append(steps, at)
				if len(steps) != step+1 {
					return
				}
				if err := errors.Join(os.Remove(filepath.Join(links, "in")), os.Remove(filepath.Join(links, "out")), link(other)); err != nil {
					t.Error(err)
				}
			}
			err = move(filepath.Join(links, "in", "scan.pdf"), filepath.Join(links, "out", "scan.pdf"), root)
			atStep = func(string) {}
			want := map[string]string{filepath.FromSlash("/out/scan.pdf"): "document"}
			if err != nil {
				want = map[string]string{filepath.FromSlash("/in/scan.pdf"): "document"}
			}
			if got := files(t, string(r)); !maps.Equal(got, want) {
				t.Errorf("change at step %d of %q: move = %v, files = %q, want %q", step, steps, err, got, want)
			}
			if got := files(t, string(other)); len(got) != 1 || got[filepath.FromSlash("/in/scan.pdf")] != "DOCUMENT" {
				t.Errorf("change at step %d of %q: files in the other directory = %q", step, steps, got)
			}
			if t.Failed() || step == len(steps) {
				break
			}
		}
	})
}

// On Windows, the directories of a move cannot be renamed until it is done.
func TestMoveKeepsDirectoriesInPlace(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("see TestMoveInReplacedDirectory")
	}
	eachMove(t, func(t *testing.T, move func(src, dst string, root fs.FileInfo) error, _ bool) {
		r := makeTree(t, filepath.Join(t.TempDir(), "tree"))
		src := r.join("in/scan.pdf")
		writeFile(t, src, "document")
		root, err := Describe(filepath.Dir(src))
		if err != nil {
			t.Fatal(err)
		}
		opened := false
		atStep = func(at string) {
			if opened = opened || at == "opened both"; !opened {
				return
			}
			for _, dir := range []string{"", "in", "out"} {
				if err := os.Rename(r.join(dir), r.join(dir)+".old"); err == nil {
					t.Errorf("directory %q was renamed at step %q", dir, at)
					_ = os.Rename(r.join(dir)+".old", r.join(dir))
				}
			}
		}
		if err := move(src, r.join("out/scan.pdf"), root); err != nil || !opened {
			t.Errorf("move = %v", err)
		}
		if err := os.Rename(string(r), string(r)+".old"); err != nil {
			t.Errorf("a directory is still open after the move: %v", err)
		}
	})
}

// The caller tries again if it is not known what is in the directory.
func TestMoveFromUnknownDirectory(t *testing.T) {
	dir := t.TempDir()
	if _, _, err := MoveFile(filepath.Join(dir, "missing", "scan.pdf"), nil, filepath.Join(dir, "scan.pdf"), noCheck, nil); !errors.Is(err, ErrMoved) || errors.Is(err, ErrDirUnknown) {
		t.Errorf("Move from a missing directory = %v, want %v", err, ErrMoved)
	}
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("permissions are not enforced")
	}
	locked := filepath.Join(dir, "locked")
	if err := os.Mkdir(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0755) })
	if _, _, err := MoveFile(filepath.Join(locked, "scan.pdf"), nil, filepath.Join(dir, "scan.pdf"), noCheck, nil); !errors.Is(err, ErrDirUnknown) {
		t.Errorf("Move from a locked directory = %v, want %v", err, ErrDirUnknown)
	}
}

func TestMoveFromDirectoryThatBecomesUnknown(t *testing.T) {
	statDir = func(string) (fs.FileInfo, error) { return nil, errors.New("synthetic failure") }
	t.Cleanup(func() { statDir = StatDir })
	dir := t.TempDir()
	src := filepath.Join(dir, "scan.pdf")
	writeFile(t, src, "document")
	if _, err := Move(src, filepath.Join(dir, "sorted.pdf")); !errors.Is(err, ErrDirUnknown) || !fileExists(src) {
		t.Errorf("Move = %v, want %v", err, ErrDirUnknown)
	}
}

// Whatever other programs do to the files on either side while a document is archived,
// nothing they write gets to the other side, and a change in the ingest directory is not
// lost.
func TestMoveRefKeepsOtherContentWhereItIs(t *testing.T) {
	skipOnOverlay(t)
	changes := map[string]func(path, content string) error{
		"write": func(path, content string) error {
			file, err := os.OpenFile(path, os.O_WRONLY, 0)
			if err != nil {
				return err
			}
			_, err = file.WriteAt([]byte(content), 0)
			return errors.Join(err, file.Close())
		},
		"replace": func(path, content string) error {
			other := filepath.Join(t.TempDir(), "other.pdf")
			writeFile(t, other, content)
			return os.Rename(other, path)
		},
		"link": func(path, content string) error {
			dir := t.TempDir()
			other, link := filepath.Join(dir, "other.pdf"), filepath.Join(dir, "link.pdf")
			writeFile(t, other, content)
			if err := os.Symlink(other, link); err != nil {
				return err
			}
			return os.Rename(link, path)
		},
	}
	changes["replace hidden"], changes["link hidden"] = changes["replace"], changes["link"]
	// contains reports whether a file in dir has the content.
	contains := func(t *testing.T, dir, content string) bool {
		for _, name := range dirNames(t, dir) {
			if fileContent(filepath.Join(dir, name)) == content {
				return true
			}
		}
		return false
	}
	for name, renameFile := range renames {
		for _, mount := range []string{"same", "other", "bind"} {
			crossDevice := mount != "same"
			// It returns the steps. If side is not empty, all files in that directory are
			// changed at step changeAt.
			archive := func(t *testing.T, side, what string, changeAt int, late bool) (steps []string) {
				withoutLeases(t)
				useRename(t, renameFile, crossDevice)
				if mount == "bind" { // only the rename shows it
					sameVolume = onSameVolume
				}
				doc := filepath.Join(t.TempDir(), "scan.pdf")
				dirs := map[string]string{"INGESTED": t.TempDir(), "ARCHIVED": t.TempDir()}
				writeFile(t, doc, "document")
				hourAgo := time.Now().Add(-time.Hour) // file times have a coarse clock
				if err := os.Chtimes(doc, hourAgo, hourAgo); err != nil {
					t.Fatal(err)
				}
				in, err := Open(doc)
				if err != nil {
					t.Fatal(err)
				}
				path, ref, err := Copy(in, filepath.Join(dirs["INGESTED"], "scan.pdf"))
				_ = in.Close()
				if err != nil {
					t.Fatal(err)
				}
				changed, wasClaimed := false, false
				atStep = func(at string) {
					if steps = append(steps, at); len(steps) == changeAt {
						names := dirNames(t, dirs[side])
						content := side
						if strings.HasSuffix(what, " hidden") {
							content = "REPLACED"
							names = slices.DeleteFunc(names, func(name string) bool { return !strings.HasPrefix(name, hiddenPrefix) })
						}
						if (what == "replace" || what == "link") && side == "INGESTED" {
							names = []string{"scan.pdf"} // also if that name is free by now
						}
						for _, name := range names {
							if err := changes[what](filepath.Join(dirs[side], name), content); err == nil {
								changed = true
							} else if runtime.GOOS != "windows" {
								t.Fatal(err)
							}
						}
					}
					if visible := fileExists(path); wasClaimed && visible && !changed {
						t.Errorf("the file is at its name again at step %d, %q, so that it is ingested again", len(steps), at)
					} else {
						wasClaimed = !visible
					}
					for _, dir := range dirs {
						for _, name := range dirNames(t, dir) {
							if !late && !strings.HasPrefix(name, hiddenPrefix) && fileContent(filepath.Join(dir, name)) == "REPLACED" {
								t.Errorf("a file that replaced a hidden one is there as %s at step %d, %q", name, len(steps), at)
							}
						}
					}
					if !late && contains(t, dirs["ARCHIVED"], "INGESTED") {
						t.Errorf("content of the ingest directory is in the archive at step %d, %q", len(steps), at)
					}
					if contains(t, dirs["INGESTED"], "ARCHIVED") {
						t.Errorf("content of the archive is in the ingest directory at step %d, %q", len(steps), at)
					}
				}
				_, err = MoveRef(path, ref, filepath.Join(dirs["ARCHIVED"], "scan.pdf"))
				atStep("end")
				atStep = func(string) {}
				if changed && side == "INGESTED" && !strings.HasSuffix(what, " hidden") && !contains(t, dirs["INGESTED"], side) && !contains(t, dirs["ARCHIVED"], side) {
					t.Errorf("MoveRef = %v, and the change in the ingest directory is lost", err)
				}
				if !changed && (err != nil || fileExists(path) || !contains(t, dirs["ARCHIVED"], "document")) {
					t.Errorf("MoveRef = %v, archive = %v; want the document there", err, dirNames(t, dirs["ARCHIVED"]))
				}
				return steps
			}
			steps := archive(t, "", "", 0, false)
			for n, step := range steps {
				for _, side := range []string{"INGESTED", "ARCHIVED"} {
					for what := range changes {
						if side == "INGESTED" && what == "write" && step == "compared" {
							continue // too late to be noticed without a lease, see ADR-005
						}
						if name == "renameChecked" && step == "renaming" && (what == "replace" || what == "link") {
							continue // nothing keeps it from being overwritten there, see the package comment
						}
						// After the last check, a change goes with the file. Another file does not.
						late := !crossDevice && what == "write" && n > slices.Index(steps, "read")
						// No system call renames only a certain file, see ADR-005.
						if strings.HasSuffix(what, " hidden") && (step == "placing" || step == "renaming") {
							late = true
						}
						t.Run(fmt.Sprintf("%s/%s/%d %s/%s %s", name, mount, n, step, what, side), func(t *testing.T) {
							archive(t, side, what, n+1, late)
						})
					}
				}
			}
		}
	}
}

// Only the document may get to the archive, which can be on another computer, whatever
// happens to the file while it is copied there.
func TestMoveRefCopiesOnlyKnownContent(t *testing.T) {
	skipOnOverlay(t)
	const parts = 3
	document := strings.Repeat("document", parts*partSize/8)
	for n := range parts + 1 {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			withoutLeases(t)
			doc, dir, archive := filepath.Join(t.TempDir(), "scan.pdf"), t.TempDir(), t.TempDir()
			writeFile(t, doc, document)
			in, err := Open(doc)
			if err != nil {
				t.Fatal(err)
			}
			path, ref, err := Copy(in, filepath.Join(dir, "scan.pdf"))
			_ = in.Close()
			if err != nil {
				t.Fatal(err)
			}
			if len(ref.parts) != parts {
				t.Fatalf("parts = %d, want %d", len(ref.parts), parts)
			}

			useRename(t, renameNew, true)
			var changeErr error
			reads := 0
			atStep = func(at string) {
				if at == "part" {
					if reads == n { // changes the next part, or adds some
						other := "DOC"
						if n == parts {
							other = strings.Repeat(other, partSize)
						}
						file, err := os.OpenFile(path, os.O_WRONLY, 0)
						if err == nil {
							_, err = file.WriteAt([]byte(other), int64(n)*partSize)
							err = errors.Join(err, file.Close())
						}
						changeErr = err
					}
					reads++
				}
				for _, name := range dirNames(t, archive) {
					if strings.Contains(readFile(t, filepath.Join(archive, name)), "DOC") {
						t.Errorf("another content is in the archive at step %q", at)
					}
				}
			}
			_, err = MoveRef(path, ref, filepath.Join(archive, "scan.pdf"))
			if changeErr != nil {
				return // on Windows, the file cannot be written to
			}
			if !errors.Is(err, ErrMoved) || !fileExists(path) || len(dirNames(t, archive)) != 0 {
				t.Errorf("MoveRef = %v, archive = %v; want %v and the file in place", err, dirNames(t, archive), ErrMoved)
			}
		})
	}
}
