# 固定工作集 ComfyUI 生产回收（本机显式入口）

`lantai runner comfy` 将已有固定工作集、依赖预检和入藏客户端串在一起。
不改 ComfyUI 的执行协议，不要求运行在 Lantai 核心内；默认不启动任何服务、
不扫描任务、不访问远程 GPU、不下载模型。仅支持操作人员选定的本机
ComfyUI **v0.42.5** 隔离 loopback HTTP 服务；另可显式选择 **v0.47.0** 的有界兼容路径（只合成验证，需同时指定已授权登记 `node_id`，仍是 loopback）。操作人员必须确保此服务
实际使用传入的独立运行目录、关闭自定义/API 节点、禁用联网及缓存，不读取其他
模型目录（尤其避免同名模型缓存）；本机端口、版本及节点列表不是完整环境/模型加载证明。

## 输入和命令

在已获原 Lantai read/ingest 权限的项目中，选择不可变版本的 API workflow、
输入 PNG 及需要的 safetensors 权重。工作集目的为 `generative_input`；
服务端拒绝时不回退其它用途。完整工作集文件 SHA/大小在渲染前后分别复验，
图中所有文件加载器必须为静态字面路径并匹配固定的 Workset manifest、版本、SHA，
且运行时对应 `object_info` 列出该名称。当前布局：

- `input/`：固定 PNG 输入，最长边 2048。
- `models/checkpoints/`、`models/loras/`、`models/vae/`：明确选定的 safetensors 文件。
- `scene/`：API 格式图（例）。
- `output/`：隔离服务输出。原图保存前缀仅在执行副本中替换为本次随机 UUID；
  原图字节、固定版本和实际提交图的摘要分别记录，文件绝不覆盖源图。

输入仅为 16 个以内已知 stock 图片节点，最多一幅图片和 2048×2048 尺寸，
采样步数 1–50，输入总预算显式指定，输出最多 8 MiB。不允许自定义节点、脚本、
动态路径、隐式模型下载或任意工作流。初验仅真实 stock CPU、无模型路径；
涉及 KSampler/模型加载等路径的固定依赖与归档来源在合成模拟中验证，
真实模型/GPU、缓存隔离及更复杂图仍需目标环境独立验收。

```sh
lantai runner comfy --server https://gateway.example --session-file session.json \
  --input render-plan.json --directory isolated-runtime --state private-render-state
```

`render-plan.json`（替换所有 ID、权利与运行参数；状态、素材和模型保存在仓库外）：

```json
{
  "project_id": "01K00000000000000000000000",
  "workset": {
    "schema": "lantai.client-workset/v1",
    "entries": [
      {"asset_id":"01K00000000000000000000001","version_id":"01K00000000000000000000002","destination":"scene"},
      {"asset_id":"01K00000000000000000000003","version_id":"01K00000000000000000000004","destination":"input"}
    ],
    "entrypoints": ["scene/workflow.json"]
  },
  "workflow": "scene/workflow.json",
  "endpoint": "http://127.0.0.1:8188",
  "comfy_version": "0.42.5",
  "slug": "draft-render",
  "rights": {"usage":"production","license":"LicenseRef-Owned","sensitivity":"normal"},
  "max_input_bytes": 1048576,
  "max_output_bytes": 1048576,
  "width": 64,
  "height": 48,
  "wait_ms": 60000
}
```

权利声明由操作人员依实际来源确定。运行目录和状态目录必须分离，不与彼此重叠。
成功回收为 image 新版本，保存原图 PNG 与 `run.json` 记录，引用各固定输入版本
为 derived_from，由原服务端核验权利与 manifest。记录包含源 workflow SHA、实际提交图
与摘要、Comfy 版本、prompt ID、固定输入版本/manifest/文件 SHA、输出 SHA/大小/维度。
技术质检仅为 PNG 解码与实际预期尺寸一致，不是语义/艺术质量判断，不构成审定、
任务完成或发布；可由原 QA/人审 Flow 继续处理。

## 渲染与归档分别对账

