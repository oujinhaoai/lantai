package operations

import (
	"crypto/rand"
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"github.com/oujinhaoai/lantai/internal/platform/fsutil"
)

var (
	ErrRecoveryPublishUnsupported = errors.New("exclusive recovery publication unsupported")
	ErrRecoveryPublishUnsafe      = errors.New("exclusive recovery publication invariant failed")
	ErrRecoveryProbeCleanup       = errors.New("recovery publication probe cleanup failed")
)

// Only classify EINVAL from the actual same-directory exclusive publication.
// It says nothing about support when returned by open, write or fsync.
func recoveryPublishError(err error) error {
	switch {
	case errors.Is(err, syscall.EINVAL), errors.Is(err, syscall.ENOTSUP), errors.Is(err, syscall.EOPNOTSUPP), errors.Is(err, syscall.ENOSYS),
		errors.Is(err, syscall.EXDEV), errors.Is(err, fsutil.ErrUnsupported):
		return errors.Join(ErrRecoveryPublishUnsupported, err)
	default:
		return err
	}
}

// ProbeRecoveryPublication exercises the package publisher in the private
// directory selected by the online controller. It never touches package or
// staging names. A successful probe cannot replace final package verification.
func ProbeRecoveryPublication(dir string) error {
	return probeRecoveryPublication(dir, recoveryPackageIO{publishRecoveryPackage, fsutil.SyncDir}, (*os.File).Sync)
}

func probeRecoveryPublication(dir string, disk recoveryPackageIO, syncFile func(*os.File) error) (result error) {
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return err
	}
	if !filepath.IsAbs(dir) || resolved != dir {
		return ErrRecoveryPublishUnsafe
	}
	if err = fsutil.CheckPrivate(dir); err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	opened, err := root.Stat(".")
	if err != nil {
		return err
	}
	checkDir := func() error {
		st, err := os.Lstat(dir)
		if err != nil {
			return err
		}
		if !os.SameFile(st, opened) {
			return ErrRecoveryPublishUnsafe
		}
		return fsutil.CheckPrivate(dir)
	}

	// On an ambiguous error the rename may already have happened. Only unlink
	// our own inodes, through the original directory, even if a name was reused.
	var first, second publicationProbeFile
	target := ".lantai-probe-" + rand.Text()
	defer func() {
		var cleanup error
		for _, name := range []string{first.name, second.name, target} {
			if name == "" {
				continue
			}
			st, e := root.Lstat(name)
			if errors.Is(e, os.ErrNotExist) {
				continue
			}
			if e == nil && (os.SameFile(st, first.info) || os.SameFile(st, second.info)) {
				e = root.Remove(name)
			} else if e == nil {
				e = ErrRecoveryPublishUnsafe
			}
			cleanup = errors.Join(cleanup, e)
		}
		if e := checkDir(); e != nil {
			cleanup = errors.Join(cleanup, e)
		} else {
			cleanup = errors.Join(cleanup, disk.syncDir(dir))
		}
		if cleanup != nil {
			result = errors.Join(result, ErrRecoveryProbeCleanup, cleanup)
		}
	}()
	if err = checkDir(); err != nil {
		return err
	}
	if err = first.create(dir, "original\n", syncFile); err != nil {
		return err
	}
	if err = second.create(dir, "contender\n", syncFile); err != nil {
		return err
	}
	if err = first.verify(root, first.name); err != nil {
		return err
	}
	if err = second.verify(root, second.name); err != nil {
		return err
	}
	if _, err = root.Lstat(target); !errors.Is(err, os.ErrNotExist) {
		if err == nil {
			return ErrRecoveryPublishUnsafe
		}
		return err
	}
	final := filepath.Join(dir, target)
	if err = checkDir(); err != nil {
		return err
	}
	if err = disk.publish(filepath.Join(dir, first.name), final); err != nil {
		return recoveryPublishError(err)
	}
	if err = disk.syncDir(dir); err != nil {
		return err
	}
	if _, err = root.Lstat(first.name); !errors.Is(err, os.ErrNotExist) {
		return errors.Join(ErrRecoveryPublishUnsafe, err)
	}
	if err = first.verify(root, target); err != nil {
		return err
	}
	if err = checkDir(); err != nil {
		return err
	}
	err = disk.publish(filepath.Join(dir, second.name), final)
	if !errors.Is(err, os.ErrExist) {
		if err == nil {
			return ErrRecoveryPublishUnsafe
		}
		return recoveryPublishError(err)
	}
	// EEXIST alone is insufficient. Check both identities and both payloads.
	return errors.Join(first.verify(root, target), second.verify(root, second.name))
}

type publicationProbeFile struct {
	name, contents string
	info           os.FileInfo
}

func (p *publicationProbeFile) create(dir, contents string, syncFile func(*os.File) error) error {
	f, err := fsutil.CreatePrivateTemp(dir, ".lantai-probe-")
	if err != nil {
		return err
	}
	p.name, p.contents = filepath.Base(f.Name()), contents
	if p.info, err = f.Stat(); err == nil {
		_, err = f.WriteString(contents)
	}
	if err == nil {
		err = syncFile(f)
	}
	return errors.Join(err, f.Close())
}

func (p publicationProbeFile) verify(root *os.Root, name string) error {
	st, err := root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return ErrRecoveryPublishUnsafe
	}
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() || !os.SameFile(p.info, st) {
		return ErrRecoveryPublishUnsafe
	}
	if err = fsutil.CheckPrivateFile(filepath.Join(root.Name(), name)); err != nil {
		return err
	}
	f, err := root.OpenFile(name, os.O_RDONLY|recoveryExportOpenFlags, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err = f.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(p.info, st) {
		return ErrRecoveryPublishUnsafe
	}
	if err = recoveryExportMetadata(st); err != nil {
		return err
	}
	raw, err := io.ReadAll(io.LimitReader(f, int64(len(p.contents)+1)))
	if err != nil {
		return err
	}
	if string(raw) != p.contents {
		return ErrRecoveryPublishUnsafe
	}
	return nil
}
