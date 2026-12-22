package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/oujinhaoai/lantai/internal/contract/canonjson"
	dc "github.com/oujinhaoai/lantai/internal/contract/device"
	"github.com/oujinhaoai/lantai/internal/contract/digest"
	"github.com/oujinhaoai/lantai/internal/contract/errcode"
	"github.com/oujinhaoai/lantai/internal/contract/execution"
	"github.com/oujinhaoai/lantai/internal/contract/ids"
	tc "github.com/oujinhaoai/lantai/internal/contract/tasks"
	"github.com/oujinhaoai/lantai/internal/tasks"
	"github.com/oujinhaoai/lantai/internal/transport/runnerview"
)

// One already assigned render UUID, not a request to generate a new one.
type renderSelection struct {
	ProjectID       ids.ID        `json:"project_id"`
	TaskID          ids.ID        `json:"task_id"`
	TaskRevision    int64         `json:"task_revision"`
	RunID           ids.ID        `json:"run_id"`
	AttemptID       ids.ID        `json:"attempt_id"`
	NodeID          ids.ID        `json:"node_id"`
	PromptID        string        `json:"prompt_id"`
	ComfyVersion    string        `json:"comfy_version"`
	ComfyPlanDigest digest.Digest `json:"comfy_plan_digest"`
	DispatchBoot    digest.Digest `json:"dispatch_boot_digest,omitempty"`
	Width           int           `json:"width"`
	Height          int           `json:"height"`
	MaxBytes        int64         `json:"max_output_bytes"`
	ExpectedSHA     string        `json:"expected_sha256,omitempty"`
}

func (s renderSelection) validSelection() bool {
	return s.ProjectID.Valid() && s.TaskID.Valid() && s.TaskRevision > 0 && s.TaskRevision <= 1<<53-1 &&
		s.RunID.Valid() && s.AttemptID.Valid() && s.NodeID.Valid() && validComfyUUID(s.PromptID) && s.ComfyPlanDigest.Valid() &&
		(s.ComfyVersion == "0.42.5" || s.ComfyVersion == "0.47.0") && (s.DispatchBoot == "" || s.DispatchBoot.Valid()) &&
		s.Width > 0 && s.Width <= 2048 && s.Height > 0 && s.Height <= 2048 && s.MaxBytes > 0 && s.MaxBytes <= MaxJSONBytes &&
		(s.ExpectedSHA == "" || digest.ValidHex(s.ExpectedSHA))
}

// Safe to compare across machines. No origin, path, prompt, workspace binding,
// lease material, model names, device alias or task title leaves the reader.
type renderBinding struct {
	renderSelection
	InstanceID         ids.ID        `json:"instance_id"`
	OwnerDigest        digest.Digest `json:"owner_digest"`
	InputDigest        digest.Digest `json:"input_snapshot_digest"`
	WorksetDigest      digest.Digest `json:"workset_digest"`
	FixedDigest        digest.Digest `json:"fixed_inputs_digest"`
	WorkflowSHA        string        `json:"workflow_sha256"`
	WorkflowPathDigest digest.Digest `json:"workflow_path_digest"`
	GraphDigest        digest.Digest `json:"graph_digest"`
	InventoryDigest    digest.Digest `json:"inventory_digest"`
	InventoryAt        string        `json:"inventory_observed_at"`
}

func (b renderBinding) fresh() bool {
	at, err := time.Parse(time.RFC3339Nano, b.InventoryAt)
	age := time.Since(at)
	return err == nil && age >= 0 && age < 24*time.Hour
}

func (b renderBinding) valid() bool {
	_, err := time.Parse(time.RFC3339Nano, b.InventoryAt)
	return b.validSelection() && b.InstanceID.Valid() && b.OwnerDigest.Valid() && b.InputDigest.Valid() &&
		b.WorksetDigest.Valid() && b.FixedDigest.Valid() && digest.ValidHex(b.WorkflowSHA) && b.WorkflowPathDigest.Valid() &&
		b.GraphDigest.Valid() && b.InventoryDigest.Valid() && err == nil
}

// Use the same canonicalization as the workset and the submitted graph.
func renderDigest(v any) digest.Digest {
	raw, err := canonjson.CanonicalizeValue(v)
	if err != nil {
		return ""
	}
	return digest.Of(raw)
}

