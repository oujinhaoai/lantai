//go:build lantai_incremental_experiment && (linux || darwin)

package application

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/oujinhaoai/lantai/internal/contract/digest"
	"github.com/oujinhaoai/lantai/internal/identity"
	"github.com/oujinhaoai/lantai/internal/operations"
	"github.com/oujinhaoai/lantai/internal/platform/fsutil"
)

var incrementalLabEnabled = flag.Bool("lantai-incremental-lab", false, "enable the stdin-only synthetic incremental backup lab")

const labMetadata = "logs/incremental-lab-metadata.txt"
const labMiB = 1 << 20

// The lab accepts no source, store, export, or restore path from the operator.
// Its experimental history cannot authorize an ordinary backup or download.
type incrementalLab struct {
	t                 *testing.T
	a                 *App
	home, root, store string
	files             [3]labBlob // common, A-only, B-only
	points            [3]labPoint
	next              int
	captureStopped    bool
	sharedUnresolved  bool
	sourceIsolated    bool
	storeIsolated     bool
	fstype            string
}

type labBlob struct {
	digest string
	size   int64
}

func (b labBlob) path() string {
	return "blobs/sha256/" + b.digest[:2] + "/" + b.digest[2:4] + "/" + b.digest
}

type labPoint struct {
	SharedComplete      bool                             `json:"shared_complete"`
	IndependentVerified bool                             `json:"independent_package_verified"`
	Capture             *operations.BackupCaptureReceipt `json:"capture,omitempty"`
	Export              *operations.BackupStoreReceipt   `json:"export,omitempty"`
	ManifestCAS         map[string]int64                 `json:"verified_manifest_cas_bytes,omitempty"`
	RestoreGate         string                           `json:"cold_restore_gate,omitempty"`
	info                operations.RecoveryPackageInfo
}

type labUsage struct {
	LogicalBytes   int64 `json:"regular_file_logical_bytes"`
	AllocatedBytes int64 `json:"regular_file_stat_blocks_bytes"`
}

type labEvent struct {
	Command          string      `json:"command"`
	Elapsed          float64     `json:"elapsed_seconds"`
	Filesystem       string      `json:"filesystem"`
	SourceIsolated   bool        `json:"source_isolated"`
	StoreIsolated    bool        `json:"store_isolated"`
	LastShared       string      `json:"last_verified_shared_id,omitempty"`
	LastIndependent  string      `json:"last_verified_independent_id,omitempty"`
	CaptureStopped   bool        `json:"capture_stopped"`
	SharedUnresolved bool        `json:"shared_unresolved"`
	Points           [3]labPoint `json:"points_a_b_c"`
	StoreGrowth      *labUsage   `json:"store_growth,omitempty"`
	ObjectGrowth     *labUsage   `json:"shared_object_growth,omitempty"`
	ExportUsage      *labUsage   `json:"export_usage,omitempty"`
	Refused          bool        `json:"refused,omitempty"`
}

func newIncrementalLab(t *testing.T) *incrementalLab {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	store := filepath.Join(root, "store")
	if err = os.Mkdir(store, 0700); err != nil {
		t.Fatal(err)
	}
	fstype, err := fsutil.Inspect(store)
	if err != nil || !fstype.Known || fstype.Remote || fstype.FUSE || fstype.Type == "tmpfs" {
		t.Fatalf("lab requires a known persistent local filesystem: %v %v", fstype, err)
	}
	a := openTestApp(t)
	return &incrementalLab{t: t, a: a, home: a.Instance.Layout().Home, root: root, store: store, fstype: fstype.Type}
}

