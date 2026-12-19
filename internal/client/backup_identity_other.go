//go:build !unix && !windows

package client

import "os"

func privateBackupIdentity(*os.File, os.FileInfo) bool { return false }
