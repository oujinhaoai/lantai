// Package runnerview projects authorized observations for the CLI and HTTP.
// These summaries never grant permission to claim a task or use a device.
package runnerview

import (
	"time"

	ax "github.com/oujinhaoai/lantai/internal/agent_execution"
	ae "github.com/oujinhaoai/lantai/internal/contract/agentexec"
	dc "github.com/oujinhaoai/lantai/internal/contract/device"
	"github.com/oujinhaoai/lantai/internal/contract/digest"
	"github.com/oujinhaoai/lantai/internal/contract/errcode"
	"github.com/oujinhaoai/lantai/internal/contract/ids"
	"github.com/oujinhaoai/lantai/internal/tasks"
)

const Limit = 20

type QueueItem struct {
	TaskID            ids.ID `json:"task_id"`
	Revision          int64  `json:"revision"`
	Type              string `json:"type"`
	State             string `json:"state"`
	Priority          string `json:"priority"`
	SeatState         string `json:"seat_state"`
	AttemptID         ids.ID `json:"attempt_id,omitempty"`
	AttemptState      string `json:"attempt_state,omitempty"`
	ExpiresAt         string `json:"expires_at,omitempty"`
	UnresolvedEffects int    `json:"unresolved_effects"`
	Selection         string `json:"selection"`
}
type Queue struct {
	Schema     string      `json:"schema"`
	ProjectID  ids.ID      `json:"project_id"`
	Items      []QueueItem `json:"items"`
	Complete   bool        `json:"complete"`
	NextCursor ids.ID      `json:"next_cursor,omitempty"`
	ReadOnly   bool        `json:"read_only"`
}

func TextTaskShape(v tasks.View) bool {
	return v.Task.Type == "produce" && len(v.Task.Input.Refs) == 0 && len(v.Meta.Checkouts) == 0 &&
		len(v.Task.ExpectedOutputs) == 1 && v.Task.ExpectedOutputs[0].AssetType == "doc" && v.Task.ExpectedOutputs[0].CandidateCount == 1
}

func queueSelection(v tasks.View) string {
	if v.Meta.CancelRequested || (v.Attempt != nil && v.Attempt.Reconciliation.UnresolvedEffects > 0) {
		return "reconciliation_or_cancel_review"
	}
	if v.Task.State == "submitted" {
		return "await_human_review"
	}
	if v.Task.State == "done" || v.Task.State == "cancelled" {
		return "terminal"
	}
	if !TextTaskShape(v) {
		return "outside_text_runner_scope"
	}
	if v.Task.State == "todo" && v.Seat.State == "open" {
		if v.Seat.LastLeaseFence != 0 {
			return "inspect_original_runner_or_manual_state"
		}
		return "manual_selection_candidate"
	}
	return "not_open"
}

func EmptyQueue(project ids.ID) Queue {
	return Queue{Schema: "lantai.client-runner-queue/v1", ProjectID: project, ReadOnly: true, Items: []QueueItem{}}
}

// Task checks the exact read against the requested project and list entry.
func Task(view tasks.View, project, id ids.ID, revision int64) (QueueItem, error) {
	if view.Task.ID != id || view.Task.ProjectID != project || view.Task.Revision < revision ||
		view.Seat.TaskID != id || !view.Seat.ID.Valid() || len(view.Task.SeatIDs) != 1 || view.Task.SeatIDs[0] != view.Seat.ID ||
		(view.Seat.CurrentAttemptID != "") != (view.Attempt != nil) {
		return QueueItem{}, errcode.New(errcode.SchemaInvalid, "task view binding changed")
	}
	row := QueueItem{
		TaskID: id, Revision: view.Task.Revision, Type: view.Task.Type, State: string(view.Task.State),
		Priority: view.Task.Priority, SeatState: string(view.Seat.State), Selection: queueSelection(view),
	}
	if a := view.Attempt; a != nil {
		if !a.ID.Valid() || a.TaskID != id || a.SeatID != view.Seat.ID || a.ID != view.Seat.CurrentAttemptID {
			return QueueItem{}, errcode.New(errcode.SchemaInvalid, "attempt view binding changed")
		}
		row.AttemptID, row.AttemptState, row.ExpiresAt, row.UnresolvedEffects = a.ID, string(a.State), a.ExpiresAt, a.Reconciliation.UnresolvedEffects
	}
	return row, nil
}

