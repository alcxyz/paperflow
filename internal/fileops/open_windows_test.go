package fileops

import (
	"errors"
	"os"
	"path/filepath"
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
