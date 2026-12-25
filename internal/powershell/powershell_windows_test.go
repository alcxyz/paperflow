package powershell

import (
	"testing"
)

func TestRun(t *testing.T) {
	value := "$(1+1); 'æøå' \"quoted\" & exit 3"
	out, err := Run("$env:PAPERFLOW_TEST", "PAPERFLOW_TEST="+value)
	if err != nil || out != value {
		t.Errorf("Run = %q, %v; want %q", out, err, value)
	}
	if out, err := Run("Get-Item 'C:\\no such synthetic path'; exit 0"); err == nil {
		t.Errorf("a failing command should stop the script: %q", out)
	}
}
