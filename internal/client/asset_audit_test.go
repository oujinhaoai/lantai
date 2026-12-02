package client

import (
	"context"
	"github.com/oujinhaoai/lantai/internal/contract/ids"
	"os"
	"path/filepath"
	"testing"
)

func TestAuditLocalWorksetComfyDeclaredMissingChangedAndNoRepair(t *testing.T) {
	graph := `{"1":{"class_type":"LoadImage","inputs":{"image":"hero.png"}}}`
	root, in := comfyFixture(t, graph, true)
	in.Workset.Dependencies = []WorksetDependency{{From: "scene/workflow.json", Requires: []string{"input/hero.png"}}}
	bindComfyFixture(t, &in)
	pre, err := AnalyzeComfyPreflight(t.Context(), in, root)
	if err != nil || len(pre.Findings) != 1 || pre.Findings[0].Status != "present" {
		t.Fatalf("receipt only %v %+v", err, pre)
	}
	audit, err := AuditLocalWorkset(t.Context(), in.Workset, root)
	if err != nil || audit.Complete || audit.MissingCount != 5 || audit.Dependencies[0].State != "required_missing" {
		t.Fatalf("actual missing %+v %v", audit, err)
	}
	importWrite(t, root, "input/hero.png", "changed synthetic bytes")
	audit, err = AuditLocalWorkset(t.Context(), in.Workset, root)
	if err != nil || audit.ChangedCount != 1 || audit.Dependencies[0].State != "required_changed" {
		t.Fatalf("changed %+v %v", audit, err)
	}
	if got, err := os.ReadFile(filepath.Join(root, "input", "hero.png")); err != nil || string(got) != "changed synthetic bytes" {
		t.Fatal("audit repaired or modified source")
	}
	// Same-size different content must fail digest, not just existence/size.
	importWrite(t, root, "input/hero.png", "not existing localLy")
	audit, err = AuditLocalWorkset(t.Context(), in.Workset, root)
	if err != nil || audit.ChangedCount != 1 {
		t.Fatal("same-size mismatch accepted", audit, err)
	}
	if err = os.Remove(filepath.Join(root, "input", "hero.png")); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "elsewhere.png")
	if err = os.WriteFile(outside, []byte("not existing locally"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(outside, filepath.Join(root, "input", "hero.png")); err == nil {
		audit, err = AuditLocalWorkset(t.Context(), in.Workset, root)
		if err != nil || audit.UnavailableCount != 1 || audit.Complete {
			t.Fatal("linked target accepted", audit, err)
		}
	}
	missing := filepath.Join(root, "not-created")
	audit, err = AuditLocalWorkset(t.Context(), in.Workset, missing)
	if err != nil || audit.MissingCount != in.Workset.FileCount {
		t.Fatalf("missing root %+v %v", audit, err)
	}
	if _, err = os.Stat(missing); !os.IsNotExist(err) {
		t.Fatal("audit created missing root")
	}
	in.Workset.State = "partial"
	if _, err = AuditLocalWorkset(t.Context(), in.Workset, root); err == nil {
		t.Fatal("partial receipt accepted")
	}
}
func TestImportPlanAuditPerProjectDuplicatesAndChangedPlan(t *testing.T) {
	root, in := importFixture(t)
	data := "synthetic texture"
	importWrite(t, root, "project/repeat.png", data)
	in.Assets[0].Push.Content.Files = append(in.Assets[0].Push.Content.Files, InputFile{Path: "repeat.png", Role: "texture"})
	importWrite(t, root, "separate/repeat.png", data)
	in.Assets = append(in.Assets, ImportAsset{Key: "other", Directory: "separate", Classification: "final", Push: PushInput{ProjectID: string(ids.New()), Slug: "other", Content: ContentInput{AssetType: "image", Files: []InputFile{{Path: "repeat.png", Role: "primary"}}}}})
	plan := importMustPlan(t, root, in)
	audit, err := AuditImportPlan(t.Context(), plan, root)
	if err != nil || !audit.VerifiedCurrentSource || !audit.EstimateOnly || audit.SourceRetirementAuthorized || len(audit.Projects) != 2 {
		t.Fatalf("audit %+v %v", audit, err)
	}
	var duplicates int
	for _, p := range audit.Projects {
		duplicates += p.DuplicateSelectedCount
		if p.ProjectID == in.Assets[0].Push.ProjectID && p.DuplicateSelectedBytes != int64(len(data)) {
			t.Fatal(p)
		}
	}
	if duplicates != 1 {
		t.Fatal("cross-project equivalence or incorrect duplicate count", audit)
	}
	importWrite(t, root, "project/repeat.png", "changed")
	if _, err = AuditImportPlan(context.Background(), plan, root); err == nil {
		t.Fatal("changed plan accepted")
	}
}
