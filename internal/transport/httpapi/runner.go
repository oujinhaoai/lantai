package httpapi

import (
	"context"
	"net/http"
	"net/url"
	"strconv"

	"github.com/oujinhaoai/lantai/internal/commands"
	"github.com/oujinhaoai/lantai/internal/contract/authz"
	"github.com/oujinhaoai/lantai/internal/contract/errcode"
	"github.com/oujinhaoai/lantai/internal/contract/ids"
	"github.com/oujinhaoai/lantai/internal/tasks"
	"github.com/oujinhaoai/lantai/internal/transport/runnerview"
)

type runnerQuery struct {
	project, task, after ids.ID
	limit                int
}

type runnerRead func(context.Context, authz.Context, runnerQuery) (any, error)

func runnerPage(withTask bool, read runnerRead) endpoint {
	return func(w http.ResponseWriter, r *http.Request, who authz.Context) error {
		values, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil || r.Method != http.MethodGet {
			return invalid("runner views require GET with a project")
		}
		for name, v := range values {
			if len(v) != 1 || v[0] == "" || (name != "project_id" && name != "after" && name != "limit" && !(withTask && name == "task_id")) {
				return invalid("unexpected or ambiguous runner query")
			}
		}
		q := runnerQuery{
			project: ids.ID(values.Get("project_id")), task: ids.ID(values.Get("task_id")),
			after: ids.ID(values.Get("after")), limit: runnerview.Limit,
		}
		if values.Has("limit") {
			q.limit, err = strconv.Atoi(values.Get("limit"))
		}
		if err != nil || !q.project.Valid() || withTask && !q.task.Valid() || q.after != "" && !q.after.Valid() || q.limit < 1 || q.limit > runnerview.Limit {
			return invalid("valid runner scope and page size 1-20 required")
		}
		out, err := read(r.Context(), who, q)
		if err != nil {
			return err
		}
		return respond(w, http.StatusOK, out)
	}
}

func (h *Handler) runnerQueue(ctx context.Context, who authz.Context, q runnerQuery) (any, error) {
	list, err := h.deps.Tasks.List(ctx, who, q.project, q.after, q.limit, false)
	if err != nil {
		return nil, err
	}
	out := runnerview.EmptyQueue(q.project)
	prev := q.after
	for _, item := range list {
		if item.ProjectID != q.project || !item.ID.Valid() || item.ID <= prev {
			return nil, invalid("task page binding changed")
		}
		v, err := h.deps.Tasks.Task(ctx, who, item.ID)
		if err != nil {
			return nil, err
		}
		row, err := runnerview.Task(v, q.project, item.ID, item.Revision)
		if err != nil {
			return nil, err
		}
		out.Items = append(out.Items, row)
		prev = item.ID
	}
	out.Complete = len(list) < q.limit
	if !out.Complete {
		out.NextCursor = prev
	}
	return out, nil
}

func runnerNodes(devices DeviceAPI) runnerRead {
	return func(ctx context.Context, who authz.Context, q runnerQuery) (any, error) {
		page, err := devices.DeviceList(ctx, who, q.project, q.after, q.limit)
		if err != nil {
			return nil, err
		}
		for _, d := range page.Items {
			if d.OwnerID != who.PrincipalID {
				return nil, errcode.New(errcode.NotFound, "")
			}
		}
		return runnerview.Registrations(page, q.project, q.after, q.limit)
	}
}

type runnerStatusPage struct {
	ProjectID         ids.ID               `json:"project_id"`
	Task              runnerview.QueueItem `json:"task"`
	TaskRound         int                  `json:"task_round"`
	ReceiptStatus     string               `json:"receipt_status"`
	SubmitOperationID ids.ID               `json:"submit_operation_id,omitempty"`
	Items             []runnerview.Run     `json:"items"`
	Complete          bool                 `json:"complete"`
	NextCursor        ids.ID               `json:"next_cursor,omitempty"`
}

// Read every visible run on this page. Run IDs do not order attempts and a
// journal's local phase cannot be inferred from any server-side state.
func (h *Handler) runnerStatus(ctx context.Context, who authz.Context, q runnerQuery) (any, error) {
	v, err := h.deps.Tasks.Task(ctx, who, q.task)
	if err != nil {
		return nil, err
	}
	if v.Task.ProjectID != q.project {
		return nil, errcode.New(errcode.NotFound, "")
	}
	task, err := runnerview.Task(v, q.project, q.task, 1)
	if err != nil {
		return nil, err
	}
	out := runnerStatusPage{ProjectID: q.project, Task: task, TaskRound: v.Meta.Round, ReceiptStatus: "unobserved", Items: []runnerview.Run{}}
	if op := v.Meta.SubmitOperationID; op.Valid() {
		// Operation rechecks caller ownership and current project visibility.
		// A hidden receipt is indistinguishable from a missing one.
		receipt, err := h.deps.Operations.Operation(ctx, who, op)
		if err != nil && errcode.CodeOf(err) != errcode.NotFound {
			return nil, err
		}
		if err == nil && receipt != nil && receipt.OperationID == op && receipt.OwnerModule == tasks.Module &&
			receipt.CommandType == "tasks.submit" && (receipt.Stage == commands.StageCommitted || receipt.Stage == commands.StageProjected) {
			out.ReceiptStatus, err = h.deps.Tasks.SubmissionStatus(ctx, who, v)
			if err != nil {
				return nil, err
			}
			if out.ReceiptStatus == "matched" {
				out.SubmitOperationID = op
			}
		}
	}
	list, err := h.deps.Execution.List(ctx, who, q.task, q.after, q.limit)
	if err != nil {
		return nil, err
	}
	prev := q.after
	for _, item := range list {
		if item.TaskID != q.task || !item.ID.Valid() || item.ID <= prev {
			return nil, invalid("run page binding changed")
		}
		record, err := h.deps.Execution.Read(ctx, who, item.ID)
		if err != nil {
			return nil, err
		}
		row, err := runnerview.Observe(record, v, item.ID)
		if err != nil {
			return nil, err
		}
		if row.Revision < item.Revision {
			return nil, invalid("run revision changed")
		}
		out.Items = append(out.Items, row)
		prev = item.ID
	}
	out.Complete = len(list) < q.limit
	if !out.Complete {
		out.NextCursor = prev
	}
	return out, nil
}
