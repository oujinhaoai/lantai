# 受控文稿 Runner（显式本机入口）

首个 T06.6 开发切片只接受维护者明确选定的、未领取过的单席位、单个新 doc 产物的开放制作任务，
固定项目、任务修订、输出 slug、文稿 brief 和权利声明。不支持隐式领取全部任务、
固定输入素材读取、签出修改、通用工具调度、子 Agent 或后台事件/定时触发。
它是对现有 **manual_cli** TaskRun/Attempt 协议的本机客户端协调，未激活
managed_runner 托管宿主。服务端仍负责授权、租约、预算观察、候选验收和交付；
交付不是质检、人审或发布。

## 运行

须先通过现有身份管理界面为专用 Agent 获授权的 read / task / ingest scope 及项目角色。
仅显式指定任务，不在服务启动时启用。准备单独的可信 Hermes 源码副本（不含 .env）及兼容
Python 环境，显式指定本机可信的 OpenAI-compatible 模型服务，当前仅接受字面 loopback
HTTP /v1。源代码、副本和 Python 由操作人员管理，不自动安装、更新或探测其它设备。
使用仓库内嵌桥接程序，无 shell、不传 Lantai 或供应商凭据，使用独立临时 profile，
禁用工具、记忆与背景审查。除 Hermes 的单次迭代/零恢复设置外，同步 HTTPX 传输层仅放行一次
匹配模型、无工具的 `/v1/chat/completions` POST；不对外发现模型或跟随重定向。子进程与父进程分别限时。
这不是 OS 沙箱，不运行不受信任的 Hermes 源码或模型服务。

```sh
lantai runner text --server https://gateway.example --session-file session.json \
  --input private-plan.json --state private-state-directory
```

输入为私有 JSON（路径为运行时配置，示意值不是默认安装位置）：

```json
{
  "plan": {
    "project_id": "01K00000000000000000000000",
    "task_id": "01K00000000000000000000001",
    "task_revision": 1,
    "slug": "draft",
    "brief": "创作一段合成虚构场景文字",
    "rights": {"usage": "production", "license": "LicenseRef-Owned", "sensitivity": "normal"},
    "wall_time_ms": 60000,
    "max_bytes": 4096,
    "max_calls": 2,
    "auto_resume": false
  },
  "hermes": {
    "python": "/path/to/hermes-python",
    "source": "/path/to/isolated-hermes-source",
    "model": "local-model",
    "provider_url": "http://127.0.0.1:8000/v1"
  }
}
```

替换所有示例身份、权利和运行参数。权利必须由操作人员依实际材料确定，不由模型生成。
入口指纹由内嵌桥接代码、实际 run_agent.py、Python 可执行文件字节、模型、本机 endpoint 及探针选项
计算，可显式提供 plan.backend_digest 进行匹配；不是完整分发包或运行环境证明。
局部计划、状态与文稿应保存在仓库之外，不提交或分享。状态目录应为专用私有目录。
桥接版本或安装发生变化时，不改原 plan/state 来绕过摘要匹配；先用 `runner status` 对账，
仍需重放原命令时保留原兼容二进制和运行环境。

## 接受及恢复

- 原服务核对领取身份、任务输入与 fence；每 5 秒续租（在执行调用期间）。
- 发起模型调用前持久记录原请求键并占用一次预算；总墙钟、最多三次文稿调用、最多 1 MiB
  产物限制。`execution_result.budget_usage.model_calls` 是核心登记的预留数，并不等于供应商
  成功请求数。完成时可另有 `model_observation`：endpoint 尝试次数、请求档位、Hermes 会话观察到的
  token 数及可用的美元估算。缺失不是零，不表示实际档位或账户费用；未决时不推断请求未发生。
- 仅在确认调用完成后从固定工作目录上传文稿，带 Task/Attempt/fence，候选文件由核心复验。
  原文保存在私有状态和 `artifact.txt`，不把模型正文、推理或原始 HTTP 报文加到 CLI 回执。
  沿原 TaskRun 封存并 task submit。回执包含 plan/input 摘要、TaskRun/Attempt、封存结果和
  candidate ID、版本提交、产物 SHA-256/大小、原任务交付回执和当前 task 状态。提交不是正式审定目标，
  更不是批准或发布；仍走[原人审边界](review-collaboration.md)。
- 已确定无未决效果且停止的失败，保存原 TaskRun checkpoint、释放 Attempt；再使用同一
  plan/state 可领取新 Attempt 并从原 checkpoint 恢复，累积次数和时间不清零。显式
  `auto_resume: true` 才在同一调用内自动恢复已确认停止的失败；未决结果始终不自动重派。
