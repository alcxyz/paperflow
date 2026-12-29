//go:build !windows

package fileops

import "syscall"

var renames = map[string]func(src, dst entry, last func() error) error{"renameNew": renameNew, "newIdentity": renameWithNewIdentity, "renameChecked": renameChecked}

func addPipe(files map[string]func(path string) error) {
	files["pipe"] = func(path string) error { return syscall.Mkfifo(path, 0600) }
}
