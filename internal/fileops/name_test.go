package fileops

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// ignoresCase reports whether names in dir that only differ in case are the same.
func ignoresCase(t *testing.T, dir string) bool {
	t.Helper()
	path := filepath.Join(dir, "case")
	writeFile(t, path, "")
	defer func() {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}()
	return fileExists(filepath.Join(dir, "CASE"))
}

// changeCase renames path to other, which only differs in case. Linux and Wine do nothing if
// they are asked for that directly.
func changeCase(path, other string) error {
	if err := os.Rename(path, other); err != nil {
		return err
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Name() == filepath.Base(path) {
			between := filepath.Join(filepath.Dir(path), ".between")
			return errors.Join(os.Rename(path, between), os.Rename(between, other))
		}
	}
	return nil
}

func TestIsListed(t *testing.T) {
	dir := t.TempDir()
	check := func(name string, want bool) {
		t.Helper()
		if got, err := IsListed(filepath.Join(dir, name)); err != nil || got != want {
			t.Errorf("IsListed(%s) = %v, %v, want %v", name, got, err, want)
		}
	}
	for name, other := range map[string]string{"scan.pdf": "Scan.PDF", "årsrapport.pdf": "Årsrapport.pdf"} {
		check(name, false)
		writeFile(t, filepath.Join(dir, name), name)
		check(name, true)
		check(other, false)
		if fileExists(filepath.Join(dir, other)) {
			if err := changeCase(filepath.Join(dir, name), filepath.Join(dir, other)); err != nil {
				t.Fatal(err)
			}
			check(name, false)
		} else { // the directory tells them apart
			writeFile(t, filepath.Join(dir, other), other)
			check(name, true)
		}
		check(other, true)
	}
	if _, err := IsListed(filepath.Join(dir, "missing", "scan.pdf")); !IsGone(err) {
		t.Errorf("without the directory: %v", err)
	}
}

// A large directory is read in parts.
func TestIsListedInLargeDirectory(t *testing.T) {
	dir := t.TempDir()
	for i := range 1500 {
		writeFile(t, filepath.Join(dir, fmt.Sprintf("%d.pdf", i)), "")
	}
	for i := range 1500 {
		if got, err := IsListed(filepath.Join(dir, fmt.Sprintf("%d.pdf", i))); err != nil || !got {
			t.Fatalf("IsListed(%d.pdf) = %v, %v", i, got, err)
		}
	}
	if got, err := IsListed(filepath.Join(dir, "1500.pdf")); err != nil || got {
		t.Errorf("IsListed(1500.pdf) = %v, %v", got, err)
	}
}

// Whenever a file gets another name that its earlier one still leads to, it is not moved
// under the earlier one.
func TestMoveChecksName(t *testing.T) {
	if !ignoresCase(t, t.TempDir()) {
		t.Skip("needs a directory that ignores case")
	}
	eachMove(t, func(t *testing.T, move func(src, dst string, root fs.FileInfo) error, crossDevice bool) {
		steps := 0
		for step := 0; ; step++ {
			dir, out := t.TempDir(), t.TempDir()
			src := filepath.Join(dir, "private.pdf")
			writeFile(t, src, "document")
			root, err := StatDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			n, at, renamed, placed := 0, "", false, false
			atStep = func(name string) {
				placed = placed || name == "placed"
				if n++; n == step+1 && !placed {
					if at = name; name == "described" {
						return // only an event shows it then, see TestMoveChecksUntilPlaced
					}
					// On Windows, the move can keep others from renaming the file.
					renamed = changeCase(src, filepath.Join(dir, "PRIVATE.pdf")) == nil
				}
			}
			err = move(src, filepath.Join(out, "private.pdf"), root)
			atStep = func(string) {}
			if at == "" {
				break
			}
			if !renamed {
				continue
			}
			steps++
			if names := dirNames(t, dir); !errors.Is(err, ErrMoved) && !errors.Is(err, ErrChanged) || len(names) != 1 || names[0] != "PRIVATE.pdf" || len(dirNames(t, out)) != 0 {
				t.Errorf("renamed at step %q: %v, source has %v, destination has %v", at, err, names, dirNames(t, out))
			}
		}
		if steps == 0 {
			t.Error("never renamed")
		}
	})
}

// A file that was described under a name that the directory does not list is not moved,
// although nothing about it has changed since.
func TestMoveNeedsListedName(t *testing.T) {
	dir, out := t.TempDir(), t.TempDir()
	if !ignoresCase(t, dir) {
		t.Skip("needs a directory that ignores case")
	}
	writeFile(t, filepath.Join(dir, "PRIVATE.pdf"), "document")
	src, dst := filepath.Join(dir, "private.pdf"), filepath.Join(out, "private.pdf")
	eachMove(t, func(t *testing.T, move func(src, dst string, root fs.FileInfo) error, crossDevice bool) {
		root, err := StatDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		if err := move(src, dst, root); !errors.Is(err, ErrMoved) {
			t.Errorf("error = %v, want ErrMoved", err)
		}
	})
	t.Run("copy", func(t *testing.T) {
		in, err := Open(src)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = in.Close() }()
		if _, _, _, err := moveCopy(in, statOpen(t, in), nil, entryAt(t, src), entryAt(t, dst), nil, noLastCheck, nil); err == nil {
			t.Error("copied")
		}
	})
	if names := dirNames(t, out); len(names) != 0 || !fileExists(src) {
		t.Errorf("destination has %v", names)
	}
}

// Paperflow gave a file in the ingest directory its name, so the archive takes it under that,
// whichever way the directory lists it.
func TestMoveRefIgnoresListedName(t *testing.T) {
	if !ignoresCase(t, t.TempDir()) {
		t.Skip("needs a directory that ignores case")
	}
	for _, crossDevice := range []bool{false, true} {
		t.Run(fmt.Sprintf("cross-device=%v", crossDevice), func(t *testing.T) {
			skipOnOverlay(t)
			useRename(t, renameNew, crossDevice)
			dir, out := t.TempDir(), t.TempDir()
			src := filepath.Join(dir, "scan.pdf")
			writeFile(t, src, "document")
			in, err := Open(src)
			if err != nil {
				t.Fatal(err)
			}
			path, ref, err := Copy(in, filepath.Join(out, "scan.pdf"))
			_ = in.Close()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := MoveRef(filepath.Join(filepath.Dir(path), "SCAN.pdf"), ref, filepath.Join(t.TempDir(), "scan.pdf")); err != nil || fileExists(path) {
				t.Errorf("MoveRef: %v", err)
			}
		})
	}
}