func decodeRender(raw []byte, out any) error {
	doc, err := canonjson.Decode(raw)
	if err != nil || !handoffFieldNames(doc) || decodeAssetJSON(raw, out) != nil {
		return runnerInvalid("invalid or ambiguous private handoff JSON")
	}
	return nil
}

func readRender(path string, out any) error {
	raw, err := ReadPrivate(path)
	if err != nil {
		return runnerInvalid("select an existing private handoff file")
	}
	return decodeRender(raw, out)
}

func (c *Client) prepareRender(ctx context.Context, input, directory string) (renderBinding, error) {
	var in struct {
		renderSelection
		Handoff WorksetHandoffInput `json:"handoff"`
	}
	var b renderBinding
	if err := readRender(input, &in); err != nil {
		return b, err
	}
	h := in.Handoff
	if !in.validSelection() || validateHandoffInput(h) != nil || !strings.HasPrefix(h.Workflow, "scene/") || h.ComfyInputRoot != "input" || h.RuntimeScopeID != string(in.NodeID) ||
		h.Workset.Origin != c.Origin() || len(h.Workset.Entries) > 100 || h.Workset.FileCount > 100 ||
		h.Workset.TotalBytes > 64<<30 || validateProductionFiles(WorksetPlan(h.Workset)) != nil {
		return b, runnerInvalid("select one fixed production workset, node, task, run, attempt and PNG output")
	}
	for category, root := range h.ModelRoots {
		if productionModelRoots()[category] != root {
			return b, runnerInvalid("model roots must match the original production layout")
		}
	}
	report, err := inspectWorksetHandoff(ctx, h, directory, nil)
	if err != nil || len(report.Blockers) != 0 || !report.LocalBytes.Complete || !report.WorkflowInReceipt ||
		report.Format != "comfy-api" || report.RuntimeInventory.State != "observed" {
		return b, runnerInvalid("resolve workset handoff blockers and select a fixed API graph with a scoped inventory")
	}
	// A pull receipt alone is editable. Compare its exact files and manifest
	// digests to the current authorized views, without issuing read grants.
	plan, err := c.inspectWorkset(ctx, h.Workset.definition(), 100, 64<<30)
	if err != nil {
		return b, renderReadError(err)
	}
	for _, entry := range plan.Entries {
		for i := range entry.Files {
			entry.Files[i].State = "verified"
		}
	}
	if renderDigest(plan.Entries) != renderDigest(h.Workset.Entries) {
		return b, runnerInvalid("fixed manifests or file digests differ")
	}
	j := comfyJournal{PromptID: in.PromptID}
	err = withLocalWorkset(directory, func(root *os.Root) error {
		if root == nil {
			return os.ErrNotExist
		}
		files, err := readDependencySources(ctx, root, []string{h.Workflow})
		if err != nil || importSHA(files[0].Bytes) != report.WorkflowSHA256 {
			return runnerInvalid("workflow changed")
		}
		return j.bindComfyGraph(files[0].Bytes, report.WorkflowSHA256, nil)
	})
	if err != nil {
		return b, runnerInvalid("cannot bind the selected API graph to this prompt")
	}
	var refs []ids.PermanentRef
	for _, e := range plan.Entries {
		refs = append(refs, ids.PermanentRef{InstanceID: ids.ID(e.InstanceID), AssetID: ids.ID(e.AssetID), VersionID: ids.ID(e.VersionID)})
	}
	inputDigest, err := tc.SnapshotDigest(refs)
	if err != nil {
		return b, runnerInvalid("invalid fixed task inputs")
	}
	b = renderBinding{renderSelection: in.renderSelection, InstanceID: ids.ID(report.WorksetInstanceID), InputDigest: inputDigest,
		WorksetDigest: plan.InputDigest, FixedDigest: renderDigest(plan.Entries), WorkflowSHA: report.WorkflowSHA256,
		WorkflowPathDigest: digest.Of([]byte(h.Workflow)), GraphDigest: j.GraphDigest, InventoryDigest: renderDigest(h.RuntimeInventory),
		InventoryAt: report.RuntimeInventory.ObservedAt}
	return b, nil
}

// Never include a transport error, URL, session, or private path in a receipt.
func renderReadError(err error) error {
	var api *APIError
	if errors.As(err, &api) && (api.Status == 401 || api.Status == 403 || api.Status == 404) {
		return errcode.New(errcode.Forbidden, "original authorized views required")
	}
	return errcode.New(errcode.OperationNeedsReconciliation, "original observations unavailable; retain the attempt and do not redispatch")
}

