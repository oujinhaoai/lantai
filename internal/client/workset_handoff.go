package client

import (
	"context"
	"os"
	"path/filepath"
	"time"

	"github.com/oujinhaoai/lantai/internal/contract/canonjson"
	"github.com/oujinhaoai/lantai/internal/contract/digest"
)

// WorksetHandoffInput extends the explicit comfy-preflight selection. Inventory
// is data supplied by the operator. It cannot select any more files to open.
type WorksetHandoffInput struct {
	ComfyPreflightInput
	RuntimeScopeID   string                  `json:"runtime_scope_id,omitempty"`
	RuntimeInventory *StaticRuntimeInventory `json:"runtime_inventory,omitempty"`
}

type WorksetHandoffReport struct {
	Schema              string             `json:"schema"`
	Scope               string             `json:"scope"`
	RemoteRights        string             `json:"remote_rights"`
	NativeReopen        string             `json:"native_reopen"`
	ExecutionAuthorized bool               `json:"execution_authorized"`
	ReceiptScope        string             `json:"receipt_scope"`
	WorksetInstanceID   string             `json:"workset_instance_id"`
	WorksetInputDigest  digest.Digest      `json:"workset_input_digest"`
	Workflow            string             `json:"workflow,omitempty"`
	WorkflowInReceipt   bool               `json:"workflow_in_receipt"`
	WorkflowSHA256      string             `json:"workflow_sha256,omitempty"`
	Format              string             `json:"format,omitempty"`
	RuntimeInventory    RuntimeObservation `json:"runtime_inventory"`
	Blockers            []HandoffBlocker   `json:"blockers"`
	Nodes               []HandoffNode      `json:"nodes"`
	LocalBytes          LocalWorksetAudit  `json:"local_bytes"`
}

type HandoffNode struct {
	Node           int    `json:"node"`
	NodeType       string `json:"node_type,omitempty"`
	NodeState      string `json:"node_state"`
	Version        string `json:"version,omitempty"`
	Input          string `json:"input,omitempty"`
	Category       string `json:"category,omitempty"`
	Path           string `json:"path,omitempty"`
	Receipt        string `json:"receipt,omitempty"`
	LocalBytes     string `json:"local_bytes,omitempty"`
	ModelState     string `json:"model_state,omitempty"`
	ResolvedPath   string `json:"resolved_path,omitempty"`
	ExpectedSHA256 string `json:"expected_sha256,omitempty"`
	ObservedSHA256 string `json:"observed_sha256,omitempty"`
}

type HandoffBlocker struct {
	Class  string `json:"class"`
	Reason string `json:"reason,omitempty"`
	Node   int    `json:"node,omitempty"`
	Path   string `json:"path,omitempty"`
	Action string `json:"action"`
}

func (out *WorksetHandoffReport) block(class, reason, action string, node int, path string) {
	out.Blockers = append(out.Blockers, HandoffBlocker{Class: class, Reason: reason, Action: action, Node: node, Path: path})
}

// Do not forward decode, path validation or OS errors containing private input.
func readHandoffInput(inputFile string, workspace *os.Root) (WorksetHandoffInput, error) {
	var in WorksetHandoffInput
	var raw []byte
	var err error
	if workspace == nil {
		raw, err = ReadPrivate(inputFile)
	} else {
		if worksetPath(inputFile) != nil || checkWorksetTarget(workspace, inputFile, false) != nil {
			return in, worksetInvalid("select a workspace-relative private handoff request")
		}
		raw, err = ReadPrivateFromRoot(workspace, filepath.FromSlash(inputFile))
	}
	if err != nil {
		return in, worksetInvalid("select a private regular handoff JSON file up to 8 MiB")
	}
	doc, err := canonjson.Decode(raw)
	if err != nil || !handoffFieldNames(doc) || decodeAssetJSON(raw, &in) != nil {
		return in, worksetInvalid("invalid or ambiguous handoff JSON")
	}
	return in, validateHandoffInput(in)
}

func validateHandoffInput(in WorksetHandoffInput) error {
	if in.Workflow == "" {
		if in.ComfyInputRoot != "" || len(in.ModelRoots) != 0 || in.RuntimeInventory != nil || in.RuntimeScopeID != "" {
			return worksetInvalid("select a workflow before specifying roots or a runtime inventory")
		}
	} else if validateComfySelection(in.ComfyPreflightInput) != nil {
		return worksetInvalid("check workflow and relative category roots")
	}
	// A single repeated source path can otherwise expand an 8 MiB request
	// into an arbitrarily large per-edge report.
	edges := 0
	for _, d := range in.Workset.Dependencies {
		edges += len(d.Requires)
	}
	if edges > MaxWorksetFiles {
		return worksetInvalid("handoff exceeds 10000 declared dependency edges")
	}
	return nil
}

// encoding/json folds struct keys, so an extra "SHA256" could otherwise
// overwrite "sha256". Only the nodes map has case-sensitive user keys.
func handoffFieldNames(value any) bool {
	switch v := value.(type) {
	case map[string]any:
		for k, child := range v {
			for _, c := range k {
				if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_') {
					return false
				}
			}
			if k != "nodes" && !handoffFieldNames(child) {
				return false
			}
		}
	case []any:
		for _, child := range v {
			if !handoffFieldNames(child) {
				return false
			}
		}
	}
	return true
}

