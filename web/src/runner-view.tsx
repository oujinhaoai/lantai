import { useState } from "react";
import { message } from "./api";
import { identifier } from "./system-operations";
import { useRead } from "./use-read";

type Task = {
  task_id: string;
  revision: number;
  priority: string;
  type: string;
  state: string;
  seat_state: string;
  attempt_id?: string;
  attempt_state?: string;
  expires_at?: string;
  unresolved_effects: number;
  selection: string;
};
type Budget = {
  model_calls: number;
  wall_time_ms: number;
  tool_calls: number;
  artifact_bytes: number;
  tokens?: number;
};
type Run = {
  handoff?: string;
  input_snapshot_digest?: string;
  run_id: string;
  revision: number;
  task_round: number;
  attempt_id?: string;
  run_state: string;
  result_digest?: string;
  server_usage: Budget;
  budget_limits: Budget;
  checkpoints: number;
  human_inputs: number;
  termination_confirmed: boolean;
  unresolved_effects: number;
};
type Registration = {
  device_id: string;
  revision: number;
  alias: string;
  registration_state: string;
  expires_at: string;
  last_seen_at: string;
};
type Page = { project_id: string; next_cursor?: string } & (
  | {
      schema: "lantai.client-runner-queue/v1";
      items: Task[];
      complete: boolean;
      read_only: true;
    }
  | {
      schema: "lantai.client-runner-nodes/v1";
      items: Registration[];
      live_probe: false;
    }
  | {
      task: Task;
      task_round: number;
      items: Run[];
      complete: boolean;
      receipt_status: string;
      submit_operation_id?: string;
    }
);
type Selection = {
  tab: "queue" | "nodes" | "status";
  task?: string;
  after?: string;
};

const selections: Record<string, string> = {
  manual_selection_candidate: "手动选择候选",
  await_human_review: "待人审",
  reconciliation_or_cancel_review: "需核对未决效果或取消请求",
  inspect_original_runner_or_manual_state: "曾领取，需核对原状态",
  not_open: "未开放",
  outside_text_runner_scope: "文稿范围外",
  terminal: "任务已结束",
};
const taskStates: Record<string, string> = {
  waiting: "等待中",
  todo: "待领取",
  claimed: "已领取",
  reconciling: "待对账",
  blocked: "已阻塞",
  submitted: "已提交",
  done: "已完成",
  rework: "需返工",
  cancelled: "已取消",
};
const seatStates: Record<string, string> = {
  open: "开放",
  claimed: "已领取",
  reconciling: "待对账",
  submitted: "已提交",
  done: "已完成",
  cancelled: "已取消",
};
const attemptStates: Record<string, string> = {
  active: "已领取",
  reconciling: "待对账",
  submitted: "已提交",
  cancelled: "已取消",
  released: "已释放",
  expired: "已过期",
};
const registrations: Record<string, string> = {
  active: "有效",
  expired: "已过期",
  revoked: "已撤销",
  pending: "待处理",
};
const runStates: Record<string, string> = {
  pending: "待处理",
  cancelled: "已取消",
  starting: "启动中",
  running: "运行中",
  waiting_input: "等待输入",
  paused: "已暂停",
  cancelling: "取消中",
  needs_reconciliation: "待对账",
  execution_succeeded: "执行成功",
  failed: "执行失败",
};
const handoffs = {
  awaiting_authorization: [
    "等待授权",
    "原执行已停在外部动作授权请求。请核对原请求范围，答复不会授予权限。",
  ],
  input_required: [
    "输入欠缺",
    "原执行在等待澄清、范围或预算答复。请先核对原问题和固定输入。",
  ],
  execution_unknown: [
    "执行未知",
    "待对账。保留原尝试与固定输入，核对原执行回执，请勿重派。",
  ],
  verify_artifacts: [
    "产物待核验",
    "请核对封存候选的固定版本、文件摘要与验收要求。",
  ],
  input_expired: ["输入请求已过期", "请查原运行记录，过期无法说明执行结果。"],
  attempt_expired: ["尝试租约已过期", "请核对原尝试的停止证据和回执。"],
} as const;
type Handoff = keyof typeof handoffs;
const types: Record<string, string> = {
  produce: "制作",
  ingest: "入藏",
  qa: "质检",
  review: "审定",
  curate: "整理",
  maintain: "维护",
  question: "提问",
};
const count = (n: number) => Number.isSafeInteger(n) && n >= 0;
const validTime = (s: string) =>
  typeof s === "string" && Number.isFinite(Date.parse(s));
