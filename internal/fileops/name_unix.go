//go:build !windows

package fileops

import (
	"errors"
	"io"
	"slices"
)

// isListed is IsListed for a name in a folder.
func (e entry) isListed() (bool, error) {
	list, err := e.dir.root.Open(".")
	if err != nil {
		return false, err
	}
	defer func() { _ = list.Close() }()
	for {
		names, err := list.Readdirnames(1024)
		if slices.Contains(names, e.name) {
			return true, nil
		}
		if errors.Is(err, io.EOF) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
	}
}
