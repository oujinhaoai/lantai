package integration

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/oujinhaoai/lantai/internal/catalog"
	"github.com/oujinhaoai/lantai/internal/catalog/manifest"
	"github.com/oujinhaoai/lantai/internal/client"
	ae "github.com/oujinhaoai/lantai/internal/contract/agentexec"
	"github.com/oujinhaoai/lantai/internal/contract/canonjson"
	"github.com/oujinhaoai/lantai/internal/contract/clock"
	dc "github.com/oujinhaoai/lantai/internal/contract/device"
	"github.com/oujinhaoai/lantai/internal/contract/digest"
	"github.com/oujinhaoai/lantai/internal/contract/execution"
	"github.com/oujinhaoai/lantai/internal/contract/ids"
	tc "github.com/oujinhaoai/lantai/internal/contract/tasks"
	"github.com/oujinhaoai/lantai/internal/identity"
	"github.com/oujinhaoai/lantai/internal/storage"
	"github.com/oujinhaoai/lantai/internal/storage/transfer"
	"github.com/oujinhaoai/lantai/internal/tasks"
)

// Real CLI processes, core, device enrollment and manual TaskRun. Only the
// loopback renderer is simulated. It drops the one POST response deliberately.
func TestProductionHandoffCLI(t *testing.T) {
	ctx := t.Context()
	bin := buildConsistencyCLI(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	path := func(name string) string { return filepath.Join(base, name) }
	runtime, journal, copyDir := path("runtime"), path("comfy"), path("copy")
	e := newEnv(t, storage.Config{}, transfer.Limits{})
	project := e.project.ProjectID
	e.setRole(e.admin.Context.PrincipalID, identity.RoleOwner, true)
	graph := []byte(`{"1":{"class_type":"LoadImage","inputs":{"image":"synthetic.png"}},"3":{"class_type":"SaveImage","inputs":{"images":["1",0],"filename_prefix":"PRIVATE-original"}}}`)
	png := productionPNG(t, 8, 8)
	work := client.WorksetInput{Schema: client.WorksetSchema, Entrypoints: []string{"scene/workflow.json"}}
	var refs []ids.PermanentRef
	for _, item := range []struct {
		dir, file string
		kind      manifest.AssetType
		data      []byte
	}{
		{"scene", "workflow.json", manifest.TypeConfig, graph}, {"input", "synthetic.png", manifest.TypeImage, png},
	} {
		v, err := e.catalog.CommitVersion(ctx, catalog.VersionRequest{Who: e.admin.Context, IdempotencyKey: e.key(), UploadID: e.upload(e.admin.Context, item.data), Slug: "fixed-" + item.dir,
			Content: catalog.ContentInput{AssetType: item.kind, Rights: rightsOwned(), Files: []manifest.InputFile{{Path: item.file, Role: "primary", SHA256: shaOf(item.data), Size: int64(len(item.data))}}}})
		if err != nil {
			t.Fatal(err)
		}
		refs = append(refs, v.Ref)
		work.Entries = append(work.Entries, client.WorksetEntry{AssetID: string(v.AssetID), VersionID: string(v.VersionID), Destination: item.dir})
	}
	app := reopenApplication(t, e)
	origin := "http://" + assetRemoteServers(t, app).Addresses.API
	worker, err := e.id.Login(ctx, identity.LoginRequest{Name: "ada", Password: adminPassword, Code: e.fresh(), Channel: identity.ChannelCLI, Scopes: []identity.Scope{identity.ScopeRead, identity.ScopeIngest, identity.ScopeOrganize}, Projects: []ids.ID{project}, TTL: 10 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	human := e.login()
	claim, err := app.DeviceClaim(ctx, worker.Context, e.key(), dc.Claim{ProjectID: project, Alias: "fixture", WorkspaceAlias: "selected", WorkspaceBinding: shaOf([]byte(runtime)), Actions: []string{"import.plan"}})
	if err != nil {
		t.Fatal(err)
	}
	node, err := app.DeviceApprove(ctx, human.Context, e.key(), claim.Device.ID, dc.ApproveDevice{ExpectedRevision: claim.Device.Revision, ClaimCode: claim.ClaimCode, WorkspaceAlias: claim.Device.WorkspaceAlias, WorkspaceBinding: claim.Device.WorkspaceBinding})
	if err != nil {
		t.Fatal(err)
	}
	c, err := client.New(client.Config{BaseURL: origin, AllowHTTP: true, SessionToken: human.Token})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	pull, err := c.PullWorkset(ctx, work, copyDir, "generative_input")
	if err != nil {
		t.Fatal(err)
	}
	mock := &comfyMock{t: t, directory: runtime, result: png, version: "0.47.0", boot: "PRIVATE-boot", queued: true}
	server := httptest.NewServer(mock)
	defer server.Close()
	rights, _ := json.Marshal(rightsOwned())
	p := client.ComfyProductionPlan{ProjectID: project, Workset: work, Workflow: "scene/workflow.json", Endpoint: server.URL, Version: mock.version, NodeID: node.ID, Slug: "image-return", Rights: rights,
		MaxInputBytes: 1 << 20, MaxOutputBytes: 1 << 20, Width: 8, Height: 8, WaitMS: 1000}
	f := &flowEnv{env: e, tasks: app.Tasks, owner: human.Context}
	create, err := app.Tasks.Create(ctx, human.Context, e.key(), tasks.CreateRequest{ProjectID: project, Type: "produce", Title: "PRIVATE-task", InputRefs: refs, Role: identity.RoleOwner,
		ExpectedOutputs: []tc.OutputRequirement{{Slug: p.Slug, AssetType: "image", CandidateCount: 1}}, AcceptanceCriteria: []string{"synthetic only"}})
	if err != nil {
		t.Fatal(err)
	}
	a := f.claim(human.Context, create.TaskID)
	view := f.task(create.TaskID)
	start := ae.StartRequest{Header: ae.Header{Action: execution.ActStart, Protocol: execution.AgentExecution, OperationID: ids.New(), Fence: a.Fence}, TaskRunID: ids.New(), BudgetID: ids.New(), Input: view.Task.Input,
		Profile: ae.ExecutionProfile{Contract: "lantai.execution-profile/v1", ID: ids.New(), Revision: 1, AdapterKind: "manual_cli", AdapterVersion: "1.0.0",
			PlaybookRefs: []ids.PermanentRef{}, SkillDigests: []digest.Digest{}, RequiredCapabilities: []string{"manual_session"}, AllowedTools: []string{}, NetworkPolicy: "none", NetworkAllowlist: []string{}, ResultSchema: "lantai.agent-result/v1",
			BudgetLimits: ae.BudgetLimits{WallTimeMS: 60000, Concurrency: 1, ModelCalls: 1, ArtifactBytes: p.MaxOutputBytes}}}
	start.ExecutionKey, _ = ae.ExecutionKey(start.TaskRunID, a.ID)
	start.RequestHash, _ = ae.RequestHash(start)
	if _, err = app.Execution.Start(ctx, human.Context, e.key(), start); err != nil {
		t.Fatal(err)
	}

	first, err := c.RunComfyProduction(ctx, p, runtime, journal)
	if err == nil || first.State != "running" || first.Acknowledged || mock.count() != 1 {
		t.Fatalf("lost response and queue: %v %+v", err, first)
	}
	h := client.WorksetHandoffInput{ComfyPreflightInput: client.ComfyPreflightInput{Workset: pull, Workflow: p.Workflow, ComfyInputRoot: "input"},
		RuntimeScopeID: string(node.ID), RuntimeInventory: &client.StaticRuntimeInventory{ScopeID: string(node.ID), ObservedAt: time.Now().UTC().Add(-time.Minute).Format(time.RFC3339), Nodes: map[string]string{"LoadImage": p.Version, "SaveImage": p.Version}}}
	rawPlan, err := canonjson.CanonicalizeValue(p)
	if err != nil {
		t.Fatal(err)
	}
	plan := map[string]any{"comfy_plan_digest": digest.Of(rawPlan), "project_id": project, "task_id": create.TaskID, "task_revision": view.Task.Revision, "run_id": start.TaskRunID, "attempt_id": a.ID,
		"node_id": node.ID, "comfy_version": p.Version, "prompt_id": first.PromptID, "dispatch_boot_digest": digest.Of([]byte(mock.boot)),
		"width": 8, "height": 8, "max_output_bytes": p.MaxOutputBytes, "expected_sha256": shaOf(png), "handoff": h}
	writeJSON(t, path("plan"), plan)
	call := func(ok bool, action string, args ...string) []byte {
		t.Helper()
		args = append([]string{"runner", "handoff-" + action}, args...)
		env := consistencyEnv()
		if action == "receipt" {
			env = append(env, "LANTAI_SERVER=PRIVATE-invalid", "LANTAI_SESSION=PRIVATE-unreadable")
		} else {
			args = append(args, "--server", origin, "--allow-http", "--state", path("state"))
			env = append(env, "LANTAI_SESSION_TOKEN="+human.Token)
		}
		cmd := exec.CommandContext(ctx, bin, args...)
		cmd.Dir, cmd.Env = base, env
		data, err := cmd.CombinedOutput()
		for _, private := range []string{human.Token, origin, base, "PRIVATE-", "lease_fence", "workspace_binding", "workflow.json", "synthetic.png", "class_type"} {
			if strings.Contains(string(data), private) {
				t.Fatalf("%s disclosed private data", action)
			}
		}
		if (err == nil) != ok || !json.Valid(data) {
			t.Fatalf("%s: %v %s", action, err, data)
		}
		return data
	}
	save := func(name string, data []byte) string {
		t.Helper()
		if err := client.WritePrivate(path(name), data); err != nil {
			t.Fatal(err)
		}
		return path(name)
	}
	check := func(data []byte, state string) {
		t.Helper()
		var s client.RenderStatus
		if json.Unmarshal(data, &s) != nil || s.State != state || s.Execution != "unknown" || s.RemoteBytes != "unknown" || s.RemoteRights != "unknown" || s.HumanReview != "unobserved" || s.ExecutionAuthorized ||
			(s.TechnicalQA == "png_decode_dimensions_pass") != (state == "candidate") {
			t.Fatalf("expected %s: %s", state, data)
		}
	}
	export := func(status []byte) []byte {
		t.Helper()
		return call(true, "receipt", "--input", save("status", status), "--directory", journal)
	}
	reconcile := func(ok bool, raw []byte) []byte {
		t.Helper()
		return call(ok, "reconcile", "--input", save("observation", raw), "--directory", path("return"))
	}
	prepare := func(ok bool) []byte {
		t.Helper()
		return call(ok, "prepare", "--input", path("plan"), "--directory", copyDir)
	}
	initial := prepare(true)
	check(initial, "prepared")
	if !bytes.Equal(initial, prepare(true)) {
		t.Fatal("prepare drift")
	}
	plan["attempt_id"] = ids.New()
	writeJSON(t, path("plan"), plan)
	prepare(false)
	plan["attempt_id"] = a.ID
	queued := export(initial)
	current := reconcile(true, queued)
	check(current, "observed")
	mock.mu.Lock()
	mock.queued, mock.missing = false, true
	mock.mu.Unlock()
	if r, err := c.RunComfyProduction(ctx, p, runtime, journal); err == nil || r.State != "unresolved" {
		t.Fatal("lost history was treated as completion")
	}
	unknown := export(current)
	current = reconcile(true, unknown)
	check(current, "unresolved")
	reconcile(false, queued)
	if !bytes.Equal(current, call(true, "status")) {
		t.Fatal("status changed the original observation")
	}
	mock.mu.Lock()
	mock.missing = false
	mock.mu.Unlock()
	if r, err := c.RunComfyProduction(ctx, p, runtime, journal); err != nil || r.State != "archived" {
		t.Fatal("fixture did not reach exact history", err)
	}
	receipt := export(current)
	reconcile(false, receipt) // missing payload
	save("return/rendered.png", productionPNG(t, 9, 8))
	reconcile(false, receipt)
	save("return/rendered.png", png)
	for _, key := range []string{"attempt_id", "node_id", "prompt_id", "graph_digest", "workset_digest", "image_sha256", "binding_digest", "previous_digest", "source_digest"} {
		var r map[string]any
		if err := json.Unmarshal(receipt, &r); err != nil {
			t.Fatal(err)
		}
		o := r["observation"].(map[string]any)
		o[key] = digest.Of([]byte("different"))
		switch key {
		case "attempt_id", "node_id":
			o[key] = ids.New()
		case "prompt_id":
			o[key] = "ddeeff00-1234-4321-9876-abcdef012345"
		case "image_sha256":
			o[key] = shaOf([]byte("different"))
		}
		raw, _ := canonjson.CanonicalizeValue(o)
		r["receipt_digest"] = digest.Of(raw)
		modified, _ := json.Marshal(r)
		reconcile(false, modified)
	}
	reconcile(false, []byte(`{"PRIVATE-value":"ignored"}`))
	if !bytes.Equal(current, call(true, "status")) {
		t.Fatal("invalid receipts changed state")
	}
	candidate := reconcile(true, receipt)
	check(candidate, "candidate")
	if !bytes.Contains(candidate, []byte(`"local_output_bytes":"verified"`)) || !bytes.Equal(candidate, reconcile(true, receipt)) {
		t.Fatal("replayed candidate differs")
	}
	if !bytes.Equal(receipt, export(candidate)) {
		t.Fatal("repeat export changed receipt")
	}
	before, err := os.ReadFile(path("state"))
	if err != nil {
		t.Fatal(err)
	}
	reconcile(false, unknown)
	save("return/rendered.png", []byte("changed"))
	reconcile(false, receipt)
	save("return/rendered.png", png)
	snapshot := call(true, "status")
	check(snapshot, "candidate")
	if !bytes.Contains(snapshot, []byte(`"local_output_bytes":"unknown"`)) {
		t.Fatal("status claimed to read bytes")
	}
	expires, err := clock.Parse(a.ExpiresAt)
	if err != nil {
		t.Fatal(err)
	}
	e.clk.Set(expires)
	check(call(true, "status"), "stale")
	reconcile(false, receipt)
	after, err := os.ReadFile(path("state"))
	if err != nil || !bytes.Equal(before, after) || mock.count() != 1 || f.task(create.TaskID).Task.State != "claimed" {
		t.Fatal("stale/repeated observation changed state or dispatched")
	}
}