const time = (s: string) =>
  new Date(s).toLocaleString("zh-CN", { hour12: false });
const id = (s: string) => typeof s === "string" && identifier(s) === s;

function validTask(t: Task) {
  return (
    id(t.task_id) &&
    count(t.revision) &&
    t.revision > 0 &&
    /^P[0-3]$/.test(t.priority) &&
    Object.hasOwn(types, t.type) &&
    Object.hasOwn(taskStates, t.state) &&
    Object.hasOwn(seatStates, t.seat_state) &&
    Object.hasOwn(selections, t.selection) &&
    count(t.unresolved_effects) &&
    (t.attempt_id === undefined
      ? !t.attempt_state && !t.expires_at
      : id(t.attempt_id) &&
        !!t.attempt_state &&
        Object.hasOwn(attemptStates, t.attempt_state) &&
        !!t.expires_at &&
        validTime(t.expires_at))
  );
}

function validRun(r: Run) {
  return (
    id(r.run_id) &&
    count(r.revision) &&
    r.revision > 0 &&
    count(r.task_round) &&
    r.task_round > 0 &&
    (r.attempt_id === undefined || id(r.attempt_id)) &&
    Object.hasOwn(runStates, r.run_state) &&
    (r.handoff === undefined ||
      (typeof r.handoff === "string" && Object.hasOwn(handoffs, r.handoff))) &&
    (r.input_snapshot_digest === undefined ||
      (typeof r.input_snapshot_digest === "string" &&
        /^sha256:[0-9a-f]{64}$/.test(r.input_snapshot_digest))) &&
    typeof r.termination_confirmed === "boolean" &&
    [r.unresolved_effects, r.checkpoints, r.human_inputs].every(count) &&
    (r.result_digest === undefined ||
      /^sha256:[0-9a-f]{64}$/.test(r.result_digest)) &&
    [r.server_usage, r.budget_limits].every(
      (b) =>
        [b.model_calls, b.wall_time_ms, b.tool_calls, b.artifact_bytes].every(
          count,
        ) &&
        (b.tokens === undefined || count(b.tokens)),
    )
  );
}

// Recheck the scope and cursor before rendering, including on refresh. Never
// keep a preceding page as a fallback for an unavailable or malformed read.
function validPage(page: Page, project: string, selection: Selection) {
  try {
    if (
      page.project_id !== project ||
      !Array.isArray(page.items) ||
      page.items.length > 20
    )
      return false;
    let keys: string[];
    if ("task" in page) {
      if (
        selection.tab !== "status" ||
        typeof page.complete !== "boolean" ||
        page.task.task_id !== selection.task ||
        !validTask(page.task) ||
        !["matched", "unobserved", "stale"].includes(page.receipt_status) ||
        !count(page.task_round) ||
        page.task_round < 1 ||
        !page.items.every(validRun)
      )
        return false;
      keys = page.items.map((r) => r.run_id);
    } else if (page.schema === "lantai.client-runner-queue/v1") {
      if (
        selection.tab !== "queue" ||
        typeof page.complete !== "boolean" ||
        page.read_only !== true ||
        !page.items.every(validTask)
      )
        return false;
      keys = page.items.map((t) => t.task_id);
    } else {
      if (
        selection.tab !== "nodes" ||
        page.schema !== "lantai.client-runner-nodes/v1" ||
        page.live_probe !== false ||
        !page.items.every(
          (n) =>
            id(n.device_id) &&
            count(n.revision) &&
            n.revision > 0 &&
            /^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$/.test(n.alias) &&
            Object.hasOwn(registrations, n.registration_state) &&
            validTime(n.expires_at) &&
            validTime(n.last_seen_at),
        )
      )
        return false;
      keys = page.items.map((n) => n.device_id);
    }
    return (
      keys.every((key, i) => key > (keys[i - 1] ?? selection.after ?? "")) &&
      (page.next_cursor === undefined || page.next_cursor === keys.at(-1)) &&
      (!("complete" in page) || page.complete === !page.next_cursor)
    );
  } catch {
    return false;
  }
}

