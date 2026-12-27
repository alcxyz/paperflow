package main

import (
	"encoding/xml"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alcxyz/paperflow/internal/powershell"
)

func TestGenerateTask(t *testing.T) {
	definition := generateTask("S-1-5-21-1", `C:\Windows\conhost.exe`, `C:\Program Files\A & B\paperflow.exe`,
		[]string{"--watch", `D:\My scans`, "--config", `C:\q"uote\c.toml`})

	var task struct {
		Command   string `xml:"Actions>Exec>Command"`
		Arguments string `xml:"Actions>Exec>Arguments"`
		UserID    string `xml:"Principals>Principal>UserId"`
	}
	if err := xml.Unmarshal([]byte(definition), &task); err != nil {
		t.Fatal(err)
	}
	want := `--headless "C:\Program Files\A & B\paperflow.exe" watch --watch "D:\My scans" --config C:\q\"uote\c.toml`
	if task.Command != `C:\Windows\conhost.exe` || task.Arguments != want || task.UserID != "S-1-5-21-1" {
		t.Errorf("task = %+v, want arguments %s", task, want)
	}
}

func TestTaskName(t *testing.T) {
	for _, name := range []string{`COMPUTER\anna`, "anna"} {
		if got := taskName(&user.User{Username: name}); got != "paperflow-anna" {
			t.Errorf("taskName(%s) = %q", name, got)
		}
	}
}

// The task really runs, in a session without a visible desktop on CI.
func TestScheduledTask(t *testing.T) {
	// Leave a real installation on this computer alone.
	oldPrefix := taskPrefix
	taskPrefix = "paperflow-test-" + strconv.Itoa(os.Getpid()) + "-"
	t.Cleanup(func() {
		_ = uninstallTask()
		taskPrefix = oldPrefix
	})

	dir := t.TempDir()
	exe := filepath.Join(dir, "with space", "paperflow.exe")
	if out, err := exec.Command("go", "build", "-o", exe, ".").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v: %s", err, out)
	}
	watchFlags := func(inbox string) []string {
		t.Helper()
		watchDir := filepath.Join(dir, inbox)
		if err := os.MkdirAll(watchDir, 0755); err != nil {
			t.Fatal(err)
		}
		return []string{"--config", filepath.Join(dir, "none.toml"), "--watch", watchDir, "--settle-delay", "0s", "--no-notify", "--ingest", "none", "--log-file", watchDir + ".log"}
	}
	waitForLog := func(inbox, text string) {
		t.Helper()
		waitUntil(t, inbox+" logs "+text, func() bool {
			data, _ := os.ReadFile(filepath.Join(dir, inbox+".log"))
			return strings.Contains(string(data), text)
		})
	}
	install := func(inbox string) {
		t.Helper()
		if err := installTask(exe, watchFlags(inbox)); err != nil {
			t.Fatal(err)
		}
		waitForLog(inbox, "watching "+filepath.Join(dir, inbox))
	}
	service := func(command, want string) {
		t.Helper()
		if code, out := capture(t, "", "service", command); code != 0 || !strings.Contains(out, want) {
			t.Errorf("service %s = %d, want %q:\n%s", command, code, want, out)
		}
	}

	install("first inbox")
	scan := filepath.Join(dir, "first inbox", "scan.pdf")
	writeFile(t, scan, "synthetic document")
	waitUntil(t, "the file is sorted", func() bool { return !fileExists(scan) })
	service("status", "Running")

	// Installing again applies the new flags to the running service.
	install("second inbox")
	waitForLog("first inbox", "shutting down")

	current, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	name := taskName(current)

	// Another paperflow cannot run for the same task.
	flags := append(watchFlags("other inbox"), "--stop-event", stopEventName(name))
	if out, err := exec.Command(exe, append([]string{"watch"}, flags...)...).CombinedOutput(); err == nil || !strings.Contains(string(out), "already running") {
		t.Errorf("another paperflow: %v: %s", err, out)
	}

	// "End" in Task Scheduler stops paperflow too, not only the task.
	if _, err := powershell.Run(`Stop-ScheduledTask -TaskPath '\' -TaskName $env:PAPERFLOW_TASK`, "PAPERFLOW_TASK="+name); err != nil {
		t.Fatal(err)
	}
	waitForLog("second inbox", "shutting down")
	service("status", "Last result")

	install("third inbox")
	service("uninstall", "Service uninstalled.")
	waitForLog("third inbox", "shutting down")
	service("status", "Service is not installed.")

	// Uninstalling also stops a paperflow whose task was deleted.
	orphan := exec.Command(exe, append([]string{"watch"}, flags...)...)
	if err := orphan.Start(); err != nil {
		t.Fatal(err)
	}
	waitForLog("other inbox", "watching ")
	service("uninstall", "Service is not installed.")
	if err := orphan.Wait(); err != nil {
		t.Errorf("paperflow without a task: %v", err)
	}
	// Windows does not remove the file of a running program.
	waitUntil(t, "every paperflow has ended", func() bool { return os.Remove(exe) == nil })
}

func waitUntil(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if done() {
			return
		}
	}
	t.Fatalf("timed out waiting until %s", what)
}
