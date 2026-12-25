//go:build !windows

package main

import (
	"fmt"
	"runtime"
)

func installTask(string, []string) error { return errNoService() }

func uninstallTask() error { return errNoService() }

func showTask() error { return errNoService() }

func errNoService() error {
	return fmt.Errorf("service commands are not supported on %s", runtime.GOOS)
}
