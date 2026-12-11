package client

// Read-only operator-facing views over the existing project/Task/Run/device
// authorities. No method here claims a seat, dispatches a backend, renews a
// session, grants node access, or accepts a candidate.
import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"time"

	ax "github.com/oujinhaoai/lantai/internal/agent_execution"
	ae "github.com/oujinhaoai/lantai/internal/contract/agentexec"
	dc "github.com/oujinhaoai/lantai/internal/contract/device"
	"github.com/oujinhaoai/lantai/internal/contract/digest"
	"github.com/oujinhaoai/lantai/internal/contract/errcode"
	"github.com/oujinhaoai/lantai/internal/contract/execution"
	"github.com/oujinhaoai/lantai/internal/contract/ids"
	"github.com/oujinhaoai/lantai/internal/tasks"
)

const runnerListLimit = 20

type RunnerQueueItem struct {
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
type RunnerQueue struct {
	Schema     string            `json:"schema"`
	ProjectID  ids.ID            `json:"project_id"`
	Items      []RunnerQueueItem `json:"items"`
	Complete   bool              `json:"complete"`
	NextCursor ids.ID            `json:"next_cursor,omitempty"`
	ReadOnly   bool              `json:"read_only"`
}

func textTaskShape(v tasks.View) bool {
	return v.Task.Type == "produce" && len(v.Task.Input.Refs) == 0 && len(v.Meta.Checkouts) == 0 && len(v.Task.ExpectedOutputs) == 1 && v.Task.ExpectedOutputs[0].AssetType == "doc" && v.Task.ExpectedOutputs[0].CandidateCount == 1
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
	if !textTaskShape(v) {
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
func (c *Client) RunnerQueue(ctx context.Context, project, after ids.ID, limit int) (RunnerQueue, error) {
	out := RunnerQueue{Schema: "lantai.client-runner-queue/v1", ProjectID: project, ReadOnly: true, Items: []RunnerQueueItem{}}
	if !project.Valid() || (after != "" && !after.Valid()) || limit < 1 || limit > runnerListLimit {
		return out, runnerInvalid("one project and page 1-20 required")
	}
	q := url.Values{"project_id": {string(project)}, "limit": {fmt.Sprint(limit)}}
	if after != "" {
		q.Set("after", string(after))
	}
	r, err := c.Do(ctx, http.MethodGet, "/api/v1/tasks?"+q.Encode(), nil, Options{})
	if err != nil {
		return out, err
	}
	var page struct {
		Items    []tasks.Task `json:"items"`
		Complete bool         `json:"complete"`
		Next     ids.ID       `json:"next_cursor"`
	}
	if err = r.Decode(&page); err != nil {
		return out, err
	}
	if page.Items == nil || len(page.Items) > limit || (!page.Complete && (len(page.Items) != limit || !page.Next.Valid())) || (page.Complete && page.Next != "") {
		return out, runnerInvalid("invalid task page")
	}
	previous := after
	for _, item := range page.Items {
		if !item.ID.Valid() || item.ProjectID != project || item.ID <= previous {
			return out, runnerInvalid("task page bindings changed")
		}
		previous = item.ID
		// Read the latest exact authority, rather than projecting an old list entry.
		var view tasks.View
		r, err = c.Do(ctx, http.MethodGet, "/api/v1/tasks/"+string(item.ID), nil, Options{})
		if err != nil {
			return out, err
		}
		if err = r.Decode(&view); err != nil {
			return out, err
		}
		if view.Task.ID != item.ID || view.Task.ProjectID != project || view.Task.Revision < item.Revision || view.Seat.TaskID != item.ID || !view.Seat.ID.Valid() {
			return out, runnerInvalid("task view binding changed")
		}
		row := RunnerQueueItem{TaskID: item.ID, Revision: view.Task.Revision, Type: view.Task.Type, State: string(view.Task.State), Priority: view.Task.Priority, SeatState: string(view.Seat.State), Selection: queueSelection(view)}
		if a := view.Attempt; a != nil {
			if a.TaskID != item.ID || a.SeatID != view.Seat.ID || a.ID != view.Seat.CurrentAttemptID {
				return out, runnerInvalid("attempt view binding changed")
			}
			row.AttemptID, row.AttemptState, row.ExpiresAt, row.UnresolvedEffects = a.ID, string(a.State), a.ExpiresAt, a.Reconciliation.UnresolvedEffects
		}
		out.Items = append(out.Items, row)
	}
	if page.Next != "" && page.Next != previous {
		return out, runnerInvalid("task page cursor changed")
	}
	out.Complete, out.NextCursor = page.Complete, page.Next
	return out, nil
}

type RunnerNodeItem struct {
	ID         ids.ID    `json:"device_id"`
	Alias      string    `json:"alias"`
	State      string    `json:"registration_state"`
	Revision   int64     `json:"revision"`
	ExpiresAt  time.Time `json:"expires_at"`
	LastSeenAt time.Time `json:"last_seen_at"`
}
type RunnerNodes struct {
	Schema     string           `json:"schema"`
	ProjectID  ids.ID           `json:"project_id"`
	Items      []RunnerNodeItem `json:"items"`
	NextCursor string           `json:"next_cursor,omitempty"`
	LiveProbe  bool             `json:"live_probe"`
}

func (c *Client) RunnerNodes(ctx context.Context, project, after ids.ID, limit int) (RunnerNodes, error) {
	out := RunnerNodes{Schema: "lantai.client-runner-nodes/v1", ProjectID: project, Items: []RunnerNodeItem{}}
	if !project.Valid() || (after != "" && !after.Valid()) || limit < 1 || limit > runnerListLimit {
		return out, runnerInvalid("one project and page 1-20 required")
	}
	q := url.Values{"project_id": {string(project)}, "limit": {fmt.Sprint(limit)}}
	if after != "" {
		q.Set("after", string(after))
	}
	r, err := c.Do(ctx, http.MethodGet, "/api/v1/devices?"+q.Encode(), nil, Options{})
	if err != nil {
		return out, err
	}
	var page dc.DevicePage
	if err = r.Decode(&page); err != nil {
		return out, err
	}
	if page.Items == nil || len(page.Items) > limit {
		return out, runnerInvalid("invalid device page")
	}
	prev := after
	for _, d := range page.Items {
		if !d.ID.Valid() || d.ID <= prev || d.ProjectID != project || d.Revision < 1 {
			return out, runnerInvalid("device page binding changed")
		}
		prev = d.ID
		out.Items = append(out.Items, RunnerNodeItem{ID: d.ID, Alias: d.Alias, State: d.State, Revision: d.Revision, ExpiresAt: d.ExpiresAt, LastSeenAt: d.LastSeenAt})
	}
	if page.NextCursor != "" && ids.ID(page.NextCursor) != prev {
		return out, runnerInvalid("device page cursor changed")
	}
	out.NextCursor = page.NextCursor
	return out, nil
}

type RunnerStatus struct {
	Schema               string                `json:"schema"`
	ProjectID            ids.ID                `json:"project_id"`
	TaskID               ids.ID                `json:"task_id"`
	TaskRevision         int64                 `json:"task_revision"`
	TaskState            string                `json:"task_state"`
	SeatState            string                `json:"seat_state"`
	LocalPhase           string                `json:"local_phase"`
	PendingCommand       bool                  `json:"pending_command"`
	LocalAttemptID       ids.ID                `json:"local_attempt_id,omitempty"`
	ServerAttemptID      ids.ID                `json:"server_attempt_id,omitempty"`
	RunID                ids.ID                `json:"run_id"`
	RunVisibility        string                `json:"run_visibility"`
	RunState             string                `json:"run_state,omitempty"`
	PlanDigest           digest.Digest         `json:"plan_digest,omitempty"`
	ResultDigest         digest.Digest         `json:"result_digest,omitempty"`
	Observation          *TextModelObservation `json:"model_observation,omitempty"`
	ServerUsage          *ae.BudgetUsage       `json:"server_usage,omitempty"`
	BudgetLimits         *ae.BudgetLimits      `json:"budget_limits,omitempty"`
	TerminationConfirmed bool                  `json:"termination_confirmed"`
	UnresolvedEffects    int                   `json:"unresolved_effects"`
	Checkpoints          int                   `json:"checkpoints"`
	HumanInputs          int                   `json:"human_inputs"`
	Guidance             string                `json:"guidance"`
	ReadOnly             bool                  `json:"read_only"`
}

// Status does not take a write lock or create paths. Atomic private state
// replacement supplies a local observation; each exact server read is separately
// authorized. This is not a transactional snapshot or permission to resume.
func (c *Client) InspectTextRunner(ctx context.Context, dir string) (RunnerStatus, error) {
	out := RunnerStatus{Schema: "lantai.client-text-runner-status/v1", ReadOnly: true, RunVisibility: "unobserved", Guidance: "operator_review_required"}
	if dir == "" {
		return out, runnerInvalid("existing private state directory required")
	}
	dir, err := importAbsolute(dir)
	if err != nil {
		return out, err
	}
	if err = importNoLinks(dir, false); err != nil {
		return out, err
	}
	st, err := os.Lstat(dir)
	if err != nil {
		return out, err
	}
	if !st.IsDir() || checkPrivate(dir, st) != nil {
		return out, runnerInvalid("existing private state directory required")
	}
	var j textRunnerJournal
	if err = LoadState(filepath.Join(dir, "runner.json"), &j); err != nil {
		return out, err
	}
	phases := map[string]bool{"claim": true, "start": true, "reserve": true, "ready": true, "dispatched": true, "failed-progress": true, "success-progress": true, "checkpoint": true, "release": true, "checkpointed": true, "push": true, "candidate": true, "seal": true, "submit": true, "submitted": true}
	if j.Schema != "lantai.client-text-runner/v1" || j.Origin != c.Origin() || !j.PlanDigest.Valid() || !phases[j.Phase] || !j.Claim.ProjectID.Valid() || !j.Claim.TaskID.Valid() || !j.Claim.SeatID.Valid() || !j.Start.TaskRunID.Valid() {
		return out, runnerInvalid("runner journal bindings are invalid")
	}
	var v tasks.View
	r, err := c.Do(ctx, http.MethodGet, "/api/v1/tasks/"+string(j.Claim.TaskID), nil, Options{})
	if err != nil {
		return out, err
	}
	if err = r.Decode(&v); err != nil {
		return out, err
	}
	if v.Task.ID != j.Claim.TaskID || v.Task.ProjectID != j.Claim.ProjectID || v.Seat.ID != j.Claim.SeatID || v.Seat.TaskID != v.Task.ID {
		return out, runnerInvalid("current task binding differs")
	}
	out.ProjectID, out.TaskID, out.TaskRevision, out.TaskState, out.SeatState = v.Task.ProjectID, v.Task.ID, v.Task.Revision, string(v.Task.State), string(v.Seat.State)
	out.LocalPhase, out.PendingCommand, out.RunID = j.Phase, j.Pending != nil, j.Start.TaskRunID
	if j.Attempt != nil {
		if !j.Attempt.ID.Valid() || j.Attempt.TaskID != out.TaskID || j.Attempt.SeatID != v.Seat.ID {
			return out, runnerInvalid("local attempt binding differs")
		}
		out.LocalAttemptID = j.Attempt.ID
	}
	if v.Attempt != nil {
		out.ServerAttemptID = v.Attempt.ID
		out.UnresolvedEffects = v.Attempt.Reconciliation.UnresolvedEffects
	}
	if j.Phase == "dispatched" || j.Pending != nil || out.UnresolvedEffects > 0 {
		out.Guidance = "reconciliation_required_no_automatic_redispatch"
	}
	var run ax.Record
	r, err = c.Do(ctx, http.MethodGet, "/api/v1/task-runs/"+string(out.RunID), nil, Options{})
	if err != nil {
		var api *APIError
		if errors.As(err, &api) && api.Body.Code == errcode.NotFound {
			return out, nil
		}
		return out, err
	}
	if err = r.Decode(&run); err != nil {
		return out, err
	}
	if run.Run.ID != out.RunID || run.Run.TaskID != out.TaskID || run.ProjectID != out.ProjectID || run.Run.SeatID != v.Seat.ID {
		return out, runnerInvalid("current run binding differs")
	}
	out.RunVisibility = "observed"
	out.RunState = string(run.Run.State)
	out.PlanDigest = j.PlanDigest
	if run.Result != nil {
		out.ResultDigest = run.Result.ResultDigest
	}
	out.Observation = j.Observation
	out.ServerUsage = &run.Usage
	out.BudgetLimits = &run.Profile.BudgetLimits
	out.TerminationConfirmed = run.Run.Termination.Confirmed
	out.UnresolvedEffects = max(out.UnresolvedEffects, run.Run.Termination.UnresolvedEffects)
	out.Checkpoints = len(run.Checkpoints)
	out.HumanInputs = len(run.Inputs)
	if out.UnresolvedEffects > 0 || run.Run.State == execution.RunNeedsReconciliation || out.PendingCommand || j.Phase == "dispatched" {
		out.Guidance = "reconciliation_required_no_automatic_redispatch"
	} else if v.Task.State == "submitted" {
		out.Guidance = "await_human_review"
	} else if j.Phase == "checkpointed" {
		out.Guidance = "operator_review_original_checkpoint_and_budget"
	} else if j.Phase == "success-progress" || j.Phase == "push" || j.Phase == "candidate" || j.Phase == "seal" || j.Phase == "submit" {
		out.Guidance = "continue_original_state_no_model_redispatch"
	}
	return out, nil
}
