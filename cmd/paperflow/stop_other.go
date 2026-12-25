//go:build !windows

package main

import "errors"

func onStopEvent(string, func()) error {
	return errors.New("--stop-event works only on Windows")
}
