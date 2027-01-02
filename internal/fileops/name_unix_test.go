//go:build !windows

package fileops

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// Some directories take characters for the same that are not, whether or not they ignore case.
func TestIsListedInOtherForm(t *testing.T) {
	dir, tried := t.TempDir(), 0
	for name, other := range map[string]string{
		"\u00e9.pdf":  "e\u0301.pdf", // one character, and a letter with an accent
		"\u212a.pdf":  "K.pdf",       // the Kelvin sign
		"\ufb01n.pdf": "fin.pdf",     // a ligature
	} {
		writeFile(t, filepath.Join(dir, name), name)
		if !fileExists(filepath.Join(dir, other)) {
			continue
		}
		tried++
		names := dirNames(t, dir) // the file system can have changed the form
		for _, name := range []string{name, other} {
			if got, err := IsListed(filepath.Join(dir, name)); err != nil || got != slices.Contains(names, name) {
				t.Errorf("IsListed(%q) = %v, %v, directory has %q", name, got, err, names)
			}
		}
	}
	if tried == 0 {
		t.Skip("needs a directory that takes two forms for the same")
	}
}

// If the last check cannot find out the name, the move can be tried again.
func TestIsStillWithoutListing(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root can read every directory")
	}
	dir := t.TempDir()
	at := entryAt(t, filepath.Join(dir, "scan.pdf"))
	writeFile(t, at.path(), "document")
	want, err := at.lstat()
	if err != nil {
		t.Fatal(err)
	}
	if err := at.still(want).run(); err != nil {
		t.Errorf("still = %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0700) })
	if err := os.Chmod(dir, 0300); err != nil {
		t.Fatal(err)
	}
	if err := at.still(want).run(); !errors.Is(err, ErrDirUnknown) {
		t.Errorf("still = %v, want ErrDirUnknown", err)
	}
}
