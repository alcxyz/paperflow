package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/alcxyz/paperflow/internal/config"
)

// isolate points the home and config directories at an empty directory and
// returns it.
func isolate(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	return home
}

// capture runs the command line and returns its exit code and combined output.
func capture(t *testing.T, stdin string, args ...string) (int, string) {
	t.Helper()
	dir := t.TempDir()
	in := filepath.Join(dir, "in")
	writeFile(t, in, stdin)
	input, err := os.Open(in)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = input.Close() }()
	output, err := os.Create(filepath.Join(dir, "out"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = output.Close() }()

	oldIn, oldOut, oldErr := os.Stdin, os.Stdout, os.Stderr
	os.Stdin, os.Stdout, os.Stderr = input, output, output
	defer func() { os.Stdin, os.Stdout, os.Stderr = oldIn, oldOut, oldErr }()
	code := run(args)

	data, err := os.ReadFile(output.Name())
	if err != nil {
		t.Fatal(err)
	}
	return code, string(data)
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func fileExists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func TestRunInit(t *testing.T) {
	tests := []struct {
		name, input string
		wantCode    int
		wantOutput  string
	}{
		{"defaults", "\n\n", 0, "Setup complete"},
		{"directory with archive", "~/in\ndirectory\n~/consume\ny\n\n\n", 0, "Setup complete"},
		{"invalid method", "\nftp\n", 1, "invalid ingestion method: ftp"},
		{"api without url", "\napi\n\n", 1, "paperless URL is required"},
		{"api without token", "\napi\nhttps://paperless.example.com\n\n", 1, "API token is required"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isolate(t)
			code, out := capture(t, tt.input, "init")
			if code != tt.wantCode || !strings.Contains(out, tt.wantOutput) {
				t.Errorf("init = %d, want %d and %q:\n%s", code, tt.wantCode, tt.wantOutput, out)
			}
			path := config.DefaultConfigPath()
			if fileExists(path) != (tt.wantCode == 0) {
				t.Errorf("config file written = %t", fileExists(path))
			}
			if tt.wantCode != 0 {
				return
			}
			cfg, err := config.LoadConfig(path, config.Overrides{})
			if err != nil {
				t.Fatalf("written config does not load: %v", err)
			}
			if err := cfg.Check(); err != nil {
				t.Errorf("written config is invalid: %v", err)
			}
		})
	}
}

func TestRunInitKeepsExistingConfig(t *testing.T) {
	isolate(t)
	path := config.DefaultConfigPath()
	writeFile(t, path, "# mine\n")
	if code, out := capture(t, "n\n", "init"); code != 0 || !strings.Contains(out, "Aborted") {
		t.Errorf("init = %d:\n%s", code, out)
	}
	if data, _ := os.ReadFile(path); string(data) != "# mine\n" {
		t.Errorf("config was changed to %q", data)
	}
}

func TestRunInitReportsWriteFailure(t *testing.T) {
	home := isolate(t)
	writeFile(t, filepath.Join(home, ".config"), "a file where the directory should be")
	if code, out := capture(t, "\n\n", "init"); code != 1 || !strings.Contains(out, "creating config directory") {
		t.Errorf("init = %d:\n%s", code, out)
	}
}

func TestRunValidate(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Token synthetic" {
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	defer server.Close()
	home := isolate(t)
	inbox := filepath.Join(home, "inbox")
	if err := os.Mkdir(inbox, 0755); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(home, "missing")
	token := filepath.Join(home, "token")
	writeFile(t, token, "synthetic\n")
	badToken := filepath.Join(home, "bad-token")
	writeFile(t, badToken, "wrong\n")
	badConfig := filepath.Join(home, "bad.toml")
	writeFile(t, badConfig, "watch_dir = [")

	tests := []struct {
		name       string
		args       []string
		wantCode   int
		wantOutput string
	}{
		{"sorting only", []string{"--watch", inbox}, 0, "Validation passed"},
		{"missing watch dir", []string{"--watch", missing}, 1, missing + " does not exist"},
		{"invalid setting", []string{"--watch", inbox, "--settle-delay", "soon"}, 1, "settle_delay"},
		{"unreadable config", []string{"--config", badConfig}, 1, "parsing config"},
		{"missing ingest dir", []string{"--watch", inbox, "--ingest", "directory", "--ingest-dir", missing}, 1, "ingest_dir"},
		{"api", []string{"--watch", inbox, "--ingest", "api", "--paperless-url", server.URL, "--paperless-token-file", token}, 0, "authenticated"},
		{"api with bad token", []string{"--watch", inbox, "--ingest", "api", "--paperless-url", server.URL, "--paperless-token-file", badToken}, 1, "authentication failed"},
		{"api without token", []string{"--watch", inbox, "--ingest", "api", "--paperless-url", server.URL, "--paperless-token-file", missing}, 1, "no Paperless API token"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			code, out := capture(t, "", append([]string{"validate"}, tt.args...)...)
			if code != tt.wantCode || !strings.Contains(out, tt.wantOutput) {
				t.Errorf("validate = %d, want %d and %q:\n%s", code, tt.wantCode, tt.wantOutput, out)
			}
		})
	}
}

