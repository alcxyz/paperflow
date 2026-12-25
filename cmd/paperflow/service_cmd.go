package main

import (
	"encoding/xml"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/alcxyz/paperflow/internal/config"
)

func runService(opts *options, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: paperflow service [install|uninstall|status]")
	}

	switch args[0] {
	case "install":
		return serviceInstall(opts)
	case "uninstall":
		return serviceUninstall()
	case "status":
		return serviceStatus()
	default:
		return fmt.Errorf("unknown service subcommand: %s", args[0])
	}
}

func serviceInstall(opts *options) error {
	exePath, err := os.Executable()
	if err != nil {
		return fmt.Errorf("finding executable path: %w", err)
	}
	exePath, err = filepath.EvalSymlinks(exePath)
	if err != nil {
		return fmt.Errorf("resolving executable path: %w", err)
	}

	extraFlags := serviceFlags(opts.flags)
	if opts.overrides.DryRun {
		fmt.Println("Installing with --dry-run: the service will only log what it would do.")
	}

	switch runtime.GOOS {
	case "linux":
		return installSystemd(exePath, extraFlags)
	case "darwin":
		return installLaunchd(exePath, extraFlags)
	default:
		return installTask(exePath, extraFlags)
	}
}

// serviceFlags returns the flags set on the command line as arguments for the
// service's watch command. Path flags are made absolute because the service
// does not run in the caller's working directory.
func serviceFlags(fs *flag.FlagSet) []string {
	var args []string
	fs.Visit(func(f *flag.Flag) {
		value := f.Value.String()
		switch f.Name {
		case "version", "v", "stop-event":
			return
		case "watch", "ingest-dir", "ingest-archive-dir", "paperless-token-file", "config", "log-file":
			value = config.AbsPath(value)
		}

		if b, ok := f.Value.(interface{ IsBoolFlag() bool }); ok && b.IsBoolFlag() {
			if value == "true" {
				args = append(args, "--"+f.Name)
			}
			return
		}
		args = append(args, "--"+f.Name, value)
	})
	return args
}

func serviceUninstall() error {
	switch runtime.GOOS {
	case "linux":
		return uninstallSystemd()
	case "darwin":
		return uninstallLaunchd()
	default:
		return uninstallTask()
	}
}

func serviceStatus() error {
	switch runtime.GOOS {
	case "linux":
		return showStatus("systemctl", "--user", "status", "paperflow")
	case "darwin":
		return showStatus("launchctl", "list", launchdLabel)
	default:
		return showTask()
	}
}

// showStatus runs a status command and shows its output. A non-zero exit is not
// an error: it is how these commands report a stopped or missing service.
func showStatus(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	var exitErr *exec.ExitError
	if err := cmd.Run(); err != nil && !errors.As(err, &exitErr) {
		return fmt.Errorf("showing service status: %w", err)
	}
	return nil
}

// runCommand runs a service manager command. The error includes its output.
func runCommand(name string, args ...string) error {
	out, err := exec.Command(name, args...).CombinedOutput()
	if err == nil {
		return nil
	}
	command := strings.Join(append([]string{name}, args...), " ")
	if text := strings.TrimSpace(string(out)); text != "" {
		return fmt.Errorf("%s: %w: %s", command, err, text)
	}
	return fmt.Errorf("%s: %w", command, err)
}

// systemd

const systemdServiceName = "paperflow.service"

func systemdServicePath() string {
	return filepath.Join(config.XDGConfigHome(), "systemd", "user", systemdServiceName)
}

func generateSystemdUnit(exePath string, extraFlags []string) string {
	words := []string{systemdExecArg(exePath), "watch"}
	for _, f := range extraFlags {
		words = append(words, systemdExecArg(f))
	}
	execStart := strings.Join(words, " ")

	// Capture current PATH so the service can find tools like notify-send.
	envLine := ""
	if p := os.Getenv("PATH"); p != "" {
		envLine = "Environment=" + systemdQuote("PATH="+p) + "\n"
	}

	return fmt.Sprintf(`[Unit]
Description=Paperflow document organizer
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
ExecStart=%s
%sRestart=on-failure
RestartSec=5s
StandardOutput=journal
StandardError=journal

[Install]
WantedBy=default.target
`, execStart, envLine)
}

// systemdQuote escapes specifiers in s and quotes it when needed, so systemd
// reads it as a single literal word.
func systemdQuote(s string) string {
	s = strings.ReplaceAll(s, "%", "%%")
	if s != "" && !strings.ContainsAny(s, " \t\n\"'\\;") {
		return s
	}
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(s) + `"`
}

// systemdExecArg quotes an ExecStart argument, where $ also needs escaping.
func systemdExecArg(s string) string {
	return systemdQuote(strings.ReplaceAll(s, "$", "$$"))
}