func (l *incrementalLab) prepare(ctx context.Context, index int) error {
	var err error
	switch index {
	case 0:
		l.files[0], err = writeLabBlob(l.home, 1, 64*labMiB)
		if err == nil {
			l.files[1], err = writeLabBlob(l.home, 2, 8*labMiB)
		}
	case 1:
		// Move an explicitly unreferenced synthetic file out of the active
		// inventory. This is NOT a domain deletion or a claim about GC.
		err = os.Rename(filepath.Join(l.home, l.files[1].path()), filepath.Join(l.root, "held-a-only-synthetic"))
		if err == nil {
			l.files[2], err = writeLabBlob(l.home, 3, 16*labMiB)
		}
	}
	if err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	file := filepath.Join(l.home, labMetadata)
	if err = os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		return err
	}
	return os.WriteFile(file, []byte{'A' + byte(index), '\n'}, 0600)
}

func writeLabBlob(home string, seed int64, size int64) (labBlob, error) {
	f, err := os.CreateTemp(home, ".incremental-lab-blob-")
	if err != nil {
		return labBlob{}, err
	}
	defer os.Remove(f.Name())
	h := sha256.New()
	// Non-sparse, deterministic synthetic bytes, written in a bounded stream.
	_, err = io.CopyN(io.MultiWriter(f, h), rand.New(rand.NewSource(seed)), size)
	if err = errors.Join(err, f.Close()); err != nil {
		return labBlob{}, err
	}
	blob := labBlob{hex.EncodeToString(h.Sum(nil)), size}
	path := filepath.Join(home, blob.path())
	if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return labBlob{}, err
	}
	return blob, os.Rename(f.Name(), path)
}

// Only file st_blocks can be measured without volume-wide probes. Directory
// overhead, shared extents, snapshots and device writes are not in this metric.
func labFileUsage(path string) (labUsage, error) {
	var total labUsage
	err := filepath.WalkDir(path, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		st, err := d.Info()
		if err != nil {
			return err
		}
		s, ok := st.Sys().(*syscall.Stat_t)
		if !st.Mode().IsRegular() || !ok || s.Nlink != 1 || s.Blocks < 0 {
			return errors.New("unsafe or unmeasurable lab file")
		}
		total.LogicalBytes += st.Size()
		total.AllocatedBytes += s.Blocks * 512
		return nil
	})
	return total, err
}

func labGrowth(before, after labUsage) *labUsage {
	return &labUsage{after.LogicalBytes - before.LogicalBytes, after.AllocatedBytes - before.AllocatedBytes}
}

