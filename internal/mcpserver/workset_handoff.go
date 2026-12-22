package mcpserver

import (
	"context"
	"encoding/json"
	"os"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/oujinhaoai/lantai/internal/client"
	"github.com/oujinhaoai/lantai/internal/contract/digest"
	"github.com/oujinhaoai/lantai/internal/contract/errcode"
)

// NewHandoffOnly deliberately skips REST metadata discovery, credentials,
// extensions and every other tool, including those that save local files.
func NewHandoffOnly(workspace string) (*mcp.Server, error) {
	a := &adapter{s: newServer(), workspace: workspace}
	if err := a.pinWorkspace(); err != nil {
		return nil, err
	}
	a.handoffTool()
	return a.s, nil
}

type handoffArgs struct {
	InputFile      string `json:"input_file"`
	Directory      string `json:"directory"`
	Offset         int    `json:"offset,omitempty"`
	ExpectedSHA256 string `json:"expected_sha256,omitempty"`
}

func (a *adapter) handoffTool() {
	no := false
	mcp.AddTool(a.s, &mcp.Tool{
		Name:        "workset_handoff",
		Description: "Offline handoff checklist. Supply workspace-relative input_file (private JSON with completed receipt in workset) and directory (working copy). Optional comfy-preflight workflow and roots support a user-supplied runtime_inventory with scope_id, observed_at, nodes and models. Rehash fixed files and review blockers even on tool error. No network, writes, execution permission, remote rights check or native reopening. Follow next_offset with report_sha256 as expected_sha256 and append local_bytes.files, local_bytes.dependencies, nodes and blockers. Rechecks every page.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: &no},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in handoffArgs) (*mcp.CallToolResult, any, error) {
		fail := func(err error) (*mcp.CallToolResult, any, error) {
			r, e := toolResult(client.Response{}, err)
			return r, nil, e
		}
		if in.Offset < 0 || (in.Offset > 0 && in.ExpectedSHA256 == "") || (in.ExpectedSHA256 != "" && !digest.ValidHex(in.ExpectedSHA256)) {
			return readError("invalid handoff offset or missing report SHA-256")
		}
		if err := a.checkBatchWorkspace(); err != nil {
			return fail(err)
		}
		root, err := os.OpenRoot(a.workspace)
		if err != nil {
			return readError("handoff workspace unavailable")
		}
		defer root.Close()
		st, err := root.Stat(".")
		if err != nil || !os.SameFile(st, a.workspaceIdentity) {
			return fail(errcode.New(errcode.PathConflict, "handoff workspace changed"))
		}
		report, err := client.InspectWorksetHandoff(ctx, in.InputFile, in.Directory, root)
		if err != nil {
			return fail(err)
		}
		if err := a.checkBatchWorkspace(); err != nil {
			return fail(err)
		}
		raw, err := handoffPage(report, in)
		if err != nil {
			return fail(err)
		}
		r, e := toolResult(client.Response{Body: raw}, nil)
		if e == nil && len(report.Blockers) != 0 {
			r.IsError = true
		}
		return r, nil, e
	})
}

// Small results have exactly the CLI shape. Larger ones keep the same
// structured observations, taking the same index range from each array.
// Reserve room for the SDK's second (escaped text) representation.
func handoffPage(report client.WorksetHandoffReport, in handoffArgs) ([]byte, error) {
	raw, err := json.Marshal(report)
	if err != nil {
		return nil, err
	}
	const budget = MaxResultBytes / 3
	if len(raw) <= budget && in.Offset == 0 && in.ExpectedSHA256 == "" {
		return raw, nil
	}
	sha := digest.Of(raw).Hex()
	if in.ExpectedSHA256 != "" && sha != in.ExpectedSHA256 {
		return nil, errcode.New(errcode.PreconditionFailed, "handoff observations changed; discard earlier pages")
	}
	n := max(len(report.Nodes), len(report.Blockers), len(report.LocalBytes.Files), len(report.LocalBytes.Dependencies))
	if in.Offset >= n {
		return nil, errcode.New(errcode.SchemaInvalid, "handoff offset exceeds report")
	}
	for limit := min(128, n-in.Offset); limit > 0; limit /= 2 {
		end := in.Offset + limit
		page := struct {
			client.WorksetHandoffReport
			ReportSHA256 string `json:"report_sha256"`
			Offset       int    `json:"offset"`
			NextOffset   int    `json:"next_offset,omitempty"`
			BlockerCount int    `json:"blocker_count"`
			PageComplete bool   `json:"page_complete"`
		}{
			WorksetHandoffReport: report, ReportSHA256: sha,
			Offset: in.Offset, BlockerCount: len(report.Blockers), PageComplete: end == n,
		}
		if end < n {
			page.NextOffset = end
		}
		page.Nodes = handoffRows(report.Nodes, in.Offset, end)
		page.Blockers = handoffRows(report.Blockers, in.Offset, end)
		page.LocalBytes.Files = handoffRows(report.LocalBytes.Files, in.Offset, end)
		page.LocalBytes.Dependencies = handoffRows(report.LocalBytes.Dependencies, in.Offset, end)
		raw, err = json.Marshal(page)
		if err != nil || len(raw) <= budget {
			return raw, err
		}
	}
	return nil, errcode.New(errcode.QuotaExceeded, "handoff row exceeds MCP budget")
}

func handoffRows[T any](rows []T, start, end int) []T {
	return rows[min(start, len(rows)):min(end, len(rows))]
}