// The core, including its server clock, decides which attempt is current.
// This digest is only a binding for a local comparison, never a write grant.
func (c *Client) renderOwners(ctx context.Context, b renderBinding, latest *RenderReceipt) (digest.Digest, error) {
	instance, err := c.worksetInstance(ctx)
	if err != nil {
		return "", renderReadError(err)
	}
	if instance != string(b.InstanceID) {
		return "", nil
	}
	get := func(path string, out any) error {
		r, err := c.Do(ctx, http.MethodGet, "/api/v1/"+path, nil, Options{})
		if err != nil {
			return renderReadError(err)
		}
		if r.Decode(out) != nil {
			return runnerInvalid("invalid owner view")
		}
		return nil
	}
	var node dc.Device
	if err := get("devices/"+string(b.NodeID), &node); err != nil {
		return "", err
	}
	if latest != nil && latest.Observation.SourceDigest != renderDigest([]any{c.Origin(), node.ID, node.WorkspaceBinding}) {
		return "", nil
	}
	var v tasks.View
	if err := get("tasks/"+string(b.TaskID), &v); err != nil {
		return "", err
	}
	task, err := runnerview.Task(v, b.ProjectID, b.TaskID, b.TaskRevision)
	a := v.Attempt
	if err != nil || node.ID != b.NodeID || node.ProjectID != b.ProjectID || node.State != "active" || node.Revision < 1 ||
		task.Revision != b.TaskRevision || task.Type != "produce" || task.State != "claimed" || task.SeatState != "claimed" ||
		v.Meta.CancelRequested || task.AttemptState != "active" || task.AttemptID != b.AttemptID || task.UnresolvedEffects != 0 ||
		a == nil || a.Fence.LeaseFence < 1 || a.Fence.RecoveryEpoch < 1 || a.Fence != (execution.Fence{TaskID: b.TaskID, AttemptID: b.AttemptID, LeaseFence: v.Seat.LastLeaseFence, RecoveryEpoch: v.Seat.RecoveryEpoch}) ||
		v.Task.Input.Validate() != nil || v.Task.Input.Digest != b.InputDigest || len(v.Task.ExpectedOutputs) != 1 ||
		v.Task.ExpectedOutputs[0].AssetType != "image" || v.Task.ExpectedOutputs[0].CandidateCount != 1 {
		return "", nil
	}
	q := url.Values{"project_id": {string(b.ProjectID)}, "task_id": {string(b.TaskID)}}
	for {
		var page runnerview.StatusPage
		if err := get("runner/status?"+q.Encode(), &page); err != nil {
			return "", err
		}
		if page.ProjectID != b.ProjectID || page.Task != task || page.TaskRound != v.Meta.Round || len(page.Items) > runnerview.Limit {
			return "", nil
		}
		i := slices.IndexFunc(page.Items, func(r runnerview.Run) bool { return r.ID == b.RunID })
		if i >= 0 {
			row := page.Items[i]
			if row.TaskRound != v.Meta.Round || row.AttemptID != b.AttemptID || row.InputDigest != b.InputDigest ||
				row.RunState != string(execution.RunRunning) || row.TerminationConfirmed || row.UnresolvedEffects != 0 ||
				row.Handoff != "" || row.BudgetLimits.ArtifactBytes < b.MaxBytes {
				return "", nil
			}
			return renderDigest([]any{c.Origin(), a.Fence, v.Seat.ID, v.Meta.Round, v.Task.ExpectedOutputs, node.Revision, node.WorkspaceBinding}), nil
		}
		if page.Complete || !page.NextCursor.Valid() || string(page.NextCursor) <= q.Get("after") || page.NextCursor >= b.RunID {
			return "", nil
		}
		q.Set("after", string(page.NextCursor))
	}
}

const renderHandoffSchema = "lantai.client-render-handoff/v1"

type renderObservation struct {
	SourceDigest   digest.Digest `json:"source_digest"`
	BindingDigest  digest.Digest `json:"binding_digest"`
	PreviousDigest digest.Digest `json:"previous_digest"`
	AttemptID      ids.ID        `json:"attempt_id"`
	PromptID       string        `json:"prompt_id"`
	GraphDigest    digest.Digest `json:"graph_digest"`
	WorksetDigest  digest.Digest `json:"workset_digest"`
	NodeID         ids.ID        `json:"node_id"`
	Boot           string        `json:"boot_evidence"`
	Acknowledged   bool          `json:"prompt_acknowledged"`
	Phase          string        `json:"phase"`
	ImageSHA       string        `json:"image_sha256,omitempty"`
	RecordSHA      string        `json:"record_sha256,omitempty"`
}

