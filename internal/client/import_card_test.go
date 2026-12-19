//go:build darwin || linux

package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/oujinhaoai/lantai/internal/catalog/manifest"
	"github.com/oujinhaoai/lantai/internal/contract/ids"
)

func cardFixture(t *testing.T) (string, ImportInput) {
	t.Helper()
	root := t.TempDir()
	importWrite(t, root, "DCIM/A.NEF", "original")
	importWrite(t, root, "DCIM/a.jpg", "original")
	return root, ImportInput{Schema: ImportInputSchema, Card: &CardSelection{
		ProjectID: ids.New(), BatchID: "sd-test",
		Rights: manifest.Rights{Usage: "production", License: "LicenseRef-Owned", Sensitivity: "normal", NoAI: true},
	}}
}

func TestCardPlanReviewAndOccurrenceIdentity(t *testing.T) {
	dir, spec := cardFixture(t)
	plan := importMustPlan(t, dir, spec)
	if plan.Digest != importMustPlan(t, dir, spec).Digest || plan.SelectedBytes != 16 || plan.SelectedFiles != 2 {
		t.Fatal("unstable selection")
	}
	first, second := plan.Input.Assets[0], plan.Input.Assets[1]
	if first.Source.SHA256 != second.Source.SHA256 || first.Key == second.Key || first.Source.PairID == "" ||
		first.Source.PairID != second.Source.PairID || first.SourceIdentity == second.SourceIdentity {
		t.Fatal("merged occurrences or lost pair")
	}
	raw, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	for _, broken := range [][]byte{
		raw[:len(raw)-3],
		bytes.Replace(raw, []byte(`"source_root"`), []byte(`"SOURCE_ROOT"`), 1),
		bytes.Replace(raw, []byte(`"digest":`), []byte(`"digest":"", "digest":`), 1),
		bytes.Replace(raw, []byte(`"digest":`), []byte(`"session_token":"synthetic","digest":`), 1),
	} {
		if json.Unmarshal(broken, new(ImportPlan)) == nil {
			t.Fatal("ambiguous card plan decoded")
		}
	}
	for _, modify := range []func(*ImportAsset){
		func(a *ImportAsset) { a.Push.Slug = "overridden" },
		func(a *ImportAsset) { a.Push.AssetID = string(ids.New()) },
		func(a *ImportAsset) { a.Push.Content.Files = nil },
		func(a *ImportAsset) { a.Source.Path = "../outside.jpg" },
		func(a *ImportAsset) { a.Source.PairID = "" },
		func(a *ImportAsset) { a.Key = second.Key },
	} {
		var p ImportPlan
		if err := json.Unmarshal(raw, &p); err != nil {
			t.Fatal(err)
		}
		modify(&p.Input.Assets[0])
		if ValidateImportPlan(t.Context(), p, dir) == nil {
			t.Fatal("edited document accepted")
		}
		p.Digest, err = importPlanDigest(p)
		if err != nil || p.Digest == plan.Digest || ValidateImportPlan(t.Context(), p, dir) == nil {
			t.Fatal("tampered plan with a recomputed digest accepted", err)
		}
	}
	spec.Card.BatchID = "sd-other"
	if importMustPlan(t, dir, spec).Input.Assets[0].Key == first.Key {
		t.Fatal("batch change reused occurrence")
	}
}

func TestCardOriginalChangesAreRejected(t *testing.T) {
	for _, change := range []string{"same-length", "identical-replacement", "added", "outside-link", "directory-link", "hardlink", "hidden", "unknown", "ambiguous", "too-large"} {
		t.Run(change, func(t *testing.T) {
			dir, in := cardFixture(t)
			plan := importMustPlan(t, dir, in)
			orig := filepath.Join(dir, "DCIM/A.NEF")
			outside := filepath.Join(t.TempDir(), "other.NEF")
			if err := os.WriteFile(outside, []byte("original"), 0600); err != nil {
				t.Fatal(err)
			}
			var err error
			switch change {
			case "same-length":
				importWrite(t, dir, "DCIM/A.NEF", "modified")
			case "identical-replacement":
				err = os.Rename(outside, orig)
			case "added":
				importWrite(t, dir, "extra.wav", "new")
			case "outside-link":
				err = os.Symlink(outside, filepath.Join(dir, "link.NEF"))
			case "directory-link":
				err = os.Symlink(filepath.Dir(outside), filepath.Join(dir, "linked"))
			case "hardlink":
				err = os.Link(orig, filepath.Join(dir, "linked.nef"))
			case "hidden":
				importWrite(t, dir, ".private.jpg", "hidden")
			case "unknown":
				importWrite(t, dir, "ignored.txt", "other")
			case "ambiguous":
				importWrite(t, dir, "DCIM/a.ARW", "another raw")
			case "too-large":
				err = os.Truncate(orig, maxCardFileBytes+1)
			}
			if err != nil {
				t.Fatal(err)
			}
			if ValidateImportPlan(t.Context(), plan, dir) == nil {
				t.Fatal("changed source accepted")
			}
			if change != "same-length" && change != "identical-replacement" && change != "added" {
				if _, err := PrepareImport(t.Context(), in, dir); err == nil {
					t.Fatal("unsafe tree silently accepted")
				}
			}
		})
	}
}

