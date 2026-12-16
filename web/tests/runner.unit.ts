import assert from "node:assert/strict";
import test from "node:test";
import { createElement, type ComponentProps } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { RunnerResults } from "../src/runner-view";

const project = "01J00000000000000000000001";
const task = {
  task_id: "01J00000000000000000000002",
  revision: 4,
  priority: "P1",
  type: "produce",
  state: "submitted",
  seat_state: "submitted",
  attempt_id: "01J00000000000000000000003",
  attempt_state: "submitted",
  expires_at: "2026-01-01T00:00:00.000Z",
  unresolved_effects: 0,
  selection: "await_human_review",
};
const budget = {
  model_calls: 1,
  wall_time_ms: 80,
  artifact_bytes: 10,
  tool_calls: 0,
};
const run = {
  run_id: "01J00000000000000000000004",
  revision: 3,
  attempt_id: task.attempt_id,
  task_round: 1,
  run_state: "execution_succeeded",
  checkpoints: 1,
  human_inputs: 0,
  termination_confirmed: true,
  unresolved_effects: 0,
  server_usage: budget,
  budget_limits: { ...budget, model_calls: 3 },
  result_digest: "sha256:" + "a".repeat(64),
  limitations: ["private-diagnostic"],
};
const status = {
  project_id: project,
  task,
  task_round: 1,
  items: [run],
  complete: true,
  receipt_status: "matched",
  submit_operation_id: "01J00000000000000000000005",
};
type Props = ComponentProps<typeof RunnerResults>;
function render(
  page: Props["page"],
  selection: Props["selection"] = { tab: "status", task: task.task_id },
) {
  return renderToStaticMarkup(
    createElement(RunnerResults, {
      project,
      selection,
      page,
      inspect: assert.fail,
      next: assert.fail,
    }),
  );
}

test("runner shows execution, task delivery and review separately", () => {
  const text = render(status);
  for (const label of [
    "执行成功",
    "待人审",
    "不能代替人审",
    "与当前修订相符",
    status.submit_operation_id,
    "Token 未观测",
    "按预留计数",
    run.result_digest,
  ])
    assert.ok(text.includes(label), label);
  assert.doesNotMatch(text, /private-diagnostic|<button|<form|<input/);
  for (const receipt_status of ["stale", "unobserved"]) {
    const unavailable = render({ ...status, receipt_status });
    assert.match(
      unavailable,
      receipt_status === "stale"
        ? /已过期或与当前任务不符/
        : /未观察到本人可见的回执/,
    );
    assert.ok(!unavailable.includes(status.submit_operation_id));
    assert.doesNotMatch(unavailable, /与当前修订相符/);
  }
  assert.doesNotMatch(
    render({ ...status, submit_operation_id: undefined }),
    /与当前修订相符/,
  );
  assert.match(render({ ...status, items: [] }), /无法据此判断是否执行过/);
  assert.doesNotMatch(
    render({ ...status, items: [{ ...run, result_digest: undefined }] }),
    /执行成功/,
  );
});

test("runner preserves failed, interrupted, checkpointed and recovered observations", () => {
  const earlier = {
    ...run,
    run_state: "failed",
    attempt_id: "01J00000000000000000000006",
  };
  const failed = render({ ...status, items: [earlier] });
  assert.match(failed, /执行失败/);
  assert.match(failed, /未匹配当前尝试/);
  const interrupted = {
    ...run,
    run_state: "needs_reconciliation",
    result_digest: undefined,
    unresolved_effects: 1,
    termination_confirmed: false,
  };
  const unknown = render({
    ...status,
    items: [interrupted],
    receipt_status: "unobserved",
  });
  assert.match(unknown, /待对账/);
  assert.match(unknown, /未确认 · 未决效果 1 项/);
  assert.match(unknown, /请勿重派/);
  const paused = render({
    ...status,
    items: [{ ...run, run_state: "paused", result_digest: undefined }],
  });
  assert.match(paused, /已暂停/);
  assert.match(paused, /1 个 · 人工输入/);
  const resumed = render({
    ...status,
    items: [{ ...run, server_usage: { ...budget, model_calls: 2 } }],
  });
  assert.match(resumed, /模型调用 2 \/ 3 次/);
  assert.match(resumed, /对应当前尝试/);
});