func TestRunRejectsInvalidUsage(t *testing.T) {
	isolate(t)
	for _, tt := range []struct {
		args []string
		want int
	}{
		{nil, 1},
		{[]string{"frobnicate"}, 1},
		{[]string{"--frobnicate"}, 2},
		{[]string{"service"}, 1},
		{[]string{"service", "frobnicate"}, 1},
		{[]string{"watch", "--ingest", "ftp"}, 1},
	} {
		if code, out := capture(t, "", tt.args...); code != tt.want {
			t.Errorf("run(%q) = %d, want %d:\n%s", tt.args, code, tt.want, out)
		}
	}
}

// fakeCommand puts a shell script called name on an otherwise unchanged PATH.
// It logs its arguments to the returned file and then runs body.
func fakeCommand(t *testing.T, name, body string) string {
	t.Helper()
	sh, err := exec.LookPath("sh")
	if err != nil || runtime.GOOS == "windows" {
		t.Skip("needs a POSIX shell")
	}
	dir := t.TempDir()
	log := filepath.Join(dir, "log")
	script := "#!" + sh + "\necho \"$*\" >>'" + log + "'\n" + body + "\n"
	if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return log
}

func readLog(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestSystemdInstallAndUninstall(t *testing.T) {
	isolate(t)
	log := fakeCommand(t, "systemctl", "")
	path := systemdServicePath()

	if err := installSystemd("/opt/paperflow", []string{"--dry-run"}); err != nil {
		t.Fatalf("install: %v", err)
	}
	if unit := readLog(t, path); !strings.Contains(unit, "ExecStart=/opt/paperflow watch --dry-run\n") {
		t.Errorf("unexpected unit:\n%s", unit)
	}
	if err := uninstallSystemd(); err != nil {
		t.Fatalf("uninstall: %v", err)
	}
	if fileExists(path) {
		t.Error("service file was left behind")
	}
	want := "--user daemon-reload\n--user enable paperflow\n--user restart paperflow\n--user disable --now paperflow\n--user daemon-reload\n"
	if got := readLog(t, log); got != want {
		t.Errorf("systemctl calls:\n%swant:\n%s", got, want)
	}

	// A second uninstall has nothing to do.
	if err := uninstallSystemd(); err != nil {
		t.Errorf("uninstall without a service: %v", err)
	}
}

func TestSystemdFailuresAreReported(t *testing.T) {
	tests := []struct {
		name, failing string
		run           func() error
		wantFile      bool
	}{
		{"install reload", "daemon-reload", func() error { return installSystemd("/opt/paperflow", nil) }, true},
		{"install enable", "enable", func() error { return installSystemd("/opt/paperflow", nil) }, true},
		{"install restart", "restart", func() error { return installSystemd("/opt/paperflow", nil) }, true},
		{"uninstall stop", "disable", uninstallSystemd, true},
		{"uninstall reload", "daemon-reload", uninstallSystemd, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isolate(t)
			path := systemdServicePath()
			writeFile(t, path, "[Service]\n")
			fakeCommand(t, "systemctl", "case \"$*\" in *"+tt.failing+"*) echo synthetic failure >&2; exit 4;; esac")

			err := tt.run()
			if err == nil || !strings.Contains(err.Error(), tt.failing) || !strings.Contains(err.Error(), "synthetic failure") {
				t.Errorf("error = %v, want the failed command and its output", err)
			}
			if fileExists(path) != tt.wantFile {
				t.Errorf("service file exists = %t, want %t", fileExists(path), tt.wantFile)
			}
		})
	}
}

// launchctl keeps its loaded state in $HOME/loaded. unload and load change it.
const fakeLaunchctl = `case "$1" in
list) test -e "$HOME/loaded" || exit 113;;
load) touch "$HOME/loaded";;
unload) rm "$HOME/loaded";;
esac`