func (l *incrementalLab) run(ctx context.Context, command string) (event labEvent, err error) {
	start := time.Now()
	event.Command = command
	defer func() {
		event.Elapsed = time.Since(start).Seconds()
		event.Filesystem, event.Points = l.fstype, l.points
		for n := range event.Points {
			p := &event.Points[n]
			p.SharedComplete = p.Capture != nil && p.Capture.State == "complete"
			p.IndependentVerified = p.Export != nil && p.Export.State == "exported"
			if p.SharedComplete {
				event.LastShared = string(p.Capture.BackupID)
			}
			if p.IndependentVerified {
				event.LastIndependent = string(p.Export.BackupID)
			}
		}
		event.SourceIsolated, event.StoreIsolated = l.sourceIsolated, l.storeIsolated
		event.CaptureStopped, event.Refused = l.captureStopped, err != nil
		event.SharedUnresolved = l.sharedUnresolved
	}()
	switch command {
	case "reconcile":
		if l.storeIsolated {
			return event, errors.New("reconciliation requires the original shared store")
		}
		l.captureStopped, l.sharedUnresolved = true, true
		l.points = [3]labPoint{}
		review, blocked, e := operations.ReconcileBackupStore(ctx, l.store)
		if e != nil || len(review) == 0 || len(review) > len(l.points) {
			return event, errors.New("cannot verify original capture history")
		}
		for n := range review {
			l.points[n].Capture = &review[n]
		}
		l.next = len(review)
		l.sharedUnresolved = blocked
		l.captureStopped = blocked || l.sourceIsolated
		return event, l.reviewExports(ctx)
	case "status":
		return event, l.reviewExports(ctx)
	case "isolate-source":
		if l.sourceIsolated {
			return event, nil
		}
		l.captureStopped = true
		if err = l.a.Close(ctx); err == nil {
			err = os.Rename(l.home, filepath.Join(l.root, "source-offline"))
		}
		l.sourceIsolated = err == nil
		return event, err
	case "isolate-store":
		if !l.sourceIsolated {
			return event, errors.New("isolate source before store")
		}
		if !l.storeIsolated {
			err = os.Rename(l.store, filepath.Join(l.root, "store-offline"))
			l.storeIsolated = err == nil
		}
		return event, err
	}
	action, point, ok := strings.Cut(command, " ")
	if !ok || len(point) != 1 || point[0] < 'A' || point[0] > 'C' {
		return event, errors.New("expected an exact command with A, B, or C")
	}
	index := int(point[0] - 'A')
	record := &l.points[index]
	packageFile := filepath.Join(l.root, point+".lantai")
	switch action {
	case "capture":
		if l.captureStopped || index != l.next {
			return event, errors.New("capture requires the next synthetic point in order on a live source")
		}
		// Failed attempts are never replayed or replaced by a new point.
		l.captureStopped = true
		if err = l.prepare(ctx, index); err != nil {
			return event, err
		}
		start = time.Now() // Exclude generation and substitution of fixture bytes.
		if err = l.capture(ctx, index, &event); err != nil {
			l.sharedUnresolved = true
			return event, err
		}
		l.next++
		l.captureStopped = false
	case "export":
		if !l.sourceIsolated || l.storeIsolated || record.Capture == nil || record.Capture.State != "complete" {
			return event, errors.New("export requires a completed point, an isolated source, and an available store")
		}
		out, e := operations.ExportBackupStore(ctx, l.store, record.Capture.BackupID, packageFile)
		if e != nil {
			return event, e
		}
		if out.State != "exported" || out.PackageSHA != record.Capture.PackageSHA || out.PackageSize != record.Capture.PackageSize {
			return event, errors.New("export binding mismatch")
		}
		if err = l.reviewPackage(ctx, index, packageFile); err != nil {
			return event, err
		}
		u, e := labFileUsage(packageFile)
		if e != nil {
			return event, e
		}
		event.ExportUsage = &u
	case "restore":
		if !l.storeIsolated || record.Export == nil || record.RestoreGate != "" {
			return event, errors.New("cold restore needs its independent export and an isolated store and source")
		}
		if err = l.reviewPackage(ctx, index, packageFile); err != nil {
			return event, err
		}
		record.RestoreGate, err = l.restore(ctx, index, packageFile)
		if err != nil {
			return event, err
		}
	default:
		return event, errors.New("unknown synthetic lab action")
	}
	return event, nil
}

// Never infer an independent backup from shared completion. Reopen the exact
// private export on restart and again before cold restoration.
func (l *incrementalLab) reviewPackage(ctx context.Context, index int, name string) error {
	record := &l.points[index]
	record.Export, record.ManifestCAS, record.info = nil, nil, operations.RecoveryPackageInfo{}
	f, info, err := operations.OpenExportRecoveryPackage(ctx, name)
	if err != nil {
		return errors.New("independent package not verified")
	}
	defer f.Close()
	p := record.Capture
	if p == nil || info.Manifest.BackupID != p.BackupID || info.SHA256 != p.PackageSHA || info.Size != p.PackageSize {
		return errors.New("independent package binding mismatch")
	}
	cas, err := l.checkManifest(index, info)
	if err != nil {
		return err
	}
	record.info, record.ManifestCAS = info, cas
	record.Export = &operations.BackupStoreReceipt{Schema: "lantai.backup-store-receipt/v1", State: "exported", BackupID: p.BackupID, PackageSHA: info.SHA256, PackageSize: info.Size}
	return nil
}

func (l *incrementalLab) reviewExports(ctx context.Context) error {
	var result error
	for n := range l.points {
		name := filepath.Join(l.root, fmt.Sprintf("%c.lantai", 'A'+n))
		if _, err := os.Lstat(name); os.IsNotExist(err) && l.points[n].Export == nil {
			continue
		}
		if err := l.reviewPackage(ctx, n, name); err != nil {
			result = err
		}
	}
	return result
}