test("handoff needs current, bound evidence and displays only read commands", () => {
  const digest = "sha256:" + "7".repeat(64);
  const candidate = {
    ...run,
    input_snapshot_digest: digest,
    handoff: "verify_artifacts",
  };
  const evidence = render({ ...status, items: [candidate] });
  for (const label of [
    "产物待核验",
    digest,
    "lantai task attempts --id " + task.task_id,
    "lantai run show --id " + run.run_id,
    "lantai operation --id " + status.submit_operation_id,
    "lantai job show --id",
    "lantai job list --project " + project,
    "lantai runner status --state",
  ])
    assert.ok(evidence.includes(label), label);
  assert.doesNotMatch(
    evidence,
    /<button|<form|<input|idempotency|job run|job retry|task claim|runner execute/,
  );
  for (const receipt_status of ["unobserved", "stale"]) {
    const hidden = render({ ...status, receipt_status, items: [candidate] });
    assert.doesNotMatch(hidden, /产物待核验|lantai operation/);
    assert.ok(!hidden.includes(status.submit_operation_id));
  }
  const active = {
    ...status,
    receipt_status: "unobserved",
    submit_operation_id: undefined,
    task: {
      ...task,
      state: "claimed",
      seat_state: "claimed",
      attempt_state: "active",
      selection: "not_open",
    },
  };
  const waiting = {
    ...candidate,
    run_state: "waiting_input",
    result_digest: undefined,
    human_inputs: 1,
    handoff: "awaiting_authorization",
    question: "private-question",
  };
  for (const [handoff, label] of [
    ["awaiting_authorization", "等待授权"],
    ["input_required", "输入欠缺"],
    ["input_expired", "输入请求已过期"],
    ["attempt_expired", "尝试租约已过期"],
  ]) {
    const text = render({ ...active, items: [{ ...waiting, handoff }] });
    assert.ok(text.includes(label));
    assert.doesNotMatch(text, /private-question|产物待核验|执行未知/);
  }
  for (const changed of [
    { attempt_id: run.run_id },
    { task_round: 2 },
    { input_snapshot_digest: undefined },
    { handoff: undefined },
    { human_inputs: 0 },
    { checkpoints: 0 },
    { termination_confirmed: false },
    { run_state: "paused" },
  ]) {
    assert.doesNotMatch(
      render({ ...active, items: [{ ...waiting, ...changed }] }),
      /等待授权|输入欠缺/,
    );
  }
  for (const changed of [
    { unresolved_effects: 1 },
    { handoff: "execution_unknown" },
    { run_state: "failed", termination_confirmed: false },
  ]) {
    const text = render({ ...active, items: [{ ...waiting, ...changed }] });
    assert.match(text, /执行未知/);
    assert.doesNotMatch(text, /等待授权|输入欠缺|执行失败/);
  }
  assert.match(
    render({
      ...active,
      task: { ...active.task, unresolved_effects: 1 },
      items: [],
    }),
    /执行未知/,
  );
  for (const changed of [
    { handoff: "grant" },
    { input_snapshot_digest: "bad" },
  ]) {
    assert.match(
      render({ ...active, items: [{ ...waiting, ...changed }] }),
      /role="alert"/,
    );
  }
});

test("preview stays bounded, rejects duplicate, mismatched and non-advancing pages", () => {
  const candidate = {
    ...task,
    selection: "manual_selection_candidate",
    state: "todo",
    seat_state: "open",
    attempt_id: undefined,
    attempt_state: undefined,
    expires_at: undefined,
  };
  const queue = {
    schema: "lantai.client-runner-queue/v1",
    project_id: project,
    items: [candidate],
    complete: false,
    read_only: true,
    next_cursor: task.task_id,
  } as const;
  const preview = render({ ...queue, items: [candidate] }, { tab: "queue" });
  assert.match(preview, /手动选择候选/);
  assert.match(preview, /预览不会入队/);
  assert.match(preview, /下一页/);
  for (const page of [
    { ...status, items: [run, run] },
    { ...status, items: Array(21).fill(run) },
    { ...status, project_id: task.task_id },
    { ...status, task: { ...task, task_id: project } },
    { ...status, task: { ...task, state: "execution_succeeded" } },
    { ...status, next_cursor: task.task_id, complete: false },
  ]) {
    const text = render(page);
    assert.match(text, /role="alert"/);
    assert.ok(!text.includes(run.result_digest));
  }
});

test("registration is an observation only and private device fields never render", () => {
  const device = {
    device_id: run.run_id,
    alias: "synthetic-node",
    registration_state: "active",
    revision: 1,
    last_seen_at: task.expires_at,
    expires_at: task.expires_at,
    workspace_binding: "private-binding",
  };
  const text = render(
    {
      project_id: project,
      schema: "lantai.client-runner-nodes/v1",
      live_probe: false,
      items: [device],
    },
    { tab: "nodes" },
  );
  assert.match(text, /登记有效不代表在线或可执行/);
  assert.match(text, /上次观察/);
  assert.doesNotMatch(text, /private-binding|<button|<form/);
});