func TestCardApprovalConcurrentApplyAndPrivateState(t *testing.T) {
	dir, in := cardFixture(t)
	p := importMustPlan(t, dir, in)
	c, err := New(Config{BaseURL: "https://synthetic.invalid", SessionToken: "synthetic"})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	state := importStateDir(t)
	started := make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var calls atomic.Int32
	c.api.Transport = importNoNetwork(func(r *http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			close(started)
			<-r.Context().Done()
		}
		return nil, errors.New("synthetic interruption")
	})
	apply := func(path, digest string) error {
		_, err := c.ApplyReviewedImport(ctx, p, dir, path, digest)
		return err
	}
	unrelated := importStateDir(t)
	importWrite(t, unrelated, "preserve", "unrelated")
	for path, digest := range map[string]string{state: "", unrelated: p.Digest, filepath.Join(dir, "state"): p.Digest, dir: p.Digest} {
		if apply(path, digest) == nil || calls.Load() != 0 {
			t.Fatal("expected local refusal before actor lookup")
		}
	}
	if got, err := os.ReadFile(filepath.Join(unrelated, "preserve")); err != nil || string(got) != "unrelated" {
		t.Fatal("overwrote existing state")
	}
	done := make(chan error, 1)
	go func() { done <- apply(state, p.Digest) }()
	select {
	case <-started:
	case err := <-done:
		t.Fatal(err)
	case <-time.After(5 * time.Second):
		t.Fatal("first apply did not start")
	}
	if err := apply(state, p.Digest); err == nil || !strings.Contains(err.Error(), "another process") || calls.Load() != 1 {
		t.Fatal("parallel apply bypassed batch lock", err)
	}
	cancel()
	if err := <-done; err == nil {
		t.Fatal("interruption reported success")
	}
	if _, err := os.Stat(filepath.Join(state, "import.json")); !os.IsNotExist(err) {
		t.Fatal("wrote an unbound receipt")
	}
}

func TestCardPreflightNoSelectionOrPayload(t *testing.T) {
	dir, spec := cardFixture(t)
	importWrite(t, dir, "DCIM/A.WAV", "audio")
	importWrite(t, dir, "other/A.JPG", "unpaired")
	before := importMustPlan(t, dir, spec)
	read := func() CardPreflight {
		t.Helper()
		r, err := PreflightCard(t.Context(), spec, dir)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	r := read()
	if r.Blocked || len(r.Entries) != 4 || importMustPlan(t, dir, spec).Digest != before.Digest {
		t.Fatal("preflight changed plan", r)
	}
	for i, row := range r.Entries {
		src := before.Input.Assets[i].Source
		if row.PairID != src.PairID || row.Path != src.Path || row.Size != src.Size || i < 3 && (row.PairID == "" || len(row.MissingKinds) != 0) {
			t.Fatal("pairing differs", row)
		}
	}
	if strings.Join(r.Entries[3].MissingKinds, ",") != "raw,wav" || r.Entries[3].PairID != "" {
		t.Fatal("different directories were paired")
	}
	importWrite(t, dir, "DCIM/a.ARW", "duplicate kind")
	importWrite(t, dir, "DCIM/index.XMP", "unknown payload")
	importWrite(t, dir, ".hidden/private.jpg", "do not read")
	importWrite(t, dir, "token.json", "never read")
	if err := os.Symlink(filepath.Join(dir, "DCIM"), filepath.Join(dir, "untrusted")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(dir, "other/A.JPG"), filepath.Join(dir, "second.JPG")); err != nil {
		t.Fatal(err)
	}
	importWrite(t, dir, "huge.WAV", "")
	if err := os.Truncate(filepath.Join(dir, "huge.WAV"), maxCardFileBytes+1); err != nil {
		t.Fatal(err)
	}
	r = read()
	counts := map[string]int{}
	for _, row := range r.Entries {
		counts[row.Blocker]++
	}
	for reason, n := range map[string]int{"ambiguous_pair": 4, "hidden_or_sensitive": 2, "symlink": 1, "multiple_links": 2, "file_size": 1, "unknown_format": 1} {
		if !r.Blocked || counts[reason] != n {
			t.Fatalf("missing %s: %+v", reason, r)
		}
	}
	raw, _ := json.Marshal(r)
	again, _ := json.Marshal(read())
	if !bytes.Equal(raw, again) {
		t.Fatal("unstable inventory")
	}
	for _, v := range []string{dir, "private.jpg", "token.json", "unknown payload", "source_identity", "sha256", "digest"} {
		if bytes.Contains(raw, []byte(v)) {
			t.Fatal("sensitive data or plan facts in inventory")
		}
	}
	if _, err := PrepareImport(t.Context(), spec, dir); err == nil {
		t.Fatal("blocked entries silently excluded")
	}
	if json.Unmarshal(raw, new(ImportPlan)) == nil {
		t.Fatal("preflight became plan")
	}
	if _, err := PreflightCard(t.Context(), ImportInput{}, dir); err == nil {
		t.Fatal("missing selection accepted")
	}
}

func TestCardPreflightTraversalLimits(t *testing.T) {
	_, spec := cardFixture(t)
	dir := t.TempDir()
	r, err := PreflightCard(t.Context(), spec, dir)
	if err != nil || !r.Blocked || r.ScanIssue != "empty_selection" {
		t.Fatal(r, err)
	}
	for i := 0; i <= MaxImportAssets; i++ {
		importWrite(t, dir, fmt.Sprintf("%04d.NEF", i), "x")
	}
	r, err = PreflightCard(t.Context(), spec, dir)
	if err != nil || !r.Blocked || r.ScanIssue != "file_limit" || len(r.Entries) != MaxImportAssets {
		t.Fatal("silently truncated", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := PreflightCard(ctx, spec, dir); !errors.Is(err, context.Canceled) {
		t.Fatal("ignored cancellation")
	}
}