- 在唯一一次 POST /prompt 前持久保存 UUID、实际 graph digest、输入证据和 dispatch 意图。
  [v0.42.5 的实现](https://github.com/Comfy-Org/ComfyUI/blob/v0.42.5/server.py#L1049-L1115)
  接受调用方 UUID，但是入队动作不以它去重。不要重发一个相同 UUID，也不要换新 UUID 规避未决状态。
- 响应丢失、超时、重开命令只查询 `/queue` 和 `/history/<id>`，核对精确图、
  唯一 attempt、history 完成状态和独立运行目录中带该 UUID 的输出文件。
- 队列及有界 history 是[进程内数据](https://github.com/Comfy-Org/ComfyUI/blob/v0.42.5/execution.py#L1221-L1274)，
  重启或清理后的缺失不证明未执行。未见足够事实时明确保留 unresolved；找到候选文件也不单独
  证明渲染完成。原状态文件需要保留，等待有权人员查实原运行；不自动中断其他 prompt。
- 只有匹配的成功 history 和技术检查通过才进入 archive。归档使用已有持久 push state，
  固定 upload/commit/operation 和输入摘要；归档响应丢失单独重读/重放原键，
  绝不重复渲染。重复成功回执还核对当前服务端版本 manifest。

## 可选节点登记与原 attempt 的 boot 观察

- `node_id` 为 Lantai 现有设备 ID（可省略于旧 v0.42.5；v0.47.0 必须提供）。原 `GET /api/v1/devices/{device_id}` 由既有权限、真人会话与项目/所有者控制；登记需 active 且工作区 binding 对应准确本机运行目录，记录设备 ID 与原计划/graph/UUID。未授予 Agent 真人权限、工作节点控制权或跨机访问权。登记和本机 loopback 选择仍不是实际物理节点/服务或 GPU 证明。
- `/system_stats` 的可选 `system.server_boot_id`（兼容顶层同名，两个值同时出现必须一致）仅在登记校验通过时采纳。以 2026-12-02 核对上游 [v0.47.0 server.py](https://github.com/Comfy-Org/ComfyUI/blob/v0.47.0/server.py#L698-L746)，原生返回未包含该字段；支持的是可信本地观察者可选扩展的合成兼容，不宣称上游已提供 boot ID。不会把裸端点自报值用作节点身份或去重键。
- POST 前同一私有 journal 原子落盘原 dispatch boot 摘要（不存原 token），重读登记与版本，查询前后核对 boot。`same_boot` 只是原运行的辅助证据；`unknown_boot`（原 dispatch 无 boot、或旧 boot 目前缺失）不证明未执行，不在之后重新绑定新的 boot。原 boot 已知而现场缺失时保留 unresolved；原来即缺失时仍仅允许原精确 graph/history/产物的既有正向证据。原 boot 已知且变化后持久锁定 `changed_boot`/unresolved，哪怕稍后旧值再次出现也不自动确认或重发；登记失效/运行信息无法读取保留 `node_or_runtime_unobserved`。无 boot ID 的旧计划仍按原 graph/history 对账，`node_unverified` 不提供更强判断。
- `runner comfy-status` 使用与运行完全相同的 `--input`、`--directory`、`--state`、会话与服务参数。只读原私有 journal、复验原计划和当前固定输入读取权限，返回历史状态、attempt、摘要、boot 分类及可用回执；没有联系 ComfyUI（包括本机）、没有重新派发、没有写文件或宣称为 live 探测。未知状态交由有权人员查实原运行，不由命令改变审批状态。

## 开发验证

```sh
go test ./tests/integration -run '^TestComfyProductionReconcileAndArchive$' -count=1
LANTAI_COMFY_PYTHON=/path/to/comfy-python \
LANTAI_COMFY_SOURCE=/path/to/isolated-comfy-source \
go test ./tests/integration -run '^TestComfyProductionReconcileAndArchive$' -count=1
```

默认合成服务模拟接受后响应丢失、丢失 history 且产物存在仍未决、队列已见后重启、实际隔离 Lantai 设备登记 + v0.47.0 模拟的同 boot、变更、缺失、撤销、错误工作区、Agent 拒绝与只读 CLI 状态，
固定模型清单绑定及单独真实 Lantai 提交响应丢失；显式环境变量启动实际独立 CPU
ComfyUI stock 节点，检查源旧版、逐像素缩放、原入藏和重复归档，关闭测试进程。
可额外指定 `LANTAI_RUNNER_BINARY` 为当前候选实际构建的 lantai，以子进程执行 CLI。
不把模拟模型文件视作真实模型/GPU 证据。

## 跨机制作交接对账

适用于双方已明确选择的单图制作记录。命令只读取核心和原机的历史事实，在接收方保留一个私有对账文件。无远端渲染入口、文件传输、自动重派、候选入藏、任务提交、人审或发布。原机和接收方须通过自己的授权渠道交接文件。命令不会调用 ComfyUI。

### 固定选择

接收方准备私有 JSON。下表的字段都放在根对象。输入材料仅在各自授权范围内使用。

| 字段 | 取值 |
|---|---|
| `project_id`、`task_id`、`task_revision`、`attempt_id`、`run_id` | 已领取的单席位 produce 任务及运行中的原 manual_cli TaskRun。使用领取后的任务修订。只支持一个 image 候选。 |
| `node_id`、`prompt_id`、`comfy_plan_digest`、可选 `dispatch_boot_digest` | 从原机私有 `comfy.json` 分别选取 `node_id`、`prompt_id`、`plan_digest` 和原有的 `dispatch_boot_digest`。只提供这几个值。保留 UUID 和原 boot 缺失的事实。 |
| `comfy_version`、`width`、`height`、`max_output_bytes`、可选 `expected_sha256` | 原计划软件版本和 PNG 输出约束，尺寸每边 1–2048，1 字节至 8 MiB 且不超过运行的产物预算。若已有独立预期 SHA-256，填 64 位小写 hex。 |
| `handoff` | 完整的[第一个交接检查请求](selected-dependencies.md#工作集只读交接清单)，包含本次 completed 工作集、固定 API 图、`comfy_input_root: "input"`、适用的标准模型根、与 `node_id` 一致的 `runtime_scope_id` 和静态 `runtime_inventory`。按原生产布局，工作集每个 entry 依次对应任务输入快照的一个固定版本。 |

`handoff-prepare` 重做清单审计，阻塞项必须清零。读取授权可见的固定清单并核对文件，按原 SaveImage 前缀规则重算提交图摘要。静态能力记录须在 24 小时内，设备登记须为本人同项目 active。设备登记、静态清单、原执行环境的实际能力各自独立。接收方的三个命令通过普通本人会话 GET 原实例的资源或设备、任务与 Runner 状态。逐页精确匹配运行，核对轮次、修订、输入、预期输出、当前 Attempt、fence 与恢复代次，租约到期使用服务端观察。多次读取不提供原子接受保证。只有原领域服务能最终接受交付。

### 分步操作

使用仓库外私有目录及未占用的输出文件。接收方先设好本人 `LANTAI_SERVER` 和 `LANTAI_SESSION`。这里 `--state` 是单独的文件，与工作副本、输入和返回目录分开。

```sh
umask 077
lantai runner handoff-prepare --input plan.json --directory copy --state handoff.json > status-1.json
# 在制作端单独运行。只给出收到的 status-1.json 与本机原有状态目录。
lantai runner handoff-receipt --input status-1.json --directory "$ORIGINAL_COMFY_STATE" > receipt-1.json
# 回到接收端。候选另需显式交接私有 returned/rendered.png，其他观察可省略 --directory。
lantai runner handoff-reconcile --input receipt-1.json --state handoff.json --directory returned > status-2.json
lantai runner handoff-status --state handoff.json
```

制作端从原私有日志读取精确 prompt、图、固定输入与 boot。仅原 `archive` 或 `archived` 观察可提取候选，并比对原 `run.json` 全文、软件版本、图、输入、输出及原 PNG 字节。回执只传摘要、标识和有限观察，不传原日志、会话、提示词、地址、文件名或目录。来源与登记工作区通过摘要比较。摘要用于比对，不能认证不可信发件人或证明远端执行。原 ComfyUI 记录本身没有 T05 执行权，任务与渲染的对应由操作者在首次准备时明确指定。

后续观察用最新状态输出作为制作端输入，返回后仍对原文件对账。首份回执引用绑定摘要，此后引用上一份回执摘要。相同最新回执重放时重验返回字节和当前绑定，不重复写入。旧前驱、冲突内容、不同输入或 attempt、错误摘要、未通过 PNG 解码/尺寸核对均报错并保留原记录。收到候选、明确渲染错误或原 boot 变化后，不接受另一回执替换。状态文件只保留绑定和最新回执，各轮输出另行私存。

| `state` | 本次可证明的范围 |
|---|---|
| `prepared`、`submitted`、`observed` | 已固定选择、原 prompt 提交有回音、原队列观察到该图。均不代表任务提交或执行结束。 |
| `unresolved`、`rejected` | 响应未明、断联、历史缺失或 boot 变化保留未决。只有原明确渲染失败才显示拒绝。核心不可读时命令失败，保留原文件。 |
| `candidate`、`stale` | 仅匹配候选显示已做 PNG 技术 QA。当前绑定失效时只保留历史，迟到回执不能提升。 |

只读状态不重读 PNG，`local_output_bytes` 保持 `unknown`。仅接收端当次核验过的候选显示 `verified`。远端字节、当前制作权利及执行结果仍为 `unknown`，人审为 `unobserved`。任何未决均须查原任务、原运行与原 UUID，不换键重试。

`go test -race -count=1 ./internal/client ./tests/integration -run '^Test(RenderReceiptFacts|ProductionHandoffCLI)$'` 使用本机合成实例、原设备登记和手动执行、模拟渲染服务及独立 CLI 进程，不验证实际跨机、模型、GPU 或网络交付。
