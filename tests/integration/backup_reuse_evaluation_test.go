package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/oujinhaoai/lantai/internal/application"
	"github.com/oujinhaoai/lantai/internal/identity"
	"github.com/oujinhaoai/lantai/internal/operations"
	"github.com/oujinhaoai/lantai/internal/storage"
	"github.com/oujinhaoai/lantai/internal/storage/transfer"
)

func TestVerifiedBackupReuseEvaluationAndIndependentRestore(t *testing.T) {
	e := newEnv(t, storage.Config{}, transfer.Limits{})
	e.setRole(e.admin.Context.PrincipalID, identity.RoleOwner, true)
	rights := rightsOwned()
	unchanged := []byte("synthetic unchanged backup object")
	e.ingest(e.admin.Context, "backup-evaluation/unchanged", unchanged, *rights)
	app := reopenApplication(t, e)
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	base, candidate := filepath.Join(dir, "base"), filepath.Join(dir, "candidate")
	first, err := app.Backup(t.Context(), operations.BackupOptions{Destination: base})
	if err != nil || first.RecoveryPackage == nil {
		t.Fatal("baseline complete backup", err)
	}
	e.clk.Advance(time.Minute)
	added := []byte("synthetic later backup object")
	e.ingest(e.admin.Context, "backup-evaluation/added", added, *rights)
	second, err := app.Backup(t.Context(), operations.BackupOptions{Destination: candidate})
	if err != nil || second.RecoveryPackage == nil {
		t.Fatal("candidate complete backup", err)
	}
	p1, p2 := operations.RecoveryPackagePath(base), operations.RecoveryPackagePath(candidate)
	result, err := operations.EvaluateBackupReuse(t.Context(), p1, p2)
	if err != nil {
		t.Fatal(err)
	}
	if result.Baseline.BackupID != first.BackupID || result.Candidate.BackupID != second.BackupID ||
		result.Mode != "estimate_only" || !result.FullBackupStillRequired || result.IndependentRestoreVerified ||
		result.IdenticalBlobCount < 1 || result.IdenticalBlobBytes < int64(len(unchanged)) || result.NewBlobCount < 1 ||
		result.NewBlobBytes < int64(len(added)) || result.IdenticalBlobBytes+result.NewBlobBytes != result.Candidate.BlobBytes ||
		result.CandidateNonReusablePayloadBytes != result.Candidate.PayloadBytes-result.IdenticalBlobBytes {
		t.Fatal("invalid reuse estimate", result)
	}
	raw, _ := json.Marshal(result)
	for _, secret := range []string{shaOf(unchanged), shaOf(added), "master-key", "blobs/", "snapshot/", base, candidate, string(first.KeyID)} {
		if strings.Contains(string(raw), secret) {
			t.Fatal("aggregate leaked private inventory details")
		}
	}
	legacy, err := operations.EvaluateBackupReuse(t.Context(), base, candidate)
	if err != nil || legacy.Baseline.Format != "snapshot_v1" || legacy.IdenticalBlobBytes != result.IdenticalBlobBytes || legacy.NewBlobBytes != result.NewBlobBytes {
		t.Fatal("legacy compatibility", legacy, err)
	}
	mixed, err := operations.EvaluateBackupReuse(t.Context(), base, p2)
	if err != nil || mixed.IdenticalBlobBytes != result.IdenticalBlobBytes {
		t.Fatal("mixed compatibility", err)
	}
	if _, err = operations.EvaluateBackupReuse(t.Context(), p2, p1); err == nil {
		t.Fatal("reverse capture order accepted")
	}
	if _, err = operations.EvaluateBackupReuse(t.Context(), base, p1); err == nil {
		t.Fatal("same common point accepted as different backup")
	}
	cancelled, stop := context.WithCancel(t.Context())
	stop()
	if _, err = operations.EvaluateBackupReuse(cancelled, p1, p2); err == nil {
		t.Fatal("cancelled evaluation proceeded")
	}
	// Corrupt only an explicitly created synthetic copy. The original two
	// independent packages must retain exactly their verified SHA values.
	tampered := filepath.Join(dir, "corrupt.lantai")
	data, err := os.ReadFile(p2)
	if err != nil {
		t.Fatal(err)
	}
	data[len(data)-1] ^= 1
	if err = os.WriteFile(tampered, data, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = operations.EvaluateBackupReuse(t.Context(), p1, tampered); err == nil {
		t.Fatal("tampered package evaluated")
	}
	// Add the offline sharing slice without changing the existing restore gate.
	// Windows remains explicitly unsupported for the new private-store format.
	if runtime.GOOS == "darwin" || runtime.GOOS == "linux" {
		outdir := filepath.Join(dir, "exports")
		if err = os.Mkdir(outdir, 0700); err != nil {
			t.Fatal(err)
		}
		store := filepath.Join(dir, "shared-store")
		var points []operations.BackupStoreReceipt
		for n, src := range []string{p1, p2} {
			var imported operations.BackupStoreReceipt
			var e error
			if os.Getenv("LANTAI_RUNNER_BINARY") != "" {
				var stdout, stderr bytes.Buffer
				if code := invokeRunnerCLI(t, []string{"backup-store", "import", "-store", store, "-package", src}, &stdout, &stderr); code != 0 {
					t.Fatalf("binary store import %d %s", code, stderr.String())
				}
				e = json.Unmarshal(stdout.Bytes(), &imported)
			} else {
				imported, e = operations.ImportBackupStore(t.Context(), store, src)
			}
			if e != nil || imported.State != "complete" || imported.NewBlobCount < 1 {
				t.Fatal("shared import", imported, e)
			}
			if n == 1 && (imported.ReusedBlobCount != result.IdenticalBlobCount || imported.ReusedBlobBytes != result.IdenticalBlobBytes) {
				t.Fatal("actual reuse differs from estimate", imported)
			}
			points = append(points, imported)
			// Remove the original path from the test namespace without deleting
			// its bytes; exporting must not reopen the original package.
			if e = os.Rename(src, src+".held"); e != nil {
				t.Fatal(e)
			}
		}
		for n, imported := range points {
			target := filepath.Join(outdir, fmt.Sprintf("independent-%d.lantai", n))
			var exported operations.BackupStoreReceipt
			var e error
			if os.Getenv("LANTAI_RUNNER_BINARY") != "" {
				var stdout, stderr bytes.Buffer
				if code := invokeRunnerCLI(t, []string{"backup-store", "export", "-store", store, "-backup-id", string(imported.BackupID), "-package", target}, &stdout, &stderr); code != 0 {
					t.Fatalf("binary store export %d %s", code, stderr.String())
				}
				e = json.Unmarshal(stdout.Bytes(), &exported)
			} else {
				exported, e = operations.ExportBackupStore(t.Context(), store, imported.BackupID, target)
			}
			if e != nil || exported.PackageSHA != imported.PackageSHA || exported.State != "exported" {
				t.Fatal("independent export", exported, e, errors.Unwrap(e))
			}
			if n == 0 {
				p1 = target
			} else {
				p2 = target
			}
		}
		// The old shared root is absent during actual full-package restoration.
		if err = os.Rename(store, store+".held"); err != nil {
			t.Fatal(err)
		}

	}
	// Restore each original independently into a new empty target, with the
	// normal credential rotation/reconciliation gate still in force.
	for _, tc := range []struct {
		file     string
		hasAdded bool
		sha      string
	}{{p1, false, first.RecoveryPackage.SHA256}, {p2, true, second.RecoveryPackage.SHA256}} {
		info, err := operations.VerifyRecoveryPackage(t.Context(), tc.file)
		if err != nil || info.SHA256 != tc.sha {
			t.Fatal("read-only evaluation changed package", err)
		}
		target := filepath.Join(t.TempDir(), "isolated-restored")
		marker, err := application.RestorePackage(t.Context(), tc.file, operations.RestoreOptions{Home: target}, identity.Config{Password: fastPassword})
		if err != nil || marker.Restore == nil || marker.Restore.Stage != "reconciliation_required" || marker.RecoveryEpoch <= result.RecoveryEpoch {
			t.Fatal("independent restore gate", err)
		}
		readBlob := func(content []byte) ([]byte, error) {
			sum := shaOf(content)
			return os.ReadFile(filepath.Join(target, "blobs", "sha256", sum[:2], sum[2:4], sum))
		}
		got, err := readBlob(unchanged)
		if err != nil || !bytes.Equal(got, unchanged) {
			t.Fatal("restored unchanged blob differs", err)
		}
		got, err = readBlob(added)
		if tc.hasAdded {
			if err != nil || !bytes.Equal(got, added) {
				t.Fatal("restored new blob differs", err)
			}
		} else if !os.IsNotExist(err) {
			t.Fatal("baseline unexpectedly contains later blob", err)
		}
	}
}
