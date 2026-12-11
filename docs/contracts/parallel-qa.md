# 显式并行质检与全通过汇合

默认仍是 M2 固定顺序流程。T05.6 的首切片允许在固定 config 资产中的
`lantai.flow-definition/v1` 定义中，显式设置 `version >= 2` 与
`parallel_qa: true`。不接受任意 DAG、自定义表达式、动态分支、任务内子 Agent 或自动触发。

顺序是：制作 →（可选原检查 Job）→ 2–4 条独立 QA 分支并行 → 所有分支通过
汇合 → 原真人审定 → 原发布。每条分支必须为 checker 角色，独立于制作步骤，
提供自己的非空固定 `criteria`。例如：

```json
{
  "contract": "lantai.flow-definition/v1",
  "key": "lantai.create.parallel-qa",
  "version": 2,
  "kind": "create",
  "parallel_qa": true,
  "steps": [
    {"key":"produce","kind":"task","task":{"type":"produce","role":"contributor","checkout":"exclusive"}},
    {"key":"check","kind":"job","job":{"processor":"org.lantai.corecheck.manifest"}},
    {"key":"qa_shape","kind":"task","task":{"type":"qa","role":"checker","distinct_from":"produce","criteria":["检查形体"]}},
    {"key":"qa_color","kind":"task","task":{"type":"qa","role":"checker","distinct_from":"produce","criteria":["检查色彩"]}},
    {"key":"review","kind":"review","review":{"max_rework":3}},
    {"key":"publish","kind":"publish"}
  ]
}
```

定义作为 config 精确版本保存，原 `flow start` 随原验收 Profile 一起绑定；
`flow dispatch` 仍需显式调用。分支分别生成 Task/Seat，故可以在不同 Agent
上领取和完成；并行不是后台自动 Runner。使用原 `task assign` 明确指派不同
合规 checker，汇合点也核对不同执行主体、各自已接受的证据和生产轮次，
不允许同一主体/同一报告冒充多个独立分支。

- 每个分支保留独立 StepRun、Task/Seat 与接受的 QA evidence。报告继续引用
  本轮制作 Attempt、精确版本和清单摘要；核心在证据信封中固定其实际质检
  Attempt。同一会话若同时持有多个匹配席位，核心拒绝猜测；不同席位或重新
  领取后的 Attempt 不能消费旧报告。相同请求与键重放仍返回原记录。
- 只有每个席位提交、并使用其已接受的 `pass` 或 `fail` 报告完成任务后才可
  汇合。首个 `fail` 不取消同伴；全部完成后才按定义顺序选首个有效失败依据。
  并行制作任务的直接 `task rework` 也必须匹配 Flow 已持久确认的返工依据。
  暂停期间可记录结果，恢复后才从原有待发命令路径推进。
- `unknown` 可以作为观察证据，不能完成席位、触发返工或进入人审。尚未确定
  结果时不要 `task submit`；如执行停止或副作用未知，使用原 `task release`
  / `task reconcile` 保留待对账。确认停止且副作用已清零后，仍需重新领取并
  为新 Attempt 提交新报告，不修改旧证据。
- 新轮次重新执行检查及所有 QA 分支，旧轮次证据保留；只有全部通过时才提交
  完整证据集合。直接向台账提交省略分支或过早审定也被拒绝。
- 操作人员显式取消 Flow 时取消未结束分支，已有 Attempt 必须按原停止/对账规则
  处理，不能认为发送取消命令已经停止。单独取消一个席位时，等待其他席位
  结束后将汇合判为阻塞；取消不是 `fail`，不触发返工或人审。
- 原人审 HumanGrant、发布与生产任务完成条件不变。版本 1 定义、历史记录和
  顺序链维持原语义。旧并行报告仍可读；未被消费且无质检 Attempt 绑定的旧
  报告不能再新完成席位，也不会回写历史。尚可领取或执行的席位按原规则补报；
  已提交、无法补报的旧席位由协调者取消并处理，不用旧报告凑齐汇合。

## 只读汇总

- `lantai flow qa --id FLOW_ID --server HTTPS_ORIGIN --session-file FILE`
- MCP `flow_qa_read` 输入 `flow_id`；服务端以 `parallel_qa_read` 宣告支持。
- REST `GET /api/v1/flows/{id}/parallel-qa`；沿用原 `workflow.read` 权限，顺序
  Flow 不支持该视图。完整 `flow show` 同时保留步骤和命令历史。

汇总按定义顺序返回当前 `production_round`、固定 `candidate`、2–4 个分支及其
已知的 Task、Seat、Attempt、checker、证据和接受 operation；`criteria_count`
只显示条件数，完整条件在原任务和固定定义。`collecting` 表示仍缺结果，
`pending_reconciliation` 表示有分支停机或事实待对账，`rework_required` 表示
合法汇合里已有失败，`blocked` 表示汇合不能推进。`all_passed` 仅表示质检条件
满足，不代表真人已批准、发布已执行或下游已解锁。

开发验证：

```sh
go test -race ./internal/workflow ./tests/integration -run '^(TestParallelQA|TestM2FlowCreate)' -count=1 -v
```

合成测试分别使用两个和四个独立席位，覆盖合法失败、取消、未知停止、旧报告拒绝、
返工交付后重开原实例，以及准确消息与语义副本重放。文稿用例运行真实本机
corecheck，核对 CLI/MCP 摘要、原真人 HumanGrant 与独立显式发布。重开测试不等于
进程强杀、电源故障、外部执行后端、跨平台或整个 M3 门禁验收。
