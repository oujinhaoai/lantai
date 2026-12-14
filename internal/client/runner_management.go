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
	"github.com/oujinhaoai/lantai/internal/transport/runnerview"
)

type RunnerQueueItem = runnerview.QueueItem
type RunnerQueue = runnerview.Queue
type RunnerNodeItem = runnerview.NodeItem
type RunnerNodes = runnerview.Nodes

func textTaskShape(v tasks.View) bool { return runnerview.TextTaskShape(v) }

func (c *Client) RunnerQueue(ctx context.Context, project, after ids.ID, limit int) (RunnerQueue, error) {
	out := runnerview.EmptyQueue(project)
	if !project.Valid() || (after != "" && !after.Valid()) || limit < 1 || limit > runnerview.Limit {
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
		row, err := runnerview.Task(view, project, item.ID, item.Revision)
		if err != nil {
			return out, err
		}
		out.Items = append(out.Items, row)
	}
	if page.Next != "" && page.Next != previous {
		return out, runnerInvalid("task page cursor changed")
	}
	out.Complete, out.NextCursor = page.Complete, page.Next
	return out, nil
}

func (c *Client) RunnerNodes(ctx context.Context, project, after ids.ID, limit int) (RunnerNodes, error) {
	out := runnerview.EmptyNodes(project)
	if !project.Valid() || (after != "" && !after.Valid()) || limit < 1 || limit > runnerview.Limit {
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
	return runnerview.Registrations(page, project, after, limit)
}

type RunnerStatus struct {
	ReceiptStatus        string                `json:"receipt_status,omitempty"`
	SubmitOperationID    ids.ID                `json:"submit_operation_id,omitempty"`
	Handoff              string                `json:"handoff,omitempty"`
	InputDigest          digest.Digest         `json:"input_snapshot_digest,omitempty"`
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
	if _, err := runnerview.Task(v, j.Claim.ProjectID, j.Claim.TaskID, 1); err != nil || v.Seat.ID != j.Claim.SeatID || j.Start.Input.Validate() != nil {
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
	if j.Phase == "dispatched" || j.Pending != nil || out.UnresolvedEffects > 0 || v.Task.State == "reconciling" || v.Seat.State == "reconciling" {
		out.Guidance = "reconciliation_required_no_automatic_redispatch"
		out.Handoff = "execution_unknown"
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
	// Check local evidence without relying on workstation clock skew. Only
	// the server status view below can confirm deadlines and receipt TTL.
	observed, err := runnerview.Observe(run, v, out.RunID, time.Time{})
	if err != nil {
		return out, err
	}
	out.RunVisibility = "observed"
	if observed.InputDigest != j.Start.Input.Digest {
		return RunnerStatus{}, runnerInvalid("original runner input differs from observed run")
	}
	out.InputDigest = observed.InputDigest
	out.RunState = observed.RunState
	out.PlanDigest = j.PlanDigest
	out.ResultDigest = observed.ResultDigest
	out.Observation = j.Observation
	out.ServerUsage = &observed.ServerUsage
	out.BudgetLimits = &observed.BudgetLimits
	out.TerminationConfirmed = observed.TerminationConfirmed
	out.UnresolvedEffects = max(out.UnresolvedEffects, observed.UnresolvedEffects)
	out.Checkpoints = observed.Checkpoints
	out.HumanInputs = observed.HumanInputs
	if out.Handoff == "execution_unknown" || observed.Handoff == "execution_unknown" || run.Run.State == execution.RunNeedsReconciliation {
		out.Handoff = "execution_unknown"
		out.Guidance = "reconciliation_required_no_automatic_redispatch"
		return out, nil
	}
	if j.Phase == "checkpointed" && run.Run.State == execution.RunPaused && observed.AttemptID == out.LocalAttemptID && observed.TerminationConfirmed {
		out.Guidance = "operator_review_original_checkpoint_and_budget"
		return out, nil
	}
	if !out.LocalAttemptID.Valid() || observed.AttemptID != out.LocalAttemptID || out.ServerAttemptID != out.LocalAttemptID ||
		v.Meta.Round != observed.TaskRound || v.Task.Input.Digest != observed.InputDigest {
		return out, nil
	}
	if v.Task.State == "claimed" || v.Task.State == "submitted" {
		if err := c.runnerHandoff(ctx, &out, observed, v, j, run); err != nil {
			return RunnerStatus{}, err
		}
	}
	return out, nil
}

// Reuse the same authorized summary as the browser. Never select a different
// run merely because it was returned first or in the current page.
func (c *Client) runnerHandoff(ctx context.Context, out *RunnerStatus, observed runnerview.Run, v tasks.View, j textRunnerJournal, run ax.Record) error {
	out.ReceiptStatus = "unobserved"
	q := url.Values{"project_id": {string(out.ProjectID)}, "task_id": {string(out.TaskID)}, "limit": {fmt.Sprint(runnerview.Limit)}}
	r, err := c.Do(ctx, http.MethodGet, "/api/v1/runner/status?"+q.Encode(), nil, Options{})
	if err != nil {
		var api *APIError
		if errors.As(err, &api) && api.Body.Code == errcode.NotFound {
			return nil
		}
		return err
	}
	var page runnerview.StatusPage
	if err = r.Decode(&page); err != nil {
		return err
	}
	expected, err := runnerview.Task(v, out.ProjectID, out.TaskID, out.TaskRevision)
	if err != nil || page.ProjectID != out.ProjectID || page.Task != expected || page.TaskRound != observed.TaskRound ||
		len(page.Items) > runnerview.Limit {
		return runnerInvalid("task changed during inspection")
	}
	if page.ReceiptStatus == "stale" {
		out.ReceiptStatus = "stale"
	}
	for _, row := range page.Items {
		if row.ID != out.RunID {
			continue
		}
		if row.Revision != observed.Revision || row.AttemptID != observed.AttemptID || row.TaskRound != observed.TaskRound ||
			row.RunState != observed.RunState || row.ResultDigest != observed.ResultDigest || row.InputDigest != observed.InputDigest {
			return runnerInvalid("original run changed during inspection")
		}
		if v.Task.State == "submitted" {
			if page.ReceiptStatus != "matched" || j.Phase != "submitted" || !j.Submit.OperationID.Valid() ||
				j.Submit.OperationID != page.SubmitOperationID || j.Submit.OperationID != v.Meta.SubmitOperationID ||
				j.Submit.Revision != v.Task.Revision || j.Run.Result == nil || j.Run.Result.ResultDigest != observed.ResultDigest ||
				run.CandidateRefs[j.CandidateID] != j.Version.Ref || len(v.Task.OutputRefs) != 1 || v.Task.OutputRefs[0] != j.Version.Ref {
				return nil
			}
			out.ReceiptStatus, out.SubmitOperationID, out.Guidance = "matched", page.SubmitOperationID, "await_human_review"
		}
		if row.Handoff == observed.Handoff || row.Handoff == "attempt_expired" || row.Handoff == "input_expired" {
			out.Handoff = row.Handoff
		}
		if v.Task.State == "claimed" && row.Handoff == "" && run.Run.State == execution.RunRunning &&
			(j.Phase == "success-progress" || j.Phase == "push" || j.Phase == "candidate" || j.Phase == "seal" || j.Phase == "submit") {
			out.Guidance = "continue_original_state_no_model_redispatch"
		}
		break
	}
	return nil
}
