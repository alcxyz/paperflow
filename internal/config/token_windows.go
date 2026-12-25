package config

import (
	"errors"
	"fmt"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// tokenRights are the rights that let an account read or change a file, or give
// itself the right to.
const tokenRights = windows.FILE_READ_DATA | windows.FILE_WRITE_DATA | windows.FILE_APPEND_DATA |
	windows.WRITE_DAC | windows.WRITE_OWNER |
	windows.GENERIC_READ | windows.GENERIC_WRITE | windows.GENERIC_ALL

// accessAllowedCallbackACE is an allow entry with a condition. It starts with
// the same fields as a plain one.
const accessAllowedCallbackACE = 9

// CheckTokenAccess describes who can open the token file at path. It returns an
// error when any account but the current user, the system and administrators
// can, or owns the file. Those two have access to every user's profile.
func CheckTokenAccess(path string) (string, error) {
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return "", fmt.Errorf("reading the access list of %s: %w", path, err)
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return "", fmt.Errorf("finding the current user: %w", err)
	}
	return checkAccess(path, sd, user.User.Sid)
}

// checkAccess implements CheckTokenAccess for a file with the security
// descriptor sd.
func checkAccess(path string, sd *windows.SECURITY_DESCRIPTOR, user *windows.SID) (string, error) {
	trusted := func(sid *windows.SID) bool {
		return sid.Equals(user) || sid.IsWellKnown(windows.WinLocalSystemSid) ||
			sid.IsWellKnown(windows.WinBuiltinAdministratorsSid)
	}

	dacl, _, err := sd.DACL()
	if err != nil && !errors.Is(err, windows.ERROR_OBJECT_NOT_FOUND) {
		return "", fmt.Errorf("reading the access list of %s: %w", path, err)
	}
	if dacl == nil {
		return "", fmt.Errorf("token file %s is open to everyone, should be limited to you", path)
	}

	// The owner of a file can always change its access list.
	owner, _, err := sd.Owner()
	if err != nil {
		return "", fmt.Errorf("reading the owner of %s: %w", path, err)
	}
	if owner == nil {
		return "", fmt.Errorf("token file %s has no owner, should be limited to you", path)
	}
	if !trusted(owner) {
		return "", fmt.Errorf("token file %s belongs to %s, should be limited to you", path, accountName(owner))
	}

	var others []string
	for i := range uint32(dacl.AceCount) {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil {
			return "", fmt.Errorf("reading the access list of %s: %w", path, err)
		}
		allows := ace.Header.AceType == windows.ACCESS_ALLOWED_ACE_TYPE || ace.Header.AceType == accessAllowedCallbackACE
		if !allows || ace.Header.AceFlags&windows.INHERIT_ONLY_ACE != 0 || ace.Mask&tokenRights == 0 {
			continue
		}
		// The account's SID starts in place of the SidStart field.
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		if trusted(sid) || sid.IsWellKnown(windows.WinCreatorOwnerRightsSid) {
			continue
		}
		others = append(others, accountName(sid))
	}
	if len(others) > 0 {
		return "", fmt.Errorf("token file %s is also open to %s, should be limited to you", path, strings.Join(others, ", "))
	}
	return "limited to you, the system and administrators", nil
}

// accountName returns the name of an account, or its SID if it has none here.
func accountName(sid *windows.SID) string {
	account, domain, _, err := sid.LookupAccount("")
	if err != nil {
		return sid.String()
	}
	if domain == "" {
		return account
	}
	return domain + `\` + account
}