- 响应丢失的核心操作沿用原 idempotency key/请求体及 push state；中断于外部生成 dispatch，
  未确认停止或续租结果不明则保留未决状态，不再次调用模型或自动释放。
  应在现有 Run / Task 对账入口确认实际停止后处理，不删除状态目录、另建 TaskRun 或换键重试。
  Hermes 进程失败也不推断模型请求未执行。
- 无自动任务扫描或生产部署。服务端 manual_cli 能力和原 API 不变；未来 managed_runner
  激活与强预算、任务内协作需另行覆盖相应原子任务验收。

## 开发验证

`hermes.synthetic_probe: true` 仅用于合成夹具。两端须是字面 loopback，固定 brief 为
`Write one sentence about a fictional paper boat floating on a quiet pond.`，固定 `gpt-6.2-sol`、
`xhigh`、wire `service_tier: default`（Standard 请求）、512 completion tokens；最多一次调用、60 秒、
4096 产物字节，不允许自动续跑。测试夹具核对实际请求字段和线上的 POST 次数；回传的文稿及
用量是模拟数据。此路径没有真实 OpenAI API 适配/凭据入口，也不验证供应商的 Responses 路由、
实际服务档位、推理、用量或账单。不能以代理到其他模型或账号代替验证。

```sh
go test ./tests/integration -run '^TestSelectedTextProductionRunner$' -count=1
# 实际 Hermes SDK + 本地合成 streaming 模型服务（不是真实推理）
LANTAI_HERMES_PYTHON=/path/to/hermes-python \
LANTAI_HERMES_SOURCE=/path/to/isolated-hermes-source \
go test ./tests/integration -run '^TestSelectedTextProductionRunner$' -count=1 -v
```

默认测试使用合成 executor；显式设置上述两个变量才验证真实 Hermes SDK 协议和命令入口。
可额外指定 `LANTAI_RUNNER_BINARY` 为当前候选实际构建的 lantai，以子进程执行 CLI。
夹具使用真实 Lantai 和临时 SQLite 数据根；分别丢失已接受的任务提交响应、模型响应。
前者用原状态续办产生同一回执，后者状态仍为 `dispatched`，不封存、不释放、不再调用。
下载验证用独立目录执行 CLI `pull --asset ASSET_ID --version VERSION_ID --purpose archive_review --directory DIR`，
再比较完整字节 SHA-256 与回执 `artifact.sha256`，不信任 Runner 本机副本。夹具另外读取审定和发布状态，
验证提交回执不能充作完成任务所需的审定权威。
两类证据均不代替真实推理、目标部署或泛化的 M3 自动后端门禁。

## 只读任务协调与恢复对账首切片

```sh
lantai runner queue --server https://gateway.example --session-file session.json --project PROJECT_ID --limit 20
lantai runner status --server https://gateway.example --session-file session.json --state private-state-directory
lantai runner nodes --server https://gateway.example --session-file operator-session.json --project PROJECT_ID --limit 20
```

`queue` 仅单项目、每页 1–20，沿原 Task 列表及当前逐任务视图返回固定任务 ID/修订、类型/优先级、Task/Seat/Attempt、到期和未决观测。`manual_selection_candidate` 只说明当前读取形状适合显式单文稿入口，绝非实际可领取许可或已排队执行；依赖、角色、fence、预算等仍由核心接受时复验。曾领取后回到开放状态的任务应查看原 Runner 或手动状态，不从新目录重启。`await_human_review` 明确区分提交和审定；未决或取消需原对账，不自动派发。列表 cursor 继续原服务分页，不保证跨请求事务快照。

`status` 只读已有专用私有 `runner.json` 与精确 Task/TaskRun 当前权限视图，输出 phase、pending 布尔、原/current Attempt、服务端预算/用量、计划与当前封存结果摘要、可用的本机模型观察、检查点与未决状态。不返回 brief/文稿、请求键/请求体、会话、凭据或本机绝对路径。服务端未找到计划内 Run 时仍标 unobserved，不推断“从未执行”；dispatched/原键 pending/未决均要求对账，不重派，checkpointed 需按原计划核对剩余预算。只读视图不会创建状态、获得租约、批准人审、执行恢复或触发模型。

`nodes` 沿原项目人类设备管理 session 读取本人已授权的登记状态/修订、到期和上次观察；不返回 workspace binding，不主动探测或通信设备。active 仅登记状态，`live_probe=false`，不能当在线/GPU/环境就绪；Agent 或异项目不扩大权限。托管队列、自动领取和远程执行、可靠常驻节点心跳与精确成本计量仍未启用。真实设备需其既有批准流程和独立验收。