type RenderReceipt struct {
	Observation renderObservation `json:"observation"`
	Digest      digest.Digest     `json:"receipt_digest"`
}

type renderHistory struct {
	Schema        string         `json:"schema"`
	Binding       renderBinding  `json:"binding"`
	BindingDigest digest.Digest  `json:"binding_digest"`
	Latest        *RenderReceipt `json:"latest,omitempty"`
}

// The saved facts are a comparison cache. Recompute the view on every read.
type RenderStatus struct {
	renderHistory
	State               string `json:"state"`
	LocalOutputBytes    string `json:"local_output_bytes"`
	TechnicalQA         string `json:"technical_qa"`
	RemoteBytes         string `json:"remote_bytes"`
	RemoteRights        string `json:"remote_rights"`
	Execution           string `json:"execution"`
	HumanReview         string `json:"human_review"`
	ExecutionAuthorized bool   `json:"execution_authorized"`
}

func (h renderHistory) head() digest.Digest {
	if h.Latest == nil {
		return h.BindingDigest
	}
	return h.Latest.Digest
}

func (h renderHistory) valid() bool {
	return h.Schema == renderHandoffSchema && h.Binding.valid() && h.BindingDigest.Valid() &&
		h.BindingDigest == renderDigest(h.Binding) && (h.Latest == nil || h.matches(*h.Latest))
}

func (h renderHistory) matches(r RenderReceipt) bool {
	o, b := r.Observation, h.Binding
	if !o.SourceDigest.Valid() || !r.Digest.Valid() || r.Digest != renderDigest(o) || !o.PreviousDigest.Valid() || o.BindingDigest != h.BindingDigest ||
		o.AttemptID != b.AttemptID || o.PromptID != b.PromptID || o.GraphDigest != b.GraphDigest ||
		o.WorksetDigest != b.WorksetDigest || o.NodeID != b.NodeID {
		return false
	}
	switch o.Boot {
	case "same_boot", "changed_boot":
		if b.DispatchBoot == "" {
			return false
		}
	case "unknown_boot", "node_or_runtime_unobserved":
	default:
		return false
	}
	if o.Boot == "changed_boot" || o.Boot == "node_or_runtime_unobserved" || b.DispatchBoot != "" && o.Boot == "unknown_boot" {
		if o.Phase != "unresolved" {
			return false
		}
	}
	switch o.Phase {
	case "candidate":
		return digest.ValidHex(o.ImageSHA) && digest.ValidHex(o.RecordSHA) && (b.ExpectedSHA == "" || b.ExpectedSHA == o.ImageSHA)
	case "dispatched", "running", "unresolved", "render_failed":
		return o.ImageSHA == "" && o.RecordSHA == ""
	default:
		return false
	}
}

func (h renderHistory) status(current, checked bool) RenderStatus {
	out := RenderStatus{renderHistory: h, State: "prepared", TechnicalQA: "unknown", LocalOutputBytes: "unknown",
		RemoteBytes: "unknown", RemoteRights: "unknown", Execution: "unknown", HumanReview: "unobserved"}
	if !current {
		out.State = "stale"
	} else if h.Latest != nil {
		o := h.Latest.Observation
		out.State = "unresolved"
		switch o.Phase {
		case "candidate":
			out.State, out.TechnicalQA = "candidate", "png_decode_dimensions_pass"
			if checked {
				out.LocalOutputBytes = "verified"
			}
		case "render_failed":
			out.State = "rejected"
		case "running":
			out.State = "observed"
		case "dispatched":
			if o.Acknowledged {
				out.State = "submitted"
			}
		}
	}
	return out
}

func (b renderBinding) checkImage(root *os.Root, sha string) (int, error) {
	raw, err := ReadPrivateFromRoot(root, "rendered.png")
	if err != nil || int64(len(raw)) > b.MaxBytes || importSHA(raw) != sha || (b.ExpectedSHA != "" && b.ExpectedSHA != sha) {
		return 0, errcode.New(errcode.HashMismatch, "private rendered.png missing or differs from the selected output")
	}
	if err = checkComfyPNG(raw, b.Width, b.Height); err != nil {
		return 0, err
	}
	return len(raw), nil
}

