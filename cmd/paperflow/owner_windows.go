package main

import (
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

// ownedByCurrentUser reports whether the file at path belongs to the user
// running paperflow. Windows can give files made by an elevated administrator
// to the Administrators group, so the owner the process gives new files is
// accepted too.
func ownedByCurrentUser(path string, _ os.FileInfo) (bool, error) {
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return false, err
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return false, err
	}

	token := windows.GetCurrentProcessToken()
	user, err := token.GetTokenUser()
	if err != nil {
		return false, err
	}
	if owner.Equals(user.User.Sid) {
		return true, nil
	}
	defaultOwner, err := tokenOwner(token)
	if err != nil {
		return false, err
	}
	return owner.Equals(defaultOwner), nil
}

// tokenOwner returns the owner that token gives to the files it creates.
func tokenOwner(token windows.Token) (*windows.SID, error) {
	var size uint32
	err := windows.GetTokenInformation(token, windows.TokenOwner, nil, 0, &size)
	if err != windows.ERROR_INSUFFICIENT_BUFFER {
		return nil, err
	}
	buf := make([]byte, size)
	if err := windows.GetTokenInformation(token, windows.TokenOwner, &buf[0], size, &size); err != nil {
		return nil, err
	}
	// TOKEN_OWNER holds one pointer to a SID stored later in the same buffer.
	owner := *(**windows.SID)(unsafe.Pointer(&buf[0]))
	return owner.Copy()
}
