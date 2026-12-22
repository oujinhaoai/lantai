package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/oujinhaoai/lantai/internal/contract/ids"
)

func TestWorksetHandoffNoImplicitGraphOrRepair(t *testing.T) {
	dir, pre := comfyFixture(t, `{"1":{"class_type":"SaveImage"}}`, true)
	request := filepath.Join(t.TempDir(), "request.json")
	in := WorksetHandoffInput{ComfyPreflightInput: pre}
	if err := SaveState(request, in); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := InspectWorksetHandoff(ctx, request, dir, nil); !errors.Is(err, context.Canceled) {
		t.Fatal("ignored cancellation", err)
	}
	missing := filepath.Join(dir, "missing")
	out, err := InspectWorksetHandoff(t.Context(), request, missing, nil)
	if err != nil || out.LocalBytes.MissingCount != pre.Workset.FileCount || !out.WorkflowInReceipt || len(out.Nodes) != 0 {
		t.Fatal(out, err)
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatal("created missing directory")
	}
	if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(pre.Workflow)), []byte("different and not JSON"), 0600); err != nil {
		t.Fatal(err)
	}
	out, err = InspectWorksetHandoff(t.Context(), request, dir, nil)
	if err != nil || out.LocalBytes.ChangedCount != 1 || len(out.Nodes) != 0 || out.WorkflowSHA256 != "" {
		t.Fatal("changed graph was interpreted", out, err)
	}
	if err := SaveState(request, map[string]any{"workset": pre.Workset}); err != nil {
		t.Fatal(err)
	}
	out, err = InspectWorksetHandoff(t.Context(), request, dir, nil)
	if err != nil || out.RuntimeInventory.Reason != "workflow_not_selected" || out.LocalBytes.ChangedCount != 1 || len(out.Nodes) != 0 {
		t.Fatal(out, err)
	}
}

func TestWorksetHandoffUnsafeAndAmbiguousInputs(t *testing.T) {
	dir, pre := comfyFixture(t, `{"1":{"class_type":"LoadImage","inputs":{"image":"hero.png"}}}`, true)
	request := filepath.Join(t.TempDir(), "request.json")
	in := WorksetHandoffInput{ComfyPreflightInput: pre}
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range [][]byte{
		bytes.Replace(raw, []byte(`"workflow":`), []byte(`"workflow":"hidden.json","workflow":`), 1),
		bytes.Replace(raw, []byte(`"sha256":`), []byte(`"SHA256":"overridden","sha256":`), 1),
		bytes.Replace(raw, []byte(`"workset":`), []byte(`"unexpected":true,"workset":`), 1),
		bytes.Replace(raw, []byte(`"completed"`), []byte(`"partial"`), 1),
		bytes.Replace(raw, []byte(`"scene/workflow.json"`), []byte(`"/outside.json"`), 1),
		append(raw, []byte(` {}`)...),
	} {
		if err := WritePrivate(request, bad); err != nil {
			t.Fatal(err)
		}
		if got, err := InspectWorksetHandoff(t.Context(), request, dir, nil); err == nil || got.Schema != "" {
			t.Fatal("invalid handoff request accepted")
		}
	}
	if err := WritePrivate(request, raw); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "input"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(request, filepath.Join(dir, "input", "hero.png")); err != nil {
		t.Skip("symlink unavailable", err)
	}
	out, err := InspectWorksetHandoff(t.Context(), request, dir, nil)
	if err != nil || len(out.Nodes) != 1 || out.Nodes[0].LocalBytes != "unsafe_or_unavailable" || out.LocalBytes.UnavailableCount != 1 {
		t.Fatal(out, err)
	}
}

func TestWorksetHandoffInventoryIdentityAndAge(t *testing.T) {
	now := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	scope := string(ids.New())
	m := RuntimeModel{Category: "loras", Name: "set/name.pt", ResolvedPath: "loras/set/name.pt", SHA256: sha("opaque")}
	in := &StaticRuntimeInventory{ScopeID: scope, ObservedAt: now.Add(-24 * time.Hour).Format(time.RFC3339), Models: []RuntimeModel{m}}
	idx, err := indexRuntime(scope, in)
	if err != nil || idx.observe(now).Reason != "inventory_stale" || idx.observe(now.Add(-time.Second)).State != "observed" {
		t.Fatal(idx, err)
	}
	for _, edit := range []func(*StaticRuntimeInventory){
		func(i *StaticRuntimeInventory) { i.Models = append(i.Models, m) },
		func(i *StaticRuntimeInventory) { i.Models[0].Name = "../escape.pt" },
		func(i *StaticRuntimeInventory) { i.Models[0].SHA256 = "invalid" },
		func(i *StaticRuntimeInventory) { i.ScopeID = "https://private.invalid/" },
		func(i *StaticRuntimeInventory) { i.Nodes = map[string]string{"LoadImage": "/private/path"} },
	} {
		sample := *in
		sample.Models = []RuntimeModel{m}
		edit(&sample)
		if _, err := indexRuntime(scope, &sample); err == nil {
			t.Fatal("invalid resolution accepted")
		}
	}
}