// InspectWorksetHandoff is the common offline entry point. MCP supplies a
// pinned workspace. CLI supplies a directly selected working directory.
func InspectWorksetHandoff(ctx context.Context, inputFile, directory string, workspace *os.Root) (WorksetHandoffReport, error) {
	var out WorksetHandoffReport
	in, err := readHandoffInput(inputFile, workspace)
	if err != nil {
		return out, err
	}
	return inspectWorksetHandoff(ctx, in, directory, workspace)
}

func inspectWorksetHandoff(ctx context.Context, in WorksetHandoffInput, directory string, workspace *os.Root) (WorksetHandoffReport, error) {
	var out WorksetHandoffReport
	index, spellings, instance, err := comfyReceiptInventory(in.Workset)
	if err != nil {
		return out, worksetInvalid("check completed receipt, input digest, fixed paths, totals and instance")
	}
	runtime, err := indexRuntime(in.RuntimeScopeID, in.RuntimeInventory)
	if err != nil {
		return out, err
	}
	_, pinned := index[in.Workflow]
	out = WorksetHandoffReport{
		Schema: "lantai.client-workset-handoff/v1", Scope: "fixed-workset-and-static-inventory", ReceiptScope: "historical_completed_pull",
		WorksetInstanceID: instance, WorksetInputDigest: in.Workset.InputDigest,
		Workflow: in.Workflow, WorkflowInReceipt: pinned, LocalBytes: newLocalWorksetAudit(in.Workset),
		Nodes: []HandoffNode{}, Blockers: []HandoffBlocker{},
		RemoteRights: "unobserved", NativeReopen: "not_tested",
	}
	var graph comfyGraph
	var states map[string]string
	read := func(root *os.Root) error {
		var err error
		states, err = out.LocalBytes.auditRoot(ctx, in.Workset, index, root)
		if err != nil {
			return err
		}
		// Never interpret changed bytes as the pinned graph. The audit and
		// blockers must still be returned if the graph itself is missing.
		if in.Workflow == "" || root == nil || (pinned && states[in.Workflow] != "verified") {
			return nil
		}
		graph, err = readComfyGraph(ctx, root, in.Workflow, index)
		return err
	}
	if workspace == nil {
		err = withLocalWorkset(directory, read)
	} else {
		err = withWorkspaceDirectory(workspace, directory, read)
	}
	if ctx.Err() != nil {
		return WorksetHandoffReport{}, ctx.Err()
	}
	if err != nil {
		return WorksetHandoffReport{}, worksetInvalid("check working directory and selected ComfyUI JSON for safe paths, format, limits or concurrent changes")
	}

	out.addLocalBlockers()
	if in.Workflow == "" {
		out.RuntimeInventory = RuntimeObservation{State: "unobserved", Reason: "workflow_not_selected"}
		out.block("runtime_unobserved", "workflow_not_selected", "review_native_requirements", 0, "")
		return out, nil
	}
	if !pinned {
		out.block("receipt_missing", "workflow_not_pinned", "pin_exact_workflow_version", 0, in.Workflow)
	}
	// Evaluate age after potentially large local reads. No check time in
	// the report: repeated observations remain comparable across MCP pages.
	out.RuntimeInventory = runtime.observe(time.Now())
	if out.RuntimeInventory.State == "unobserved" {
		out.block("runtime_unobserved", out.RuntimeInventory.Reason, "supply_fresh_scoped_inventory", 0, "")
	}
	if len(graph.nodes) == 0 {
		return out, nil
	}
	out.WorkflowSHA256, out.Format = graph.sha256, "comfy-api"
	if graph.ui {
		out.Format = "comfy-ui"
	}
	for i, node := range graph.nodes {
		if err := ctx.Err(); err != nil {
			return WorksetHandoffReport{}, err
		}
		// Include stock non-loader nodes for version observations as well.
		f, relevant := comfyPreflightNode(i+1, node, graph.ui, in.ComfyPreflightInput, index, spellings)
		if !relevant {
			f.Status = "" // no file input
		}
		row := out.observeInput(f, states)
		if row.NodeState != "manual" {
			out.observeRuntime(&row, f, runtime, in.ModelRoots)
		}
		out.Nodes = append(out.Nodes, row)
	}
	return out, nil
}

func (out *WorksetHandoffReport) addLocalBlockers() {
	for _, f := range out.LocalBytes.Files {
		switch f.State {
		case "missing":
			out.block("local_missing", "", "locate_fixed_copy", 0, f.Path)
		case "changed":
			out.block("local_changed", "", "preserve_and_compare_with_fixed_version", 0, f.Path)
		case "unsafe_or_unavailable":
			out.block("local_unsafe_or_unavailable", "", "check_regular_file_and_access", 0, f.Path)
		}
	}
}

func (out *WorksetHandoffReport) observeInput(f ComfyPreflightFinding, states map[string]string) HandoffNode {
	row := HandoffNode{Node: f.Node, NodeType: f.NodeType, Input: f.Input, Category: f.Kind, Path: f.Path, Receipt: f.Status}
	switch f.Status {
	case "manual":
		if f.Kind == "" {
			row.NodeType = "" // custom type names can contain arbitrary private text
		}
		row.NodeState, row.LocalBytes = "manual", "unobserved"
		out.block("manual_input", f.Reason, "review_node_and_input_mapping", f.Node, f.Path)
	case "missing":
		row.LocalBytes = "unobserved"
		out.block("receipt_missing", "input_not_pinned", "pin_exact_input_version", f.Node, f.Path)
	case "present":
		row.LocalBytes = states[f.Path]
	}
	return row
}
