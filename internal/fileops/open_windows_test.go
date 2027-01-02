package fileops

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/windows"
)

func TestOpenKeepsWritersOut(t *testing.T) {
	path := filepath.Join(t.TempDir(), "scan.pdf")
	writeFile(t, path, "document")
	file, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if writer, err := os.OpenFile(path, os.O_WRONLY, 0); err == nil {
		_ = writer.Close()
		t.Error("the file was opened for writing meanwhile")
	}
	_ = file.Close()

	writer, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Close() }()
	if file, err := Open(path); !errors.Is(err, ErrInUse) {
		_ = file.Close()
		t.Errorf("Open of a file that is being written = %v, want %v", err, ErrInUse)
	}
}

func TestLongPath(t *testing.T) {
	long := strings.Repeat(`\directory`, 30)
	tests := map[string]string{
		`C:\short`:              `C:\short`,
		`C:` + long:             `\\?\C:` + long,
		`\\server\share` + long: `\\?\UNC\server\share` + long,
		`\\?\C:` + long:         `\\?\C:` + long,
	}
	for path, want := range tests {
		if got := longPath(path); got != want {
			t.Errorf("longPath(%q) = %q, want %q", path, got, want)
		}
	}
}

func TestMoveToLongPath(t *testing.T) {
	src := filepath.Join(t.TempDir(), "scan.pdf")
	writeFile(t, src, "document")
	dir := filepath.Join(t.TempDir(), strings.Repeat("a", 120), strings.Repeat("b", 120))
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	path, err := Move(src, filepath.Join(dir, "scan.pdf"))
	if err != nil || readFile(t, path) != "document" {
		t.Errorf("Move = %q, %v", path, err)
	}
}

// A program can have a file open in a way that does not allow it to be removed, or even
// read. The document must then not be copied, or it would be in both places, and be moved
// once that program is done.
func TestMoveNeverLeavesBothFiles(t *testing.T) {
	moves := map[string]func(src, dst string, ref Ref) error{
		"MoveFile": func(src, dst string, _ Ref) error { _, err := Move(src, dst); return err },
		"MoveOpen": func(src, dst string, _ Ref) error {
			in, err := Open(src)
			if err != nil {
				return err
			}
			defer func() { _ = in.Close() }()
			_, sorted, _, err := MoveOpen(in, statOpen(t, in), dst, noCheck, nil)
			if err == nil {
				_ = sorted.Close()
			}
			return err
		},
		"MoveRef": func(src, dst string, ref Ref) error { _, err := MoveRef(src, ref, dst); return err },
	}
	type kind struct {
		move        string
		share       uint32
		crossDevice bool
	}
	var kinds []kind
	for name := range moves {
		for _, share := range []uint32{0, syscall.FILE_SHARE_READ | syscall.FILE_SHARE_WRITE} {
			kinds = append(kinds, kind{name, share, false}, kind{name, share, true})
		}
	}
	for _, k := range kinds {
		move := moves[k.move]
		// It returns the number of steps.
		run := func(t *testing.T, openAt int) (steps int) {
			useRename(t, renameNew, k.crossDevice)
			doc, out := filepath.Join(t.TempDir(), "scan.pdf"), t.TempDir()
			writeFile(t, doc, "document")
			in, err := Open(doc)
			if err != nil {
				t.Fatal(err)
			}
			src, ref, err := Copy(in, filepath.Join(t.TempDir(), "scan.pdf"))
			_ = in.Close()
			if err != nil {
				t.Fatal(err)
			}
			var readers []*os.File
			openReader := func() { // of all files there, also at a hidden name
				for _, name := range dirNames(t, filepath.Dir(src)) {
					if reader, err := open(filepath.Join(filepath.Dir(src), name), k.share, syscall.FILE_ATTRIBUTE_NORMAL); err == nil {
						readers = append(readers, reader)
					}
				}
			}
			if openAt == 0 {
				openReader()
			}
			atStep = func(string) {
				if steps++; steps == openAt {
					openReader()
				}
			}
			err = move(src, filepath.Join(out, "scan.pdf"), ref)
			atStep = func(string) {}
			if openAt == 0 && !errors.Is(err, ErrInUse) {
				t.Errorf("move while a program reads the file = %v, want %v", err, ErrInUse)
			}
			for _, reader := range readers {
				_ = reader.Close()
			}
			if err != nil {
				if !errors.Is(err, ErrInUse) || !fileExists(src) || len(dirNames(t, out)) != 0 {
					t.Errorf("move = %v, destination = %v; want %v and only the original", err, dirNames(t, out), ErrInUse)
				}
				err = move(src, filepath.Join(out, "scan.pdf"), ref)
			}
			if err != nil || fileExists(src) || len(dirNames(t, out)) != 1 {
				t.Errorf("move = %v, original there = %v, destination = %v; want only the moved file", err, fileExists(src), dirNames(t, out))
			}
			return steps
		}
		steps := run(t, -1)
		for n := range steps + 1 {
			t.Run(fmt.Sprintf("%+v/%d", k, n), func(t *testing.T) { run(t, n) })
		}
	}
}

