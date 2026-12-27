//go:build !linux

package fileops

import (
	"os"
	"runtime"
)

// writeBlock has no effect here. On Windows, Open already keeps writers out.
// macOS has no way to do so.
type writeBlock struct{}

var useLeases = false

func blockWriters(*os.File) (writeBlock, error) { return writeBlock{}, nil }

func (writeBlock) check() error { return nil }

func (writeBlock) held() bool { return runtime.GOOS == "windows" }

func (writeBlock) release() {}
