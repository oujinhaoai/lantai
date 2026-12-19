package client

import (
	"os"

	"golang.org/x/sys/windows"
)

func privateBackupIdentity(f *os.File, _ os.FileInfo) bool {
	var info windows.ByHandleFileInformation
	return windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &info) == nil && info.NumberOfLinks == 1
}
