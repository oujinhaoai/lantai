//go:build linux || darwin

package operations

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/oujinhaoai/lantai/internal/platform/fsutil"
)

func probeDirectory(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestRecoveryPublicationProbeFailures(t *testing.T) {
	for _, tc := range []struct {
		name string
		at   int
		err  error
		want error
	}{
		{"missing_invalid", 1, syscall.EINVAL, ErrRecoveryPublishUnsupported},
		{"missing_unsupported", 1, syscall.ENOTSUP, ErrRecoveryPublishUnsupported},
		{"operation_unsupported", 1, syscall.EOPNOTSUPP, ErrRecoveryPublishUnsupported},
		{"missing_syscall", 1, syscall.ENOSYS, ErrRecoveryPublishUnsupported},
		{"unexpected_conflict", 1, syscall.EEXIST, os.ErrExist},
		{"missing_permission", 1, syscall.EACCES, os.ErrPermission},
		{"missing_full", 1, syscall.ENOSPC, syscall.ENOSPC},
		{"missing_io", 1, syscall.EIO, syscall.EIO},
		{"conflict_unsupported", 2, syscall.EINVAL, ErrRecoveryPublishUnsupported},
		{"conflict_permission", 2, syscall.EPERM, os.ErrPermission},
		{"conflict_quota", 2, syscall.EDQUOT, syscall.EDQUOT},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := probeDirectory(t)
			calls := 0
			err := probeRecoveryPublication(dir, recoveryPackageIO{func(from, to string) error {
				calls++
				if filepath.Dir(from) != dir || filepath.Dir(to) != dir || from == to {
					t.Fatal("not a same-directory publication")
				}
				if _, err := os.Lstat(to); (calls == 1 && !errors.Is(err, os.ErrNotExist)) || (calls == 2 && err != nil) {
					t.Fatal("wrong target state", calls, err)
				}
				if calls == tc.at {
					return &os.LinkError{Op: "publish", Old: from, New: to, Err: tc.err}
				}
				return publishRecoveryPackage(from, to)
			}, fsutil.SyncDir}, (*os.File).Sync)
			if calls != tc.at || !errors.Is(err, tc.want) || !errors.Is(err, tc.err) ||
				errors.Is(err, ErrRecoveryPublishUnsupported) != (tc.want == ErrRecoveryPublishUnsupported) {
				t.Fatalf("calls=%d error=%v", calls, err)
			}
			if entries, e := os.ReadDir(dir); e != nil || len(entries) != 0 {
				t.Fatal("probe litter", entries, e)
			}
		})
	}
}

func TestRecoveryPublicationProbeVerifiesDurabilityAndBothNames(t *testing.T) {
	for _, fault := range []string{"none", "file_sync", "directory_sync", "cleanup_sync", "no_move", "unexpected_success", "changed_target", "changed_contender", "lost_target", "lost_source", "wrong_mode", "ambiguous_move"} {
		t.Run(fault, func(t *testing.T) {
			dir := probeDirectory(t)
			var files, renames, syncs int
			disk := recoveryPackageIO{func(from, to string) error {
				renames++
				if files != 2 {
					t.Fatal("publication preceded file sync")
				}
				if renames == 1 {
					if fault == "no_move" {
						return nil
					}
					if err := publishRecoveryPackage(from, to); err != nil {
						return err
					}
					if fault == "ambiguous_move" {
						return syscall.EIO
					}
					return nil
				}
				if syncs != 1 {
					t.Fatal("missing directory sync")
				}
				var err error
				switch fault {
				case "unexpected_success":
					return nil
				case "changed_target":
					err = os.WriteFile(to, []byte("modified\n"), 0600)
				case "changed_contender":
					err = os.WriteFile(from, []byte("modified!\n"), 0600)
				case "lost_source":
					err = os.Remove(from)
				case "lost_target":
					err = os.Remove(to)
				case "wrong_mode":
					err = os.Chmod(to, 0644)
				default:
					return publishRecoveryPackage(from, to)
				}
				if err != nil {
					t.Fatal(err)
				}
				return syscall.EEXIST
			}, func(path string) error {
				syncs++
				if fault == "directory_sync" && syncs == 1 || fault == "cleanup_sync" && syncs == 2 {
					return syscall.EINVAL
				}
				return fsutil.SyncDir(path)
			}}
			err := probeRecoveryPublication(dir, disk, func(f *os.File) error {
				files++
				st, e := f.Stat()
				if e != nil || st.Size() > 32 || st.Size() == 0 || recoveryExportMetadata(st) != nil {
					t.Fatal("not a small private regular file", e)
				}
				if fault == "file_sync" {
					return syscall.EINVAL
				}
				return f.Sync()
			})
			if (err == nil) != (fault == "none") || errors.Is(err, ErrRecoveryPublishUnsupported) {
				t.Fatal("wrong probe outcome", err)
			}
			switch fault {
			case "no_move", "unexpected_success", "changed_target", "changed_contender", "lost_target", "lost_source":
				if !errors.Is(err, ErrRecoveryPublishUnsafe) {
					t.Fatal("unreliable publication semantics misclassified", err)
				}
			}
			if fault == "none" && (files != 2 || renames != 2 || syncs != 2) ||
				fault == "file_sync" && renames != 0 || fault == "cleanup_sync" && !errors.Is(err, ErrRecoveryProbeCleanup) {
				t.Fatal("wrong boundaries", files, renames, syncs, err)
			}
			if entries, e := os.ReadDir(dir); e != nil || len(entries) != 0 {
				t.Fatal("probe litter", entries, e)
			}
		})
	}
}

func TestRecoveryPublicationProbeRequiresPrivateRealDirectory(t *testing.T) {
	dir := probeDirectory(t)
	alias := filepath.Join(probeDirectory(t), "alias")
	if err := os.Symlink(dir, alias); err != nil {
		t.Fatal(err)
	}
	if err := ProbeRecoveryPublication(alias); !errors.Is(err, ErrRecoveryPublishUnsafe) {
		t.Fatal("followed an alias", err)
	}
	if err := os.Chmod(dir, 0750); err != nil {
		t.Fatal(err)
	}
	if err := ProbeRecoveryPublication(dir); !errors.Is(err, fsutil.ErrInsecurePermissions) {
		t.Fatal("wrote to a shared directory", err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatal(entries, err)
	}
}

func TestRecoveryPublicationProbeIsolatedCleanup(t *testing.T) {
	dir := probeDirectory(t)
	names := []string{".lantai-probe-previous", ".recovery-package-123", "recovery.lantai", "COMPLETE", "manifest.json"}
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0600); err != nil {
			t.Fatal(err)
		}
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if err := ProbeRecoveryPublication(dir); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	var displaced string
	err := probeRecoveryPublication(dir, recoveryPackageIO{func(from, to string) error {
		displaced = from
		if err := os.Rename(from, from+".preserved"); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(from, []byte("foreign"), 0600); err != nil {
			t.Fatal(err)
		}
		return syscall.EIO
	}, fsutil.SyncDir}, (*os.File).Sync)
	if !errors.Is(err, ErrRecoveryProbeCleanup) || !strings.HasPrefix(filepath.Base(displaced), ".lantai-probe-") {
		t.Fatal("replacement went unnoticed", err)
	}
	if got, err := os.ReadFile(displaced); err != nil || string(got) != "foreign" {
		t.Fatal("foreign entry removed", err)
	}
	for _, name := range names {
		if got, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(got) != name {
			t.Fatal("unrelated entry changed", name, err)
		}
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != len(names)+2 {
		t.Fatal(entries, err)
	}
}
