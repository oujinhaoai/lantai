//go:build darwin || linux

package client

import (
	"errors"
	"fmt"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// Only the fingerprint leaves this function. No host inode/device numbers are
// written to version metadata. Include change time to catch inode reuse.
func cardIdentity(root *os.Root, file *os.File) (string, error) {
	dir, err := root.Stat(".")
	if err != nil {
		return "", err
	}
	d, ok := dir.Sys().(*syscall.Stat_t)
	var f unix.Stat_t
	if !ok || unix.Fstat(int(file.Fd()), &f) != nil || f.Nlink != 1 || uint64(f.Dev) != uint64(d.Dev) {
		return "", errors.New("client: card files must be single-link originals on the source volume")
	}
	return importSHA(fmt.Appendf(nil, "%d/%d/%d/%d/%d/%d", d.Dev, d.Ino, f.Ino, f.Size, f.Mtim.Nano(), f.Ctim.Nano())), nil
}
