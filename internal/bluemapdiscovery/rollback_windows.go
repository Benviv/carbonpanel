// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package bluemapdiscovery

import (
	"errors"
	"os"
	"path"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Windows permits a directory to replace a regular-file rename target. Open
// the live entry as a non-directory and move that exact handle instead. Both
// parent handles come from the confined root, and the final source component
// is opened without following a reparse point.
func renameManagedRegularFile(root *os.Root, live, quarantine string) error {
	if path.Base(quarantine) != managedQuarantineEntry {
		return os.ErrInvalid
	}
	parent, err := root.Open(path.Dir(live))
	if err != nil {
		return err
	}
	defer func() { _ = parent.Close() }()
	private, err := root.Open(path.Dir(quarantine))
	if err != nil {
		return err
	}
	defer func() { _ = private.Close() }()
	name, err := windows.NewNTUnicodeString(path.Base(live))
	if err != nil {
		return err
	}
	attrs := windows.OBJECT_ATTRIBUTES{
		RootDirectory: windows.Handle(parent.Fd()),
		ObjectName:    name,
		Attributes:    windows.OBJ_CASE_INSENSITIVE,
	}
	attrs.Length = uint32(unsafe.Sizeof(attrs))
	var file windows.Handle
	var status windows.IO_STATUS_BLOCK
	err = windows.NtCreateFile(&file, windows.DELETE|windows.SYNCHRONIZE, &attrs, &status, nil, 0,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, windows.FILE_OPEN,
		windows.FILE_NON_DIRECTORY_FILE|windows.FILE_OPEN_REPARSE_POINT|windows.FILE_SYNCHRONOUS_IO_NONALERT, 0, 0)
	if err != nil {
		return managedRenameError(err)
	}
	defer func() { _ = windows.CloseHandle(file) }()

	// FILE_RENAME_INFORMATION with room for the fixed UTF-16 quarantine name.
	var rename struct {
		ReplaceIfExists uint8
		RootDirectory   windows.Handle
		FileNameLength  uint32
		FileName        [len(managedQuarantineEntry) + 1]uint16
	}
	rename.ReplaceIfExists = 1
	rename.RootDirectory = windows.Handle(private.Fd())
	rename.FileNameLength = uint32(2 * len(managedQuarantineEntry))
	for i := range managedQuarantineEntry {
		rename.FileName[i] = uint16(managedQuarantineEntry[i])
	}
	return managedRenameError(windows.NtSetInformationFile(file, &status, (*byte)(unsafe.Pointer(&rename)),
		uint32(unsafe.Sizeof(rename)), windows.FileRenameInformation))
}

func managedRenameError(err error) error {
	var status windows.NTStatus
	if errors.As(err, &status) {
		return status.Errno()
	}
	return err
}