function unresolved(t: Task) {
  return (
    t.unresolved_effects > 0 ||
    t.state === "reconciling" ||
    t.seat_state === "reconciling" ||
    t.attempt_state === "reconciling"
  );
}

function Hint({ kind }: { kind: Handoff }) {
  const [label, help] = handoffs[kind];
  return (
    <p className="runner-hint">
      <strong>{label}</strong> · {help}
    </p>
  );
}

function TaskSummary({ task: t }: { task: Task }) {
  return (
    <div>
      <h3>
        {selections[t.selection]}{" "}
        <span className="badge">
          {types[t.type]} · {t.priority}
        </span>
      </h3>
      <code>{t.task_id}</code> · 修订 {t.revision}
      <p>
        任务 {taskStates[t.state]} · 席位 {seatStates[t.seat_state]}
        {t.attempt_state && ` · 尝试${attemptStates[t.attempt_state]}`}
      </p>
      {t.unresolved_effects > 0 && (
        <strong>未决效果 {t.unresolved_effects} 项</strong>
      )}
      {unresolved(t) && <Hint kind="execution_unknown" />}
    </div>
  );
}

function runHint(
  r: Run,
  t: Task,
  current: boolean,
  matched: boolean,
): Handoff | undefined {
  if (
    r.handoff === "execution_unknown" ||
    r.unresolved_effects > 0 ||
    r.run_state === "needs_reconciliation" ||
    r.run_state === "cancelling" ||
    (current && unresolved(t)) ||
    (["execution_succeeded", "failed", "cancelled"].includes(r.run_state) &&
      !r.termination_confirmed)
  )
    return "execution_unknown";
  if (
    !current ||
    !r.input_snapshot_digest ||
    t.selection === "reconciliation_or_cancel_review"
  )
    return;
  const active =
    t.attempt_state === "active" &&
    t.state === "claimed" &&
    t.seat_state === "claimed";
  if (active && r.handoff === "attempt_expired") return r.handoff;
  if (!r.termination_confirmed) return;
  if (
    r.run_state === "waiting_input" &&
    active &&
    r.checkpoints > 0 &&
    r.human_inputs > 0 &&
    (r.handoff === "awaiting_authorization" ||
      r.handoff === "input_required" ||
      r.handoff === "input_expired")
  )
    return r.handoff;
  if (
    r.run_state === "execution_succeeded" &&
    r.result_digest &&
    r.handoff === "verify_artifacts" &&
    (active || matched)
  )
    return r.handoff;
}

