package notify

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
)

// SendOnce sends a notification about a lasting problem unless it was already
// sent for the same problem and settings, also by an earlier process. A service
// manager restarts paperflow every few seconds while such a problem lasts.
// Resolve ends the problem. Only a hash of settings is stored.
func (n *Notifier) SendOnce(problem string, settings []string, title, body string) {
	if !n.enabled {
		return
	}

	sum := sha256.Sum256([]byte(strings.Join(settings, "\x00")))
	mark := hex.EncodeToString(sum[:])
	path := n.markPath(problem)
	if stored, err := os.ReadFile(path); err == nil && string(stored) == mark {
		log.Printf("notification not repeated: %s", title)
		return
	}

	// Without a mark the notification is sent again after a restart, which is
	// better than never.
	if err := n.send(n.appName, title, body); err != nil {
		log.Printf("notification error: %v", err)
		return
	}
	if err := os.MkdirAll(n.stateDir, 0700); err != nil {
		log.Printf("remembering notification: %v", err)
		return
	}
	if err := os.WriteFile(path, []byte(mark), 0600); err != nil {
		log.Printf("remembering notification: %v", err)
	}
}

// Resolve records that problem is over, so SendOnce reports it when it returns.
func (n *Notifier) Resolve(problem string) {
	if err := os.Remove(n.markPath(problem)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Printf("clearing notification state: %v", err)
	}
}

func (n *Notifier) markPath(problem string) string {
	return filepath.Join(n.stateDir, "notified-"+problem)
}
