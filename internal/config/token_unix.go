//go:build !windows

package config

import (
	"fmt"
	"os"
)

// CheckTokenAccess describes who can open the token file at path. It returns an
// error when anyone but its owner can.
func CheckTokenAccess(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	perm := info.Mode().Perm()
	if perm&0077 != 0 {
		return "", fmt.Errorf("token file %s has permissions %04o, should be 0600", path, perm)
	}
	return fmt.Sprintf("permissions %04o", perm), nil
}