function RunObservation({
  run: r,
  task,
  current,
  matched,
}: {
  run: Run;
  task: Task;
  current: boolean;
  matched: boolean;
}) {
  const u = r.server_usage,
    b = r.budget_limits;
  const hint = runHint(r, task, current, matched);
  const unknown = hint === "execution_unknown";
  const unsealed =
    ["execution_succeeded", "failed"].includes(r.run_state) && !r.result_digest;
  return (
    <li className="panel">
      <h3>
        {unknown || unsealed ? "执行结果待核实" : runStates[r.run_state]} · 第{" "}
        {r.task_round} 轮{" "}
        <span className="badge">
          {current ? "对应当前尝试" : "未匹配当前尝试"}
        </span>
      </h3>
      {hint && <Hint kind={hint} />}
      <dl>
        <dt>运行标识</dt>
        <dd>
          <code>{r.run_id}</code> · 修订 {r.revision}
        </dd>
        <dt>尝试标识</dt>
        <dd>
          <code>{r.attempt_id ?? "未观察到"}</code>
        </dd>
        <dt>停止确认</dt>
        <dd>
          {r.termination_confirmed ? "已确认" : "未确认"} · 未决效果{" "}
          {r.unresolved_effects} 项
        </dd>
        {r.input_snapshot_digest && (
          <>
            <dt>固定输入摘要</dt>
            <dd>
              <code>{r.input_snapshot_digest}</code>
            </dd>
          </>
        )}
        <dt>用量 / 预算</dt>
        <dd>
          模型调用 {u.model_calls} / {b.model_calls} 次 · 工具 {u.tool_calls} /{" "}
          {b.tool_calls} 次<br />
          耗时 {u.wall_time_ms} / {b.wall_time_ms} ms · 产物 {u.artifact_bytes}{" "}
          / {b.artifact_bytes} 字节
          <br />
          Token {u.tokens ?? "未观测"}
          {b.tokens !== undefined && ` / ${b.tokens}`}
        </dd>
        <dt>检查点</dt>
        <dd>
          {r.checkpoints} 个 · 人工输入请求 {r.human_inputs} 项
        </dd>
        <dt>封存摘要</dt>
        <dd>
          {r.result_digest ? (
            <code>{r.result_digest}</code>
          ) : (
            "未观察到封存结果"
          )}
        </dd>
      </dl>
      <details>
        <summary>查原运行（只读）</summary>
        <code>lantai run show --id {r.run_id}</code>
      </details>
    </li>
  );
}

export function RunnerResults({
  page,
  project,
  selection,
  inspect,
  next,
}: {
  page: Page;
  project: string;
  selection: Selection;
  inspect: (task: string) => void;
  next: (cursor: string) => void;
}) {
  if (!validPage(page, project, selection))
    return (
      <p role="alert" className="error">
        读取范围或记录不符，请刷新。
      </p>
    );
  const more = page.next_cursor && (
    <button className="secondary more" onClick={() => next(page.next_cursor!)}>
      下一页
    </button>
  );
  if ("task" in page) {
    const t = page.task;
    const matched =
      page.receipt_status === "matched" &&
      t.state === "submitted" &&
      t.seat_state === "submitted" &&
      t.attempt_state === "submitted" &&
      typeof page.submit_operation_id === "string" &&
      /^[0-7][0-9A-HJKMNP-TV-Z]{25}$/.test(page.submit_operation_id);
    return (
      <>
        <div className="panel">
          <TaskSummary task={t} />
          {t.attempt_id && (
            <p>
              尝试 <code>{t.attempt_id}</code> · 租约到期 {time(t.expires_at!)}
            </p>
          )}
          <p>
            第 {page.task_round} 轮交付回执 ·{" "}
            {matched ? (
              <>
                与当前修订相符 <code>{page.submit_operation_id}</code>
              </>
            ) : page.receipt_status === "stale" ||
              page.receipt_status === "matched" ? (
              "已过期或与当前任务不符"
            ) : (
              "未观察到本人可见的回执，可能缺失或不可见"
            )}
          </p>
          <details>
            <summary>核对原记录（只读）</summary>
            <p>
              在已配置服务地址和本人会话的终端中查询，按原尝试标识核对。独立 Job
              需另查原编号，不能从任务推断关联。
            </p>
            <code>lantai task attempts --id {t.task_id}</code>
            {matched && (
              <code>lantai operation --id {page.submit_operation_id}</code>
            )}
            <code>lantai job list --project {project} --limit 20</code>
            <code>lantai job show --id "$JOB_ID"</code>
            <p>
              仅在原文稿 Runner 所在设备上，将 ORIGINAL_STATE
              指向原私有状态目录。
            </p>
            <code>lantai runner status --state "$ORIGINAL_STATE"</code>
          </details>
        </div>
        <h3>服务端运行记录</h3>
        <p>
          执行记录和交付回执均不能代替人审。文稿调用按预留计数，本机阶段、模型观测与实际费用不可见。
        </p>
        {page.items.length ? (
          <ul className="runner-list">
            {page.items.map((r) => (
              <RunObservation
                key={r.run_id}
                run={r}
                task={t}
                matched={matched}
                current={
                  !!t.attempt_id &&
                  r.attempt_id === t.attempt_id &&
                  r.task_round === page.task_round
                }
              />
            ))}
          </ul>
        ) : (
          <p role="status">本页未观察到运行记录，无法据此判断是否执行过。</p>
        )}
        {more}
      </>
    );
  }
  if (page.schema === "lantai.client-runner-nodes/v1")
    return (
      <>
        <p>
          仅显示本人可见的设备登记。未主动探测，登记有效不代表在线或可执行。
        </p>
        {page.items.length ? (
          <ul className="runner-list">
            {page.items.map((n) => (
              <li key={n.device_id} className="panel">
                <h3>
                  {n.alias} · 登记{registrations[n.registration_state]}
                </h3>
                <code>{n.device_id}</code> · 修订 {n.revision}
                <p>
                  上次观察 {time(n.last_seen_at)} · 到期 {time(n.expires_at)}
                </p>
              </li>
            ))}
          </ul>
        ) : (
          <p role="status">本页无可见的节点登记。</p>
        )}
        {more}
      </>
    );
  return (
    <>
      <p>候选仅匹配单文稿的输入和产出要求。预览不会入队、授权领取或派发。</p>
      {page.items.length ? (
        <ul className="runner-list">
          {page.items.map((t) => (
            <li key={t.task_id} className="panel runner-row">
              <TaskSummary task={t} />
              <button
                className="secondary"
                aria-label={`查看状态 ${t.task_id}`}
                onClick={() => inspect(t.task_id)}
              >
                查看状态
              </button>
            </li>
          ))}
        </ul>
      ) : (
        <p role="status">本页无可见任务。</p>
      )}
      {more}
    </>
  );
}

