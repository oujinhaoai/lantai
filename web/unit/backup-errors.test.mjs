import test from "node:test";
import assert from "node:assert/strict";
import { api, APIError, message } from "../src/api.ts";

test("backup admission explains how to recover without claiming a package", async (t) => {
  let failure;
  t.mock.method(globalThis, "fetch", async () =>
    globalThis.Response.json(
      {
        error: { code: "STORAGE_UNAVAILABLE", details: [{ reason: failure }] },
      },
      { status: 503 },
    ),
  );
  for (const [reason, hint] of [
    ["unsupported", /原子无覆盖发布.*独立私有挂载/],
    ["unsafe", /保留现场/],
    ["permission_denied", /服务账户属主/],
    ["insufficient_space", /空间或配额不足/],
    ["cleanup_failed", /保留未知文件/],
    ["check_failed", /刷盘状态/],
  ]) {
    failure = `backup_publish_${reason}`;
    await assert.rejects(
      api("/api/v1/admin/backups", { method: "POST", body: "{}" }),
      (error) => {
        assert.ok(error instanceof APIError);
        assert.equal(error.reason, failure);
        const text = message(error);
        assert.match(text, hint);
        assert.doesNotMatch(text, /已完成|已拒绝下载/);
        return true;
      },
    );
  }
});

test("backup artifact errors distinguish unsafe files from unavailable storage", () => {
  const hardlinks = message(
    new APIError(
      "STORAGE_UNAVAILABLE",
      503,
      undefined,
      "backup_package_hardlinks",
    ),
  );
  assert.match(hardlinks, /硬链接计数异常/);
  assert.match(hardlinks, /不要放宽权限或删除未知链接/);
  assert.match(
    message(
      new APIError(
        "STORAGE_UNAVAILABLE",
        503,
        undefined,
        "backup_package_integrity",
      ),
    ),
    /内容校验未通过/,
  );
  assert.match(
    message(
      new APIError(
        "STORAGE_UNAVAILABLE",
        503,
        undefined,
        "backup_package_identity",
      ),
    ),
    /标识、大小或摘要不一致/,
  );
  assert.match(
    message(
      new APIError("STORAGE_UNAVAILABLE", 503, undefined, "backup_unavailable"),
    ),
    /备份存储暂不可用/,
  );
});