func (l *incrementalLab) capture(ctx context.Context, index int, event *labEvent) error {
	objects := filepath.Join(l.store, "objects")
	oldStore, err := labFileUsage(l.store)
	if err != nil {
		return err
	}
	oldObjects, err := labFileUsage(objects)
	if err != nil && (index != 0 || !os.IsNotExist(err)) {
		return err
	}
	out, err := captureSyntheticOnline(l.t, ctx, l.a, l.store)
	l.points[index].Capture = &out
	if err != nil {
		return err
	}
	if out.State != "complete" || !l.a.Ready() || out.DigestStreamBytes != uint64(out.PackageSize) {
		return errors.New("inconsistent capture state or digest-only byte count")
	}
	// Only prefix/entries and point metadata can remain at this boundary.
	entries, err := os.ReadDir(filepath.Join(l.store, "points", string(out.BackupID)))
	if err != nil {
		return err
	}
	if len(entries) != 4 || entries[0].Name() != "COMPLETE" || entries[1].Name() != "entries" || entries[2].Name() != "point.json" || entries[3].Name() != "prefix" {
		return errors.New("unexpected retained capture state")
	}
	newStore, err := labFileUsage(l.store)
	if err != nil {
		return err
	}
	newObjects, err := labFileUsage(objects)
	if err != nil {
		return err
	}
	event.StoreGrowth, event.ObjectGrowth = labGrowth(oldStore, newStore), labGrowth(oldObjects, newObjects)
	if event.ObjectGrowth.LogicalBytes != out.NewBlobBytes {
		return errors.New("installed object bytes disagree with capture receipt")
	}
	return nil
}

func (l *incrementalLab) want(index int) []labBlob {
	unique := 2
	if index == 0 {
		unique = 1
	}
	return []labBlob{l.files[0], l.files[unique]}
}

func (l *incrementalLab) checkManifest(index int, info operations.RecoveryPackageInfo) (map[string]int64, error) {
	out := l.points[index].Capture
	want := make(map[string]labBlob, 2)
	cas := make(map[string]int64, 2)
	for _, b := range l.want(index) {
		want["snapshot/"+b.path()] = b
	}
	var all, newSize, reusedSize int64
	var newCount, reusedCount int
	seenMetadata := false
	for _, f := range info.Manifest.Files {
		if f.Path == "snapshot/"+labMetadata {
			seenMetadata = f.Size == 2 && "sha256:"+f.SHA256 == string(digest.Of([]byte{'A' + byte(index), '\n'}))
		}
		if !strings.HasPrefix(f.Path, "snapshot/blobs/") {
			continue
		}
		b, ok := want[f.Path]
		if !ok || b.size != f.Size || b.digest != f.SHA256 {
			return nil, errors.New("unexpected CAS item in verified manifest")
		}
		role := "B-only"
		if b == l.files[0] {
			role = "common"
		} else if index == 0 {
			role = "A-only"
		}
		cas[role] = f.Size
		delete(want, f.Path)
		all += f.Size
		if index == 2 || (index == 1 && b == l.files[0]) {
			reusedCount++
			reusedSize += f.Size
		} else {
			newCount++
			newSize += f.Size
		}
	}
	if !seenMetadata || len(want) != 0 || out.NewBlobBytes != newSize || out.ReusedBlobBytes != reusedSize || out.NewBlobCount != newCount || out.ReusedBlobCount != reusedCount || out.SourceCASHashedBytes != uint64(all) || out.SourceCASCopiedBytes != uint64(newSize) {
		return nil, errors.New("verified manifest disagrees with expected objects, metadata, or capture receipt")
	}
	return cas, nil
}