export function RunnerView({
  projectID,
  expire,
  back,
}: {
  projectID: string;
  expire: (error: unknown) => void;
  back: string;
}) {
  const [selection, setSelection] = useState<Selection>({ tab: "queue" });
  const [queueCursor, setQueueCursor] = useState<string>();
  const { tab, task, after } = selection;
  const query = new URLSearchParams({ project_id: projectID, limit: "20" });
  if (task) query.set("task_id", task);
  if (after) query.set("after", after);
  const { data, error, reload } = useRead<Page>(
    `/api/v1/runner/${tab}?${query}`,
    expire,
  );
  const select = (value: Selection) => {
    // A rapid switch back must not briefly reuse a previous response.
    setSelection(value);
    reload();
  };
  return (
    <section className="runner-view" aria-label="Runner 只读视图">
      <div className="section-head">
        <h2>Runner · 只读</h2>
        <a className="secondary" href={back}>
          返回项目资源
        </a>
      </div>
      <div className="system-tabs">
        <button
          className={tab === "queue" ? "primary" : "secondary"}
          aria-pressed={tab === "queue"}
          onClick={() =>
            select({
              tab: "queue",
              after: tab === "status" ? queueCursor : undefined,
            })
          }
        >
          {tab === "status" ? "返回任务预览" : "任务预览"}
        </button>
        <button
          className={tab === "nodes" ? "primary" : "secondary"}
          aria-pressed={tab === "nodes"}
          onClick={() => select({ tab: "nodes" })}
        >
          节点登记
        </button>
        <button className="text-button" onClick={reload}>
          刷新
        </button>
        {after && (
          <button className="text-button" onClick={() => select({ tab, task })}>
            回到第一页
          </button>
        )}
      </div>
      {error ? (
        <p role="alert" className="error">
          {message(error)}
        </p>
      ) : data === undefined ? (
        <p role="status">正在读取…</p>
      ) : (
        <RunnerResults
          page={data}
          selection={selection}
          project={projectID}
          inspect={(id) => {
            setQueueCursor(after);
            select({ tab: "status", task: id });
          }}
          next={(cursor) => select({ ...selection, after: cursor })}
        />
      )}
    </section>
  );
}
