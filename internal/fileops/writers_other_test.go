//go:build !linux

package fileops

import (
	"os"
	"testing"
)

func platformWriters() []writer { return nil }

func skipOnOverlay(*testing.T) {}

func requireLease(t *testing.T, _ *os.File) { t.Skip("leases unavailable") }
