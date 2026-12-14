import { expect, test } from "@playwright/test";

test("a read-only project session can inspect, refresh and lose access without issuing commands", async ({
  page,
}) => {
  const project_id = "01J00000000000000000000001";
  const task = {
    task_id: "01J00000000000000000000002",
    revision: 1,
    state: "todo",
    type: "produce",
    priority: "P2",
    seat_state: "open",
    unresolved_effects: 0,
    selection: "manual_selection_candidate",
  };
  const reads: string[] = [];
  await page.route("**/api/v1/**", async (route) => {
    const request = route.request();
    const url = new URL(request.url());
    expect(request.method()).toBe("GET");
    expect(request.postData()).toBeNull();
    expect(request.headers()["idempotency-key"]).toBeUndefined();
    const path = url.pathname.slice("/api/v1/".length);
    if (path === "whoami")
      return route.fulfill({
        json: {
          principal: { name: "synthetic-reader", kind: "human" },
          session: {
            session_id: "01J00000000000000000000003",
            channel: "browser",
            session_kind: "normal",
            scopes: ["read"],
            expires_at: new Date(Date.now() + 600000).toISOString(),
          },
        },
      });
    if (path === "projects/fixture")
      return route.fulfill({
        json: {
          project_id,
          key: "fixture",
          state: "active",
          description: {
            name: "合成项目",
            project_type: "general",
            revision: 1,
          },
        },
      });
    if (path === "assets") return route.fulfill({ json: { items: [] } });
    expect(Object.fromEntries(url.searchParams)).toEqual({
      project_id,
      limit: "20",
      ...(path === "runner/status" ? { task_id: task.task_id } : {}),
    });
    reads.push(path);
    if (path === "runner/queue")
      return route.fulfill({
        json: {
          schema: "lantai.client-runner-queue/v1",
          project_id,
          items: [task],
          complete: true,
          read_only: true,
        },
      });
    if (path === "runner/nodes")
      return route.fulfill({
        json: {
          schema: "lantai.client-runner-nodes/v1",
          project_id,
          items: [],
          live_probe: false,
        },
      });
    expect(path).toBe("runner/status");
    if (reads.filter((p) => p === path).length === 1)
      return route.fulfill({
        json: {
          project_id,
          task: {
            ...task,
            state: "claimed",
            seat_state: "claimed",
            attempt_state: "active",
            selection: "not_open",
            attempt_id: "01J00000000000000000000004",
            expires_at: new Date(Date.now() + 60000).toISOString(),
          },
          task_round: 1,
          items: [
            {
              run_id: "01J00000000000000000000005",
              task_round: 1,
              revision: 2,
              attempt_id: "01J00000000000000000000004",
              run_state: "waiting_input",
              handoff: "awaiting_authorization",
              input_snapshot_digest: "sha256:" + "3".repeat(64),
              checkpoints: 1,
              human_inputs: 1,
              termination_confirmed: true,
              unresolved_effects: 0,
              server_usage: {
                model_calls: 0,
                wall_time_ms: 0,
                tool_calls: 0,
                artifact_bytes: 0,
              },
              budget_limits: {
                model_calls: 1,
                wall_time_ms: 1000,
                tool_calls: 0,
                artifact_bytes: 1024,
              },
            },
          ],
          complete: true,
          receipt_status: "unobserved",
        },
      });
    return route.fulfill({
      status: 403,
      json: { error: { code: "FORBIDDEN", message: "private-diagnostic" } },
    });
  });
  await page.goto("/#/projects/fixture");
  await page.getByRole("link", { name: "Runner 只读视图" }).click();
  const view = page.getByRole("region", { name: "Runner 只读视图" });
  await expect(view).toContainText("预览不会入队");
  await view.getByRole("button", { name: /查看状态/ }).click();
  await expect(view).toContainText("未观察到本人可见的回执");
  await expect(view).toContainText("等待授权");
  await view.getByText("核对原记录（只读）").click();
  await expect(
    view.getByText("lantai task attempts --id " + task.task_id),
  ).toBeVisible();
  await expect(view.locator("form, input")).toHaveCount(0);
  await view.getByRole("button", { name: "刷新" }).click();
  await expect(view.getByRole("alert")).toHaveText("当前账号没有访问权限。");
  await expect(view).not.toContainText(task.task_id);
  await expect(view).not.toContainText("等待授权");
  await view.getByRole("button", { name: "节点登记" }).click();
  await expect(view).toContainText("本页无可见的节点登记");
  expect(reads).toEqual([
    "runner/queue",
    "runner/status",
    "runner/status",
    "runner/nodes",
  ]);
});
