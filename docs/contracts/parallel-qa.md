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

- 每个分支保留独立 StepRun、Task 与接受的 QA evidence。
- 任何分支未结束，均不创建人审。第一个合法 QA fail 不取消仍运行的其他
  分支；等待所有分支结束，再按固定定义顺序选择有效失败依据执行原返工命令。
- 新轮次重新执行检查及所有 QA 分支，旧轮次证据保留；只有全部通过时才提交
  完整证据集合。直接向台账提交省略分支或过早审定也被拒绝。
- 操作人员显式取消 Flow 时取消未结束分支，已有 Attempt 必须按原停止/对账规则
  处理，不能认为发送取消命令已经停止。一个被取消的分支不满足汇合。
- 原人审 HumanGrant、发布与生产任务完成条件不变。版本 1 定义、历史记录和
  顺序链维持原语义。

开发验证：

```sh
go test ./internal/workflow ./tests/integration -run '^(TestParallelQA|TestM2FlowCreate)' -count=1
```

合成测试验证两个独立席位、不同条件、失败等待汇合后返工、第二轮全通过、人审前
直接绕过拒绝、相同主体拒绝和取消时保留未知停止；不代表实际外部多 Agent 后端或
整个 M3 门禁已经验收。
