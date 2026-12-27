package fileops

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