// Run contains only server observations. Older attempts remain distinct from
// the attempt currently referenced by the seat.
type Run struct {
	ID                   ids.ID          `json:"run_id"`
	Revision             int64           `json:"revision"`
	TaskRound            int             `json:"task_round"`
	AttemptID            ids.ID          `json:"attempt_id,omitempty"`
	RunState             string          `json:"run_state"`
	ServerUsage          ae.BudgetUsage  `json:"server_usage"`
	BudgetLimits         ae.BudgetLimits `json:"budget_limits"`
	TerminationConfirmed bool            `json:"termination_confirmed"`
	UnresolvedEffects    int             `json:"unresolved_effects"`
	Checkpoints          int             `json:"checkpoints"`
	HumanInputs          int             `json:"human_inputs"`
	ResultDigest         digest.Digest   `json:"result_digest,omitempty"`
}

func Observe(record ax.Record, task tasks.View, id ids.ID) (Run, error) {
	r := record.Run
	if r.ID != id || r.TaskID != task.Task.ID || record.ProjectID != task.Task.ProjectID || r.SeatID != task.Seat.ID {
		return Run{}, errcode.New(errcode.SchemaInvalid, "current run binding differs")
	}
	out := Run{
		ID: id, Revision: r.Revision, TaskRound: record.TaskRound, AttemptID: r.CurrentAttemptID, RunState: string(r.State),
		ServerUsage: record.Usage, BudgetLimits: record.Profile.BudgetLimits, TerminationConfirmed: r.Termination.Confirmed,
		UnresolvedEffects: r.Termination.UnresolvedEffects, Checkpoints: len(record.Checkpoints), HumanInputs: len(record.Inputs),
	}
	if result := record.Result; result != nil {
		if record.Current.TaskRunID != id || record.Current.AttemptID != r.CurrentAttemptID ||
			result.TaskRunID != id || result.AttemptID != r.CurrentAttemptID || result.Outcome != r.State ||
			result.ExecutionID != record.Current.ExecutionID || result.AcceptedRequestHash != record.Current.AcceptedRequestHash ||
			result.Validate() != nil {
			return Run{}, errcode.New(errcode.RefMismatch, "sealed result binding differs")
		}
		out.ResultDigest = result.ResultDigest
	}
	return out, nil
}

type NodeItem struct {
	ID         ids.ID    `json:"device_id"`
	Alias      string    `json:"alias"`
	State      string    `json:"registration_state"`
	Revision   int64     `json:"revision"`
	ExpiresAt  time.Time `json:"expires_at"`
	LastSeenAt time.Time `json:"last_seen_at"`
}
type Nodes struct {
	Schema     string     `json:"schema"`
	ProjectID  ids.ID     `json:"project_id"`
	Items      []NodeItem `json:"items"`
	NextCursor string     `json:"next_cursor,omitempty"`
	LiveProbe  bool       `json:"live_probe"`
}

func EmptyNodes(project ids.ID) Nodes {
	return Nodes{Schema: "lantai.client-runner-nodes/v1", ProjectID: project, Items: []NodeItem{}}
}

func Registrations(page dc.DevicePage, project, after ids.ID, limit int) (Nodes, error) {
	out := EmptyNodes(project)
	if page.Items == nil || len(page.Items) > limit {
		return out, errcode.New(errcode.SchemaInvalid, "invalid device page")
	}
	prev := after
	for _, d := range page.Items {
		if !d.ID.Valid() || d.ID <= prev || d.ProjectID != project || d.Revision < 1 {
			return out, errcode.New(errcode.SchemaInvalid, "device page binding changed")
		}
		prev = d.ID
		out.Items = append(out.Items, NodeItem{ID: d.ID, Alias: d.Alias, State: d.State, Revision: d.Revision, ExpiresAt: d.ExpiresAt, LastSeenAt: d.LastSeenAt})
	}
	if page.NextCursor != "" && ids.ID(page.NextCursor) != prev {
		return out, errcode.New(errcode.SchemaInvalid, "device page cursor changed")
	}
	out.NextCursor = page.NextCursor
	return out, nil
}