// ExportRenderReceipt only reads an explicitly selected local ComfyUI journal.
// In particular the journal's stored workspace and origin are never opened.
func ExportRenderReceipt(input, directory string) (RenderReceipt, error) {
	var status RenderStatus
	var out RenderReceipt
	if readRender(input, &status) != nil || !status.valid() || status.State == "stale" {
		return out, runnerInvalid("original current handoff status required")
	}
	b := status.Binding
	err := withLocalWorkset(directory, func(root *os.Root) error {
		if root == nil {
			return os.ErrNotExist
		}
		var j comfyJournal
		raw, err := ReadPrivateFromRoot(root, "comfy.json")
		if err != nil || decodeAssetJSON(raw, &j) != nil || j.Schema != "lantai.client-comfy-production/v1" ||
			j.Origin != j.Workset.Origin || j.PlanDigest != b.ComfyPlanDigest || j.NodeID != b.NodeID || j.PromptID != b.PromptID || j.WorkflowSHA256 != b.WorkflowSHA ||
			j.Workset.InputDigest != b.WorksetDigest || renderDigest(j.Workset.Entries) != b.FixedDigest ||
			j.GraphDigest != b.GraphDigest || j.DispatchBoot != b.DispatchBoot || j.BootChanged != (j.BootEvidence == "changed_boot") {
			return runnerInvalid("original render binding differs")
		}
		// Require the exact journal shape, including case-sensitive keys.
		canon, err := canonjson.Canonicalize(raw)
		if err != nil || digest.Of(canon) != renderDigest(j) || renderDigest(j.Graph) != b.GraphDigest {
			return runnerInvalid("invalid journal or graph")
		}
		if _, _, _, err := comfyReceiptInventory(j.Workset); err != nil {
			return err
		}
		o := renderObservation{SourceDigest: renderDigest([]any{j.Origin, j.NodeID, importSHA([]byte(j.Workspace))}),
			BindingDigest: status.BindingDigest, PreviousDigest: status.head(), AttemptID: b.AttemptID,
			PromptID: j.PromptID, NodeID: j.NodeID, GraphDigest: j.GraphDigest, WorksetDigest: j.Workset.InputDigest,
			Phase: j.Phase, Acknowledged: j.Acknowledged, Boot: j.BootEvidence}
		if j.Phase == "archive" || j.Phase == "archived" {
			size, err := b.checkImage(root, j.ImageSHA)
			if err != nil {
				return err
			}
			record, err := ReadPrivateFromRoot(root, "run.json")
			var selected struct {
				Workflow string `json:"workflow"`
				Output   struct {
					Filename string `json:"filename"`
				} `json:"output"`
			}
			if err != nil || importSHA(record) != j.RecordSHA || json.Unmarshal(record, &selected) != nil ||
				digest.Of([]byte(selected.Workflow)) != b.WorkflowPathDigest || !j.outputNameMatches(selected.Output.Filename) {
				return runnerInvalid("render evidence differs")
			}
			expected, err := j.renderRecord(b.ComfyVersion, selected.Workflow, selected.Output.Filename, size, b.Width, b.Height)
			if err != nil || !bytes.Equal(record, expected) {
				return runnerInvalid("render record differs from fixed inputs, graph or output")
			}
			o.Phase, o.ImageSHA, o.RecordSHA = "candidate", j.ImageSHA, j.RecordSHA
		}
		// Re-exporting unchanged facts with a newer status is still a replay.
		if status.Latest != nil {
			prior := status.Latest.Observation
			prior.PreviousDigest = o.PreviousDigest
			if prior == o {
				out = *status.Latest
				return nil
			}
		}
		out = RenderReceipt{Observation: o, Digest: renderDigest(o)}
		if !status.matches(out) {
			return runnerInvalid("inconsistent observation")
		}
		return nil
	})
	if err != nil {
		return RenderReceipt{}, runnerInvalid("cannot match the selected private ComfyUI attempt and evidence")
	}
	return out, nil
}

