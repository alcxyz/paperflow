package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

func TestCheckTokenAccess(t *testing.T) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	me := "(A;;FA;;;" + user.User.Sid.String() + ")"

	tests := []struct {
		name string
		dacl string
		open bool
	}{
		{"user only", me, false},
		{"user, system and administrators", me + "(A;;FA;;;SY)(A;;FA;;;BA)", false},
		{"everyone reads", me + "(A;;FR;;;WD)", true},
		{"everyone writes", me + "(A;;FW;;;WD)", true},
		{"everyone changes access", me + "(A;;WD;;;WD)", true},
		{"everyone sees attributes", me + "(A;;0x80;;;WD)", false},
		{"everyone is denied", "(D;;FR;;;BG)" + me, false},
		{"no access list", "NO_ACCESS_CONTROL", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "token")
			if err := os.WriteFile(path, []byte("synthetic"), 0600); err != nil {
				t.Fatal(err)
			}
			setDACL(t, path, tt.dacl)
			description, err := CheckTokenAccess(path)
			if (err != nil) != tt.open {
				t.Errorf("CheckTokenAccess = %q, %v; want open = %t", description, err, tt.open)
			}
			if err != nil && !strings.Contains(err.Error(), "should be limited to you") {
				t.Errorf("unexpected error: %v", err)
			}
		})
	}
}

func TestCheckAccessOwner(t *testing.T) {
	user, err := windows.StringToSid("S-1-5-21-1-2-3-1001")
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name    string
		owner   string
		wantErr bool
	}{
		{"user", "O:" + user.String(), false},
		{"administrators", "O:BA", false},
		{"system", "O:SY", false},
		{"another user", "O:S-1-5-21-1-2-3-1002", true},
		{"none", "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// OW stands for the owner, whoever that is.
			sd, err := windows.SecurityDescriptorFromString(tt.owner + "D:P(A;;FA;;;" + user.String() + ")(A;;FA;;;OW)")
			if err != nil {
				t.Fatal(err)
			}
			if description, err := checkAccess("token", sd, user); (err != nil) != tt.wantErr {
				t.Errorf("checkAccess = %q, %v; want error = %t", description, err, tt.wantErr)
			}
		})
	}
}

func setDACL(t *testing.T, path, entries string) {
	t.Helper()
	sd, err := windows.SecurityDescriptorFromString("D:P" + entries)
	if err != nil {
		t.Fatal(err)
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		t.Fatal(err)
	}
	info := windows.SECURITY_INFORMATION(windows.DACL_SECURITY_INFORMATION | windows.PROTECTED_DACL_SECURITY_INFORMATION)
	if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, info, nil, nil, dacl, nil); err != nil {
		t.Fatal(err)
	}
}