// No program may write to the sorted copy until the original is gone, also where the copy
// has to be opened again.
func TestMoveKeepsWritersFromTheCopy(t *testing.T) {
	run := func(t *testing.T, steadyIdentity bool) {
		for step := 0; ; step++ {
			src, sorted := filepath.Join(t.TempDir(), "scan.pdf"), t.TempDir()
			writeFile(t, src, "document")
			in, err := Open(src)
			if err != nil {
				t.Fatal(err)
			}
			steps := 0
			atStep = func(at string) {
				if steps++; steps == step+1 && at != "written" { // open for writing until it is closed
					for _, name := range dirNames(t, sorted) {
						if err := os.Truncate(filepath.Join(sorted, name), 0); err == nil && steadyIdentity && fileExists(filepath.Join(sorted, "scan.pdf")) {
							t.Errorf("the sorted copy was changed at %q", at)
						}
					}
				}
			}
			path, moved, err := moveCopyTo(t, in, filepath.Join(sorted, "scan.pdf"))
			atStep = func(string) {}
			_ = in.Close()
			if err == nil {
				_ = moved.Close()
			}
			if !fileExists(src) && (err != nil || readFile(t, path) != "document") {
				t.Errorf("move changed at step %d = %v, and the document is gone", step, err)
			}
			if step >= steps {
				break
			}
		}
	}
	// With a new identity, the copy is opened again. A change before that is noticed.
	for name, renameFile := range renames {
		t.Run(name, func(t *testing.T) {
			useRename(t, renameFile, false)
			run(t, name == "renameNew")
		})
	}
}

// Another file cannot be written to disk here, so it is not taken for the copy.
func TestMoveCopyRejectsReplacement(t *testing.T) {
	t.Cleanup(func() { atStep = func(string) {} })
	src, dir := filepath.Join(t.TempDir(), "scan.pdf"), t.TempDir()
	dst := filepath.Join(dir, "scan.pdf")
	writeFile(t, src, "document")
	in, err := Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close() }()
	atStep = func(step string) {
		if step == "placed" {
			if err := os.Rename(dst, dst+".aside"); err != nil {
				t.Error(err)
			}
			writeFile(t, dst, "document")
		}
	}
	if _, _, err := moveCopyTo(t, in, dst); !errors.Is(err, ErrPlaced) || !fileExists(src) {
		t.Errorf("move = %v, want %v and the original in place", err, ErrPlaced)
	}
}

// Go reports a server that cannot be reached as a file that does not exist.
func TestIsGone(t *testing.T) {
	for err, want := range map[error]bool{
		windows.ERROR_FILE_NOT_FOUND: true,
		windows.ERROR_PATH_NOT_FOUND: true,
		windows.ERROR_BAD_NETPATH:    false,
		windows.ERROR_ACCESS_DENIED:  false,
	} {
		if got := IsGone(&os.PathError{Op: "open", Path: "scan.pdf", Err: err}); got != want {
			t.Errorf("IsGone(%v) = %v, want %v", err, got, want)
		}
	}
}