func (h *renderHistory) compare(receipt RenderReceipt, directory string) (bool, error) {
	if !h.matches(receipt) {
		return false, errcode.New(errcode.RefMismatch, "receipt does not match the original attempt or evidence")
	}
	o := receipt.Observation
	replay := h.Latest != nil && receipt == *h.Latest
	if !replay {
		if o.PreviousDigest != h.head() {
			return false, errcode.New(errcode.IdempotencyConflict, "stale or conflicting observation; retain the original receipt")
		}
		if h.Latest != nil {
			old := h.Latest.Observation
			if old.Phase == "candidate" || old.Phase == "render_failed" || old.Boot == "changed_boot" ||
				old.Acknowledged && !o.Acknowledged || o.Phase == "dispatched" && old.Phase != "dispatched" {
				return false, errcode.New(errcode.IdempotencyConflict, "cannot replace prior attempt evidence")
			}
		}
	}
	if o.Phase == "candidate" {
		if directory == "" {
			return false, runnerInvalid("select a private directory containing rendered.png")
		}
		if err := withLocalWorkset(directory, func(root *os.Root) error {
			if root == nil {
				return os.ErrNotExist
			}
			_, err := h.Binding.checkImage(root, o.ImageSHA)
			return err
		}); err != nil {
			return false, errcode.New(errcode.HashMismatch, "candidate bytes, PNG format or dimensions differ")
		}
	}
	h.Latest = &receipt
	return !replay, nil
}

// RenderHandoff persists only the compact original binding and most recent
// observation. No task, execution, upload, grant or ComfyUI mutation is made.
func (c *Client) RenderHandoff(ctx context.Context, action, input, directory, state string) (RenderStatus, error) {
	var zero RenderStatus
	var h renderHistory
	if action == "handoff-status" {
		if input != "" || directory != "" || readRender(state, &h) != nil || !h.valid() {
			return zero, runnerInvalid("select only the original private handoff state")
		}
		owner, err := c.renderOwners(ctx, h.Binding, h.Latest)
		if err != nil {
			return zero, err
		}
		return h.status(owner == h.Binding.OwnerDigest && h.Binding.fresh(), false), nil
	}
	if state == "" || input == "" || action != "handoff-prepare" && action != "handoff-reconcile" || action == "handoff-prepare" && directory == "" {
		return zero, runnerInvalid("select private input, separate handoff state and required directory")
	}
	path, err := filepath.Abs(state)
	source, sourceErr := filepath.Abs(input)
	dir, dirErr := filepath.Abs(directory)
	if err != nil || sourceErr != nil || dirErr != nil || importDisjoint(path, source) != nil ||
		directory != "" && importDisjoint(path, dir) != nil {
		return zero, runnerInvalid("keep handoff state separate from working files")
	}
	file, err := OpenPinnedPrivateOutput(path)
	if err != nil {
		return zero, runnerInvalid("select a separate private handoff state")
	}
	defer file.Close()
	unlock, err := file.lockState()
	if err != nil {
		return zero, runnerInvalid("cannot lock private handoff state")
	}
	defer unlock()
	raw, err := ReadPrivateFromRoot(file.root, file.name)
	newState := errors.Is(err, os.ErrNotExist)
	if !newState && (err != nil || decodeRender(raw, &h) != nil || !h.valid()) {
		return zero, runnerInvalid("invalid original handoff state")
	}
	changed := false
	b := h.Binding
	if action == "handoff-prepare" {
		b, err = c.prepareRender(ctx, input, directory)
	} else if newState {
		return zero, runnerInvalid("original handoff state required")
	} else {
		var receipt RenderReceipt
		if err = readRender(input, &receipt); err == nil {
			changed, err = h.compare(receipt, directory)
		}
	}
	if err != nil {
		return zero, err
	}
	owner, err := c.renderOwners(ctx, b, h.Latest)
	if err != nil {
		return zero, err
	}
	if !owner.Valid() || !newState && owner != h.Binding.OwnerDigest || !b.fresh() {
		return zero, errcode.New(errcode.LeaseStale, "original attempt, registration or observation no longer current")
	}
	b.OwnerDigest = owner
	if newState {
		h = renderHistory{Schema: renderHandoffSchema, Binding: b, BindingDigest: renderDigest(b)}
	} else if b != h.Binding {
		return zero, errcode.New(errcode.IdempotencyConflict, "preserve original handoff selection and state")
	}
	if !h.valid() || ctx.Err() != nil {
		return zero, runnerInvalid("incomplete handoff observation")
	}
	if newState {
		raw, err = json.Marshal(h)
		if err == nil {
			err = file.WriteOriginal(raw)
		}
	} else if changed {
		err = file.saveState(h)
	}
	if err != nil {
		return zero, runnerInvalid("preserve original handoff state and inspect before retrying")
	}
	return h.status(true, action == "handoff-reconcile"), nil
}
