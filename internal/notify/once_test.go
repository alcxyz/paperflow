package notify

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSendOnce(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	m := &mockSender{}
	// Each call uses a new Notifier, as after a restart.
	restart := func() *Notifier {
		n, _ := newTestNotifier("1s")
		n.stateDir = dir
		n.send = m.send
		return n
	}
	expect := func(step string, want int) {
		t.Helper()
		if got := m.callCount(); got != want {
			t.Errorf("%s: %d notifications so far, want %d", step, got, want)
		}
	}

	settings := []string{"https://paperless.example.com", "synthetic-token"}
	restart().SendOnce("api", settings, "Startup issue", "")
	expect("first failure", 1)
	restart().SendOnce("api", settings, "Startup issue", "")
	expect("failure after a restart", 1)
	restart().SendOnce("watch", []string{"/inbox"}, "Failed to start", "")
	expect("another problem", 2)
	restart().SendOnce("api", []string{settings[0], "other-token"}, "Startup issue", "")
	expect("failure with other settings", 3)
	restart().Resolve("api")
	restart().Resolve("api")
	restart().SendOnce("api", []string{settings[0], "other-token"}, "Startup issue", "")
	expect("failure after a recovery", 4)

	data, err := os.ReadFile(filepath.Join(dir, "notified-api"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "token") {
		t.Error("the state file contains a setting")
	}
}

func TestSendOnce_RepeatsWhenNotDelivered(t *testing.T) {
	n, m := newTestNotifier("1s")
	n.stateDir = t.TempDir()
	n.send = func(string, string, string) error { return errors.New("synthetic failure") }
	n.SendOnce("api", nil, "Startup issue", "")
	n.send = m.send
	n.SendOnce("api", nil, "Startup issue", "")
	if m.callCount() != 1 {
		t.Error("a notification that could not be sent should be tried again")
	}
}

func TestSendOnce_SendsWithoutStateDir(t *testing.T) {
	n, m := newTestNotifier("1s")
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	n.stateDir = filepath.Join(file, "state")
	n.SendOnce("api", nil, "Startup issue", "")
	if m.callCount() != 1 {
		t.Error("an unusable state directory should not suppress the notification")
	}
}

func TestSendOnce_Disabled(t *testing.T) {
	n, m := newTestNotifier("1s")
	n.stateDir = t.TempDir()
	n.enabled = false
	n.SendOnce("api", nil, "Startup issue", "")
	n.enabled = true
	n.SendOnce("api", nil, "Startup issue", "")
	if m.callCount() != 1 {
		t.Error("a disabled notification should not count as sent")
	}
}
