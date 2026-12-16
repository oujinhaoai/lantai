// Package runnerview projects authorized observations for the CLI and HTTP.
// These summaries never grant permission to claim a task or use a device.
package runnerview

import (
	"slices"
	"time"

	ax "github.com/oujinhaoai/lantai/internal/agent_execution"
	ae "github.com/oujinhaoai/lantai/internal/contract/agentexec"
	"github.com/oujinhaoai/lantai/internal/contract/clock"
	dc "github.com/oujinhaoai/lantai/internal/contract/device"
	"github.com/oujinhaoai/lantai/internal/contract/digest"
	"github.com/oujinhaoai/lantai/internal/contract/errcode"
	"github.com/oujinhaoai/lantai/internal/contract/execution"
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
	if v.Meta.CancelRequested || v.Task.State == "reconciling" || v.Seat.State == "reconciling" ||
		(v.Attempt != nil && (v.Attempt.State == "reconciling" || v.Attempt.Reconciliation.UnresolvedEffects > 0)) {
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

type StatusPage struct {
	ProjectID         ids.ID    `json:"project_id"`
	Task              QueueItem `json:"task"`
	TaskRound         int       `json:"task_round"`
	ReceiptStatus     string    `json:"receipt_status"`
	SubmitOperationID ids.ID    `json:"submit_operation_id,omitempty"`
	Items             []Run     `json:"items"`
	Complete          bool      `json:"complete"`
	NextCursor        ids.ID    `json:"next_cursor,omitempty"`
}

// Run contains only server observations. Older attempts remain distinct from
// the attempt currently referenced by the seat.
type Run struct {
	Handoff              string          `json:"handoff,omitempty"`
	InputDigest          digest.Digest   `json:"input_snapshot_digest,omitempty"`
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

func Observe(record ax.Record, task tasks.View, id ids.ID, now time.Time) (Run, error) {
	r := record.Run
	if r.ID != id || r.TaskID != task.Task.ID || record.ProjectID != task.Task.ProjectID || r.SeatID != task.Seat.ID || r.Input.Validate() != nil {
		return Run{}, errcode.New(errcode.SchemaInvalid, "current run binding differs")
	}
	out := Run{
		InputDigest: r.Input.Digest,
		ID:          id, Revision: r.Revision, TaskRound: record.TaskRound, AttemptID: r.CurrentAttemptID, RunState: string(r.State),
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
	out.Handoff = handoff(record, task, now)
	return out, nil
}

// Only project a reason. Never copy questions, answers, private paths, lease
// material or candidate references into the management view. A count of past
// questions, bytes charged to a budget, or a successful exit is insufficient.
func handoff(record ax.Record, task tasks.View, now time.Time) string {
	r, a := record.Run, task.Attempt
	if r.Termination.UnresolvedEffects > 0 || r.State == execution.RunNeedsReconciliation || r.State == execution.RunCancelling ||
		r.State.Terminal() && !r.Termination.Confirmed {
		return "execution_unknown"
	}
	if a == nil || !a.ID.Valid() || r.CurrentAttemptID != a.ID || task.Seat.CurrentAttemptID != a.ID ||
		record.TaskRound != task.Meta.Round || task.Task.Input.Digest != r.Input.Digest || task.Task.Input.Validate() != nil ||
		record.Current.TaskRunID != r.ID || record.Current.AttemptID != a.ID {
		return ""
	}
	if a.Reconciliation.UnresolvedEffects > 0 || a.State == "reconciling" || task.Meta.CancelRequested || record.CancelRequested {
		return "execution_unknown"
	}
	if a.State == "active" {
		expiry, err := clock.Parse(a.ExpiresAt)
		if err != nil || task.Task.State != "claimed" || task.Seat.State != "claimed" {
			return ""
		}
		if !now.Before(expiry) {
			return "attempt_expired"
		}
	} else if a.State != "submitted" || task.Task.State != "submitted" || task.Seat.State != "submitted" {
		return ""
	}
	if !r.Termination.Confirmed {
		return ""
	}
	switch r.State {
	case execution.RunWaitingInput:
		if a.State != "active" || len(record.Inputs) == 0 || len(record.Checkpoints) == 0 {
			return ""
		}
		cp := record.Checkpoints[len(record.Checkpoints)-1]
		if cp.TaskRunID != r.ID || cp.AttemptID != a.ID || cp.InputSnapshotDigest != r.Input.Digest || cp.ProfileDigest != r.Profile.Digest {
			return ""
		}
		q := record.Inputs[len(record.Inputs)-1]
		expires, err := clock.Parse(q.ExpiresAt)
		target, hashErr := ax.InputTargetDigest(record, q)
		if err != nil || hashErr != nil || q.TargetDigest != target || !q.ID.Valid() || q.Answer != "" || q.AnsweredBy != "" {
			return ""
		}
		if !now.Before(expires) {
			return "input_expired"
		}
		switch q.Kind {
		case "external_action_approval":
			return "awaiting_authorization"
		case "clarification", "scope_change", "budget_change":
			return "input_required"
		}
	case execution.RunExecutionSucceeded:
		result := record.Result
		if result == nil || !result.Termination.Confirmed || result.Termination.UnresolvedEffects != 0 || len(result.CandidateIDs) == 0 {
			return ""
		}
		for _, id := range result.CandidateIDs {
			ref := record.CandidateRefs[id]
			if ref.Validate(true) != nil || a.State == "submitted" && !slices.Contains(task.Task.OutputRefs, ref) {
				return ""
			}
			if !slices.ContainsFunc(record.Candidates, func(c ae.ArtifactCandidate) bool {
				return c.ID == id && c.TaskRunID == r.ID && c.AttemptID == a.ID && c.ValidationState == "pending" && c.Validate() == nil
			}) {
				return ""
			}
		}
		return "verify_artifacts"
	}
	return ""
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