## 项目内的 Runner 只读视图

从项目详情或协作页打开「Runner 只读视图」。网页沿用当前会话与项目权限，只用 GET 读取[公开契约](../../api/openapi.yaml)中的三个摘要接口。每次请求都需要 `project_id`，每页最多 20 项，可用 `after` 继续读取。刷新重新授权并替换当前页，跨页不保证同一快照。

- `/api/v1/runner/queue` 与 CLI 共用任务分类。候选只表示任务形状匹配，预览不入队、不领取、不派发。
- `/api/v1/runner/status` 另需 `task_id`。任务和每条可见 TaskRun 分开展示，按轮次与尝试标识标明关联。服务端提供用量、预算、检查点数、停止确认和封存摘要。没有记录时不能断定从未执行。网页不读取私有日志，本机阶段、模型观测与实际费用不可见。
- `/api/v1/runner/nodes` 只读本人有权查看的设备登记，`live_probe=false`。不显示工作区绑定，不据此推断在线状态。

状态页只核对当前任务的 `tasks.submit` 回执。本人可见、响应未过期且任务修订、轮次、尝试和产出均相符时才显示 `matched` 与操作标识。过期或绑定不符显示 `stale`，缺失或不可见显示 `unobserved`。执行成功不能证明已交付，交付回执也不能代替人审。任务预览和状态接口对应能力 `runner_read`，节点登记对应 `runner_nodes`，均不启用 `managed_runner`。

使用合成数据在进程内验证接口与刷新行为，可运行 `go test ./tests/integration -run '^TestRunnerReadOnlyViews$' -count=1`。网页渲染用例随 `web/` 下的 `npm run test:unit` 运行。

### 接手时核对原记录

状态页和本机文稿 `runner status` 都以已有 Task、Attempt、TaskRun 和调用者可见回执为依据。`input_snapshot_digest` 对应原运行冻结的输入。可选 `handoff` 只解释一次观察，不改变任何状态。检查任务轮次、当前尝试、固定输入、停止证据和有效期，无法绑定时不提供肯定提示。服务端按自身时钟判断过期。本机还核对原私有日志与当前服务端记录。若原运行不在本机查询的首个 20 条摘要内，保留精确运行观察，可在网页翻页核对。

| 接手提示 | 显示条件与核对内容 |
| --- | --- |
| 等待授权 `awaiting_authorization` | 当前运行已停止并等待输入。最近检查点和未答复、未到期的 `external_action_approval` 请求与固定目标匹配。查看原请求范围，答复不会授予权限。 |
| 输入欠缺 `input_required` | 相同约束下有澄清、范围或预算请求。不能靠历史问题计数或剩余预算推测。 |
| 执行未知 `execution_unknown` | 发现未决效果、取消待确认、待对账、终态未经停止确认，或原日志仍处于派发未明、命令待确认阶段。按原记录对账，禁止重派。 |
| 产物待核验 `verify_artifacts` | 已确认停止的成功封存结果绑定当前待核验候选和固定版本。若任务已交付，还需本人可见且匹配的原交付回执。核验文件与验收条件，保留独立人审。 |
| 请求或租约过期 `input_expired`、`attempt_expired` | 仅报告观察时的过期事实，不推断拒绝、失败或重试许可。 |

网页只展示摘要。展开「核对原记录」和「查原运行」可取得以下只读命令。先在终端配置 `LANTAI_SERVER` 和本人私有会话文件路径 `LANTAI_SESSION`。用原标识对照 Attempt 和 Run，交付操作只在回执匹配时展示。Job 独立于 Task，凭原 Job 编号核对 JobAttempt，不依据时间或节点名猜测关联。`ORIGINAL_STATE` 限原执行设备上的私有文稿状态目录。

```sh
lantai task attempts --id "$TASK_ID"
lantai run show --id "$RUN_ID"
lantai operation --id "$SUBMIT_OPERATION_ID"
lantai job list --project "$PROJECT_ID" --limit 20
lantai job show --id "$JOB_ID"
lantai runner status --state "$ORIGINAL_STATE"
```

没有可见回执时保留 `unobserved`，避免通过区分不存在与无权查看泄露事实。已过期或不匹配的回执保留 `stale`。缺少封存和停止证据时不据此宣告执行失败。节点登记、任务预览和问题答复均不会触发授权、派发、重发或决定。

原日志、跨身份观察、响应过期和不重派用 `go test -race -tags=lantai_test_hooks -count=1 ./tests/integration -run '^TestRunnerHandoffOriginalJournal$'` 验证。