func (l *incrementalLab) restore(ctx context.Context, index int, packageFile string) (string, error) {
	for _, unavailable := range []string{l.home, l.store} {
		if _, err := os.Lstat(unavailable); !os.IsNotExist(err) {
			return "", errors.New("cold restore requires source and shared store to be absent")
		}
	}
	target := filepath.Join(l.root, fmt.Sprintf("restored-%c", 'A'+index))
	m, err := RestorePackage(ctx, packageFile, operations.RestoreOptions{Home: target}, identity.Config{Password: testPassword})
	if err != nil {
		return "", err
	}
	original := l.points[index].info.Manifest
	if m.InstanceID != original.InstanceID || m.RecoveryEpoch != original.RecoveryEpoch+1 || m.Restore == nil || m.Restore.Stage != "reconciliation_required" || m.Restore.BackupID != original.BackupID || m.Restore.ManifestDigest != original.ManifestDigest {
		return "", errors.New("cold restore did not reach its original reconciliation gate")
	}
	want := make(map[string]labBlob, 2)
	for _, b := range l.want(index) {
		want[b.path()] = b
	}
	err = filepath.WalkDir(filepath.Join(target, "blobs"), func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(target, path)
		if err != nil {
			return err
		}
		b, ok := want[rel]
		if !ok || !d.Type().IsRegular() {
			return errors.New("unexpected restored CAS file")
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		h := sha256.New()
		n, err := io.Copy(h, f)
		if err = errors.Join(err, f.Close()); err != nil {
			return err
		}
		if n != b.size || hex.EncodeToString(h.Sum(nil)) != b.digest {
			return errors.New("restored CAS bytes differ")
		}
		delete(want, rel)
		return nil
	})
	if err != nil || len(want) != 0 {
		return "", fmt.Errorf("restore CAS inventory mismatch: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(target, labMetadata))
	if err != nil || string(raw) != string([]byte{'A' + byte(index), '\n'}) {
		return "", fmt.Errorf("restored metadata differs: %v", err)
	}
	return m.Restore.Stage, nil
}

func TestOnlineIncrementalManualLab(t *testing.T) {
	if !*incrementalLabEnabled {
		t.Skip("synthetic stdin operator is explicitly disabled")
	}
	l := newIncrementalLab(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 128), 128)
	out := json.NewEncoder(os.Stdout)
	fmt.Fprintln(os.Stderr, "Synthetic only: status; reconcile; capture A/B/C; isolate-source; export A/B/C; isolate-store; restore A/B/C; quit")
	for in.Scan() {
		if in.Text() == "quit" {
			return
		}
		event, err := l.run(ctx, in.Text())
		if err != nil {
			t.Error("lab action refused; inspect status before another command: ", err)
		}
		if err = out.Encode(event); err != nil {
			t.Fatal(err)
		}
	}
	if err := in.Err(); err != nil {
		t.Fatal(err)
	}
}

func TestOnlineIncrementalMeasuredABC(t *testing.T) {
	l := newIncrementalLab(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	for _, command := range []string{"capture B", "capture ../A", "export A", "restore A", "isolate-store"} {
		if event, err := l.run(ctx, command); err == nil || !event.Refused || event.SourceIsolated || event.StoreIsolated || event.Points[0].Capture != nil {
			t.Fatalf("invalid operator action had an effect: %q", command)
		}
	}
	if data, err := os.ReadDir(l.store); err != nil || len(data) != 0 {
		t.Fatalf("refused commands wrote to the store: %v %v", data, err)
	}
	for _, command := range []string{
		"status", "capture A", "capture B", "capture C", "isolate-source",
		"export A", "export B", "export C", "isolate-store", "restore A", "restore B", "restore C",
	} {
		event, err := l.run(ctx, command)
		if err != nil {
			t.Fatalf("%s: %v", command, err)
		}
		raw, err := json.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		t.Log(string(raw))
	}
	for i, point := range l.points {
		if point.Capture == nil || point.Capture.State != "complete" || point.Export == nil || point.Export.State != "exported" || point.RestoreGate != "reconciliation_required" {
			t.Fatalf("point %c did not pass three separate boundaries: %+v", 'A'+i, point)
		}
	}
}
