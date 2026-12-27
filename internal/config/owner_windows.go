//go:build windows

package config

import (
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

// ownedAndPrivate checks that path is owned by the current Windows user and
// that its DACL does not grant write access to Everyone, Users, or
// Authenticated Users.
func ownedAndPrivate(path string, _ os.FileInfo) bool {
	sd, err := windows.GetNamedSecurityInfo(
		path,
		windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION,
	)
	if err != nil || sd == nil {
		return false
	}
	owner, _, err := sd.Owner()
	if err != nil || owner == nil {
		return false
	}
	tu, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil || tu == nil || tu.User.Sid == nil {
		return false
	}
	if !owner.Equals(tu.User.Sid) {
		return false
	}
	dacl, _, err := sd.DACL()
	if err != nil || dacl == nil {
		// A missing or NULL DACL grants full access to everyone.
		return false
	}
	const writeMask = windows.FILE_WRITE_DATA | windows.FILE_APPEND_DATA | windows.GENERIC_WRITE | windows.GENERIC_ALL
	for i := uint32(0); ; i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil {
			break
		}
		if ace == nil || ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
			continue
		}
		if ace.Mask&writeMask == 0 {
			continue
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart)) // #nosec G103 -- Win32 ACCESS_ALLOWED_ACE embeds the SID inline at SidStart
		if sid.IsWellKnown(windows.WinWorldSid) ||
			sid.IsWellKnown(windows.WinBuiltinUsersSid) ||
			sid.IsWellKnown(windows.WinAuthenticatedUserSid) {
			return false
		}
	}
	return true
}
