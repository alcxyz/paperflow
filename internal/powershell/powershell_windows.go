// Package powershell runs scripts in Windows PowerShell, which every supported
// Windows version includes. It gives access to Windows features that have no
// simple API for Go programs.
package powershell

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

// timeout bounds a script, since a shutdown can wait for one.
const timeout = time.Minute

// Run runs script without opening a window and returns its output. A script
// stops at its first error. Pass values as environment variables in env, in the
// form "NAME=value": text inserted into a script could run as code.
func Run(script string, env ...string) (string, error) {
	system, err := windows.GetSystemDirectory()
	if err != nil {
		return "", err
	}
	// Use the full path, so PATH cannot substitute another program.
	exe := filepath.Join(system, "WindowsPowerShell", "v1.0", "powershell.exe")
	const setup = "$ErrorActionPreference = 'Stop'; $ProgressPreference = 'SilentlyContinue'; [Console]::OutputEncoding = [Text.Encoding]::UTF8\n"

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "-NoLogo", "-NoProfile", "-NonInteractive", "-Command", setup+script)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.CombinedOutput()
	text := strings.TrimSpace(string(out))
	if err != nil {
		return "", fmt.Errorf("powershell: %w: %s", err, text)
	}
	return text, nil
}
