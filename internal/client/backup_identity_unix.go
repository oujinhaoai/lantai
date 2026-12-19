//go:build unix

package client

import (
	"os"
	"syscall"
)

func privateBackupIdentity(_ *os.File, st os.FileInfo) bool {
	s, ok := st.Sys().(*syscall.Stat_t)
	return ok && s.Nlink == 1 && int(s.Uid) == os.Geteuid() && st.Mode().Perm() == 0600
}