func installSystemd(exePath string, extraFlags []string) error {
	servicePath := systemdServicePath()

	if err := os.MkdirAll(filepath.Dir(servicePath), 0755); err != nil {
		return fmt.Errorf("creating systemd user directory: %w", err)
	}

	unit := generateSystemdUnit(exePath, extraFlags)
	if err := os.WriteFile(servicePath, []byte(unit), 0644); err != nil {
		return fmt.Errorf("writing service file: %w", err)
	}
	fmt.Printf("Wrote %s\n", servicePath)

	// Reload and enable.
	if err := runCommand("systemctl", "--user", "daemon-reload"); err != nil {
		return err
	}
	if err := runCommand("systemctl", "--user", "enable", "paperflow"); err != nil {
		return err
	}
	// Unlike "enable --now", this also applies new flags to a running service.
	if err := runCommand("systemctl", "--user", "restart", "paperflow"); err != nil {
		return err
	}

	fmt.Println("Service installed and started.")
	fmt.Println("  systemctl --user status paperflow")
	return nil
}

func uninstallSystemd() error {
	servicePath := systemdServicePath()
	if _, err := os.Lstat(servicePath); errors.Is(err, os.ErrNotExist) {
		fmt.Println("Service is not installed.")
		return nil
	}

	if err := runCommand("systemctl", "--user", "disable", "--now", "paperflow"); err != nil {
		return fmt.Errorf("stopping the service, %s is kept: %w", servicePath, err)
	}
	if err := os.Remove(servicePath); err != nil {
		return fmt.Errorf("removing service file: %w", err)
	}
	if err := runCommand("systemctl", "--user", "daemon-reload"); err != nil {
		return fmt.Errorf("service file removed, but systemd was not updated: %w", err)
	}

	fmt.Println("Service uninstalled.")
	return nil
}

// launchd

const launchdLabel = "com.alcxyz.paperflow"

// launchdStopTimeout bounds the wait for launchd to stop the service. launchd
// itself kills a process that has not exited 20 seconds after being told to.
var launchdStopTimeout = 30 * time.Second

func launchdPlistPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Library", "LaunchAgents", launchdLabel+".plist")
}

func generateLaunchdPlist(exePath string, extraFlags []string) string {
	args := []string{exePath, "watch"}
	args = append(args, extraFlags...)

	var argLines strings.Builder
	for _, a := range args {
		fmt.Fprintf(&argLines, "        <string>%s</string>\n", xmlEscape(a))
	}

	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>Label</key>
    <string>%s</string>
    <key>ProgramArguments</key>
    <array>
%s    </array>
    <key>RunAtLoad</key>
    <true/>
    <key>KeepAlive</key>
    <true/>
    <key>StandardOutPath</key>
    <string>/tmp/paperflow.log</string>
    <key>StandardErrorPath</key>
    <string>/tmp/paperflow.err</string>
</dict>
</plist>
`, launchdLabel, argLines.String())
}

func xmlEscape(s string) string {
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

func installLaunchd(exePath string, extraFlags []string) error {
	plistPath := launchdPlistPath()

	if err := os.MkdirAll(filepath.Dir(plistPath), 0755); err != nil {
		return fmt.Errorf("creating LaunchAgents directory: %w", err)
	}

	if err := stopLaunchd(plistPath); err != nil {
		return fmt.Errorf("stopping the installed service, %s is unchanged: %w", plistPath, err)
	}

	plist := generateLaunchdPlist(exePath, extraFlags)
	if err := os.WriteFile(plistPath, []byte(plist), 0644); err != nil {
		return fmt.Errorf("writing plist: %w", err)
	}
	fmt.Printf("Wrote %s\n", plistPath)

	if err := runCommand("launchctl", "load", plistPath); err != nil {
		return err
	}
	// "launchctl load" can fail and still exit with 0.
	loaded, err := launchdLoaded()
	if err != nil {
		return err
	}
	if !loaded {
		return fmt.Errorf("launchd did not load %s. If the service is disabled, run: launchctl enable gui/%d/%s", plistPath, os.Getuid(), launchdLabel)
	}

	fmt.Println("Service installed and started.")
	fmt.Println("  launchctl list com.alcxyz.paperflow")
	return nil
}

func uninstallLaunchd() error {
	plistPath := launchdPlistPath()
	if err := stopLaunchd(plistPath); err != nil {
		return fmt.Errorf("stopping the service, %s is kept: %w", plistPath, err)
	}

	err := os.Remove(plistPath)
	if errors.Is(err, os.ErrNotExist) {
		fmt.Println("Service is not installed.")
		return nil
	}
	if err != nil {
		return fmt.Errorf("removing plist: %w", err)
	}

	fmt.Println("Service uninstalled.")
	return nil
}

// stopLaunchd unloads the service if it is loaded. It asks launchd whether the
// service is gone, since "launchctl unload" can fail and still exit with 0.
func stopLaunchd(plistPath string) error {
	loaded, err := launchdLoaded()
	if err != nil || !loaded {
		return err
	}
	if err := runCommand("launchctl", "unload", plistPath); err != nil {
		return err
	}
	for deadline := time.Now().Add(launchdStopTimeout); ; time.Sleep(100 * time.Millisecond) {
		loaded, err := launchdLoaded()
		if err != nil || !loaded {
			return err
		}
		if time.Now().After(deadline) {
			return errors.New("the service is still loaded after launchctl unload")
		}
	}
}

// launchdLoaded reports whether launchd knows the service. "launchctl list"
// exits with a non-zero status for an unknown label.
func launchdLoaded() (bool, error) {
	err := runCommand("launchctl", "list", launchdLabel)
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return false, nil
	}
	return err == nil, err
}
