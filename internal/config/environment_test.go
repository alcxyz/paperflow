package config

import (
	"os"
	"strings"
	"testing"
)

// The settings of whoever runs the tests, and above all their token, must not
// get into them.
func TestMain(m *testing.M) {
	for _, setting := range os.Environ() {
		if name, _, _ := strings.Cut(setting, "="); strings.HasPrefix(strings.ToUpper(name), "PAPERFLOW_") {
			_ = os.Unsetenv(name)
		}
	}
	dir, err := os.MkdirTemp("", "paperflow-test-")
	if err != nil {
		panic(err)
	}
	_ = os.Setenv("XDG_CONFIG_HOME", dir)
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}
