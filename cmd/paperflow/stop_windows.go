package main

import (
	"errors"
	"fmt"
	"log"

	"golang.org/x/sys/windows"
)

// onStopEvent calls stop when the named event is set or the parent process
// ends. Ending a scheduled task gives its program no signal: it only ends the
// conhost that started paperflow. The service commands set the event instead.
//
// The event exists as long as paperflow runs, which shows them when it has
// finished. It is an error if another paperflow already has it.
func onStopEvent(name string, stop func()) error {
	path, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return err
	}
	parent, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(windows.Getppid()))
	if err != nil {
		return fmt.Errorf("opening parent process: %w", err)
	}
	const manualReset, initialState = 0, 0
	event, err := windows.CreateEvent(nil, manualReset, initialState, path)
	if errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		_ = windows.CloseHandle(event)
		_ = windows.CloseHandle(parent)
		return errors.New("paperflow is already running for this scheduled task")
	}
	if err != nil {
		_ = windows.CloseHandle(parent)
		return fmt.Errorf("creating stop event: %w", err)
	}
	go func() {
		if _, err := windows.WaitForMultipleObjects([]windows.Handle{event, parent}, false, windows.INFINITE); err != nil {
			log.Printf("waiting for stop event: %v", err)
			return
		}
		stop()
	}()
	return nil
}
