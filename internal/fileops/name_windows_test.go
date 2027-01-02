package fileops

import (
	"os/exec"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

func TestIsListedByShortName(t *testing.T) {
	const name = "private report.pdf"
	path := filepath.Join(t.TempDir(), name)
	writeFile(t, path, "document")
	long, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]uint16, 1024)
	n, err := windows.GetShortPathName(long, &buf[0], uint32(len(buf)))
	if err != nil {
		t.Fatal(err)
	}
	short := windows.UTF16ToString(buf[:n])
	if filepath.Base(short) == name {
		t.Skip("the volume has no short names")
	}
	if got, err := IsListed(short); err != nil || got {
		t.Errorf("IsListed(%s) = %v, %v", short, got, err)
	}
	if got, err := IsListed(path); err != nil || !got {
		t.Errorf("IsListed(%s) = %v, %v", path, got, err)
	}
}

// A directory can be set to tell case apart.
func TestIsListedInCaseSensitiveDirectory(t *testing.T) {
	dir := t.TempDir()
	if out, err := exec.Command("fsutil", "file", "setCaseSensitiveInfo", dir, "enable").CombinedOutput(); err != nil {
		t.Skipf("fsutil: %v: %s", err, out)
	}
	names := []string{"scan.pdf", "SCAN.pdf", "Scan.pdf"}
	for _, name := range names {
		writeFile(t, filepath.Join(dir, name), name)
	}
	if found := dirNames(t, dir); len(found) != len(names) {
		t.Skipf("the directory has %v", found)
	}
	if got, err := IsListed(filepath.Join(dir, "scan.PDF")); err != nil || got {
		t.Errorf("IsListed(scan.PDF) = %v, %v", got, err)
	}
	for _, name := range names {
		if got, err := IsListed(filepath.Join(dir, name)); err != nil || !got {
			t.Errorf("IsListed(%s) = %v, %v", name, got, err)
		}
	}
}