func TestLaunchdInstallAndUninstall(t *testing.T) {
	home := isolate(t)
	fakeCommand(t, "launchctl", fakeLaunchctl)
	path := launchdPlistPath()

	for range 2 { // The second installation replaces the running service.
		if err := installLaunchd("/opt/paperflow", nil); err != nil {
			t.Fatalf("install: %v", err)
		}
	}
	if !fileExists(path) || !fileExists(filepath.Join(home, "loaded")) {
		t.Error("service was not installed and loaded")
	}
	for range 2 { // The second removal has nothing to do.
		if err := uninstallLaunchd(); err != nil {
			t.Fatalf("uninstall: %v", err)
		}
	}
	if fileExists(path) || fileExists(filepath.Join(home, "loaded")) {
		t.Error("service was left behind")
	}
}

func TestLaunchdInstallReportsFailedLoad(t *testing.T) {
	isolate(t)
	// The load of a disabled service reports the problem but exits with 0.
	fakeCommand(t, "launchctl", `test "$1" != list || exit 113; echo synthetic failure`)
	if err := installLaunchd("/opt/paperflow", nil); err == nil || !strings.Contains(err.Error(), "did not load") {
		t.Errorf("install = %v, want an error", err)
	}
}

func TestLaunchdStopFailureKeepsDefinition(t *testing.T) {
	old := launchdStopTimeout
	launchdStopTimeout = 0
	t.Cleanup(func() { launchdStopTimeout = old })

	scripts := map[string]string{
		"unload fails":             `test "$1" != unload || { echo synthetic failure; exit 5; }`,
		"unload fails with exit 0": `test "$1" != unload || echo synthetic failure`,
	}
	for name, script := range scripts {
		t.Run(name, func(t *testing.T) {
			isolate(t)
			fakeCommand(t, "launchctl", script)
			path := launchdPlistPath()
			writeFile(t, path, "original")

			if err := uninstallLaunchd(); err == nil {
				t.Error("uninstall should report that the service was not stopped")
			}
			if err := installLaunchd("/opt/paperflow", nil); err == nil {
				t.Error("install should report that the old service was not stopped")
			}
			if got := readLog(t, path); got != "original" {
				t.Errorf("definition was changed to %q", got)
			}
		})
	}
}

func TestLaunchdWaitsForServiceToStop(t *testing.T) {
	old := launchdStopTimeout
	launchdStopTimeout = 10 * time.Second
	t.Cleanup(func() { launchdStopTimeout = old })

	isolate(t)
	// The service disappears from the second check after the unload.
	fakeCommand(t, "launchctl", `case "$1" in
unload) touch "$HOME/stopping";;
list) test ! -e "$HOME/stopped" || exit 113
  test ! -e "$HOME/stopping" || touch "$HOME/stopped";;
esac`)
	writeFile(t, launchdPlistPath(), "original")
	if err := uninstallLaunchd(); err != nil {
		t.Errorf("uninstall: %v", err)
	}
}

func TestShowStatus(t *testing.T) {
	fakeCommand(t, "synthetic-status", "exit 3")
	if err := showStatus("synthetic-status"); err != nil {
		t.Errorf("a stopped service is not an error: %v", err)
	}
	if err := showStatus("synthetic-missing-command"); err == nil {
		t.Error("a missing service manager should be reported")
	}
}

func TestRunServiceInstallsWithFlags(t *testing.T) {
	isolate(t)
	fakeCommand(t, "systemctl", "")
	fakeCommand(t, "launchctl", fakeLaunchctl)
	paths := map[string]string{"linux": systemdServicePath(), "darwin": launchdPlistPath()}
	path, ok := paths[runtime.GOOS]
	if !ok {
		t.Skipf("no service support on %s", runtime.GOOS)
	}

	code, out := capture(t, "", "service", "install", "--dry-run", "--watch", "/synthetic/inbox")
	if code != 0 || !strings.Contains(out, "only log what it would do") {
		t.Errorf("service install = %d:\n%s", code, out)
	}
	definition := readLog(t, path)
	for _, want := range []string{"watch", "--dry-run", "/synthetic/inbox"} {
		if !strings.Contains(definition, want) {
			t.Errorf("service definition lacks %q:\n%s", want, definition)
		}
	}
	if code, out := capture(t, "", "service", "status"); code != 0 {
		t.Errorf("service status = %d:\n%s", code, out)
	}
	if code, out := capture(t, "", "service", "uninstall"); code != 0 || fileExists(path) {
		t.Errorf("service uninstall = %d:\n%s", code, out)
	}
}

func TestRunServiceReportsFailure(t *testing.T) {
	isolate(t)
	fakeCommand(t, "systemctl", "echo synthetic failure; exit 1")
	fakeCommand(t, "launchctl", `test "$1" = list || { echo synthetic failure; exit 1; }`)
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skipf("no service support on %s", runtime.GOOS)
	}
	if code, out := capture(t, "", "service", "install"); code != 1 || !strings.Contains(out, "synthetic failure") {
		t.Errorf("service install = %d:\n%s", code, out)
	}
}
