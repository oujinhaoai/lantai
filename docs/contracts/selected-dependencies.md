# 选定工程文本依赖分析

`lantai asset dependencies --input SELECTION.json --directory SOURCE --output REPORT`
离线读取明确选中的文件，CLI/MCP 共用 `internal/client` 解析库。选择为：

```json
{"paths":["scene/mesh.obj","scene/body.mtl","workflow.json"],"comfy_input_root":"inputs"}
```

paths 须为所选根内的规范 NFC 相对路径，不能重复、穿越、链接或跨平台大小写冲突。
只读取显式文件，不扫描/打开引用目标，不请求 URL，不加载模型、脚本或原生应用。
最多128文件、单个1MiB、总计4MiB；OBJ/MTL 最多10000行、10000依赖、1000诊断，
ComfyUI 最多4096节点与64层 JSON，拒绝重复键、损坏 UTF-8 和 NUL。

OBJ 识别 mtllib，MTL 识别原有贴图语句和明确支持的参数。未知语句/选项保留诊断，
不猜测文件名。ComfyUI 只解析 API/UI 图的 LoadImage，并明确区分 graph 所在目录
与操作者提供的 input 根；省略根、目录注记、模型及自定义节点均保持未解决。

结果沿用网页 `lantai.selected-dependency-analysis/v1`：逐文件 SHA256、格式、引用、
诊断、complete，另有显式依赖候选与 missing_selected_files。complete 仅表示选中文本
的语句处于已支持范围，不能解释为整个工程可运行，缺失依赖也不会自动下载或入藏。
只有操作者明确选择并映射准确固定版本后，才能加入工作集草稿。
网页和无页面工具用同一合成字节夹具校验摘要、依赖与未解决语义；诊断描述不是稳定错误码。

MCP 在配置 `--workspace` 时提供只读 `dependency_analyze`：`input_file` 为工作区内
私有 JSON 选择，`directory` 是明确的相对来源根。工具不写文件；完整 JSON 分段返回，
每段默认4096、最大8192字节，含 base64 data、sha256、total_bytes、offset、complete。
非零 offset 必须携带原 expected_sha256，每次重读实际选中字节；变化后丢弃旧段重来。
`analysis_complete` 与传输 complete 分开；重组后核对完整长度/SHA256 再读取分析结果。
CLI 的完整报告原子保存于私有输出，输出不得覆盖选择或写入源目录。

这是本机明确文件分析，不依赖远端资源授权。其结果不授予读取未选资料的权限；若随后
读馆内固定版本，仍按原项目、用途和当前 rights 重新授权。没有解析或原生运行证明
的资料保持未解决，不因工具退出0或文件名后缀看似正确而升级为验收通过。

`.blend` 不在文本解析或自动发现范围。对明确选中的 Blender 工程，把实际未打包的相对贴图、链接库等映射为固定文件；只对原生重开验证过的资源确认是否内嵌，不能因贴图已 pack 就删掉链接库依赖。审计只验证已声明的集合，不证明任意工程的闭包。见[合成原生验证](../testing/asset-native-continuation.md)。

## ComfyUI 固定工作集预检（本地 CLI）

`lantai asset comfy-preflight --input REQUEST.json --directory SOURCE [--output REPORT]`
只打开在 SOURCE 中明确选择的一个不超过 1 MiB 的 JSON 图，不打开其中引用的文件，
不查询服务器，也不扫描任何模型目录。REQUEST 包含相对于 SOURCE 的 `workflow`、
显式工作集相对根 `comfy_input_root`、可选分类根 `model_roots`，以及 `workset` 内嵌
此前由 `asset workset pull` 生成的完整回执对象。例如用已有回执组装：

```sh
jq -n --slurpfile receipt completed-receipt.json '{
  workflow: "scene/workflow.json",
  comfy_input_root: "input",
  model_roots: {checkpoints: "model/checkpoints", loras: "model/loras", vae: "model/vae"},
  workset: $receipt[0]
}' > request.json
lantai asset comfy-preflight --input request.json --directory SOURCE
```

API 图识别 `LoadImage.image`、`CheckpointLoaderSimple.ckpt_name`、
`LoraLoader.lora_name` 和 `VAELoader.vae_name` 的明确字面值；UI 图仅识别未连接的
`LoadImage` 图片控件。分类根不自动推断，`.` 表示显式工作集根。模型只接受常见权重文件后缀；运行时别名不猜测。链接输入、无法
解释的目录注记、自定义节点、UI 模型控件及路径拼写或层级冲突均报告 `manual`。
只有指定根下的精确路径才能匹配；不会按 basename 猜测、解码 URL 或搜索备用根。
节点序号是确定的解析顺序（API 图按键排序，UI 图按数组顺序），不是 ComfyUI 节点 ID。

报告 `scope` 为 `fixed-workset-receipt-only`。 `present` 表示回执声明曾核验，
不是当前本机文件存在、已获授权或可被 ComfyUI 加载。 `missing` 仅表示回执中无对应
精确条目，不要求文件不存在于磁盘； `manual` 需要操作者解释。如果图也在回执所列
路径里，预检要求其大小和 SHA-256 一致。报告返回固定匹配项的版本、路径、大小和摘要，
不使用回执的 origin、不把历史回执当签名凭据、不执行该图或改写工作集。现有 CLI/MCP
选定文本分析报告和网页语义保持不变。

报告中的 `draft_entries` 和 `draft_dependencies` 是供人工审阅的工作集片段，分别沿用
工作集 `entries` 和 `dependencies` 元素结构；只列回执精确匹配、去重后的候选项。
同一文件被多个节点引用时，`findings` 仍逐节点保留。草稿不包含 `missing` 或 `manual`
项，不是完整工作集；若图本身不在回执中，采纳依赖关系前也需先固定图的来源。

## 固定工作集实际本机字节审计

```sh
lantai asset workset audit --input completed-receipt.json --directory WORKING_COPY --output audit.json
```

只核验明确选中的 completed 固定工作集回执内全部文件（相对路径/版本/大小/SHA-256）及已声明依赖关系；复验原输入摘要、同实例、准确文件总数与路径冲突。不扫描未选文件内容，不加载 Blender `.blend`、Comfy 图、模型或外部路径，不联机、不修复、不改变原工作集。`verified` 是实际本机 SHA/字节一致；`missing`、`changed`、`unsafe_or_unavailable` 明确区分，依赖按 source/required 状态报告。文件数量和累计预期字节沿既有 Workset 上限，读取实际按声明大小约束。缺失/未核验结果保存 `complete=false` 且 CLI/MCP 非零/错误，输出不可覆盖原输入/副本。不存在的工作目录不创建。

可把已审阅的 OBJ/MTL 或 ComfyUI 精确候选固定进原工作集后执行此审计，因此原 Comfy 预检 `present`（历史回执声明）与实际本机缺失不会混淆。`current_remote_authorized=false`、`native_continuation_verified=false`、`source_retirement_authorized=false`；历史回执不是新的授权或可信签名。仍需原 API 当前用途/rights 以及真实原生应用另验，绝不因本机相同摘要自动认为新项目可读取。

## 工作集只读交接清单

`asset workset handoff` 和 stdio MCP `workset_handoff` 共用[本地检查实现](../../internal/client/workset_handoff.go)。
交接时先看 `blockers`，再按相对路径或节点序号查看原始观察。
**即使没有阻塞项，执行权仍为 false，远端权利未观察，原生重开未测试。**

### 准备本机请求

选择一个本机工作副本和一份[已完成的固定工作集回执](workset.md#冲突恢复与回执)。
最小请求只需把完整回执对象放入 `workset` 字段。这时只复核回执声明的文件和依赖，
不猜测入口或工程格式，运行时标为 `unobserved / workflow_not_selected`。

要检查 ComfyUI，沿用上面 `comfy-preflight` 的请求，将 `workflow`、`comfy_input_root`
及 `model_roots` 映射到同一工作副本。可选的 `runtime_inventory` 由操作者明确提供。
以下是独立准备的合成 `inventory.json` 示例，时间、范围、版本、解析路径和摘要应来自同一次实际观察。
不要用当前时间刷新旧记录，也不要把回执的预期摘要冒充运行时实测值。

```json
{
  "scope_id": "01J00000000000000000000009",
  "observed_at": "2026-12-22T01:00:00Z",
  "nodes": {
    "LoadImage": "0.47.0",
    "CheckpointLoaderSimple": "0.47.0",
    "SaveImage": "0.47.0"
  },
  "models": [
    {
      "category": "checkpoints",
      "name": "set/same.safetensors",
      "resolved_path": "models/checkpoints/set/same.safetensors",
      "sha256": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
    }
  ]
}
```

在工作副本外用新文件组装私有请求。若尚无清单，可直接使用上面的预检请求。

```sh
umask 077
jq -n --slurpfile receipt completed-receipt.json --slurpfile inventory inventory.json '{
  workset: $receipt[0],
  workflow: "scene/workflow.json",
  comfy_input_root: "input",
  model_roots: {checkpoints: "models/checkpoints"},
  runtime_scope_id: "01J00000000000000000000009",
  runtime_inventory: $inventory[0]
}' > handoff.json
lantai asset workset handoff --input handoff.json --directory copy
```

- 请求须为私有普通 JSON 文件（Unix 可用 0600），最大 8 MiB。字段名按示例小写，拒绝重复键、未知字段、路径冲突、未完成或不一致的回执。工作集原上限不变，交接报告最多展开 10,000 条声明依赖。图沿用 1 MiB、4,096 节点限制。清单最多 4,096 个节点类型和 10,000 个模型条目。
- `scope_id` 是标识具体运行环境及模型解析配置的稳定 ULID，不填主机名、地址或本机目录。可用请求中的 `runtime_scope_id` 指定目标，省略时观察只适用于清单自己的范围。核验本机文件后按本机时钟检查 RFC 3339 的 `observed_at`。缺清单、缺范围、范围不符、时间缺失或无效、来自未来或已满 24 小时均为 `unobserved`，不沿用节点或模型观察。
- `nodes` 按图中的确切节点类型记录版本，包括处理和输出节点。支持三段发布号（可带 v 前缀和版本后缀）或 40/64 位小写十六进制修订号，最长 64 字符。版本只记录观察，不推断兼容性。未经支持的自定义节点不会因出现在清单里而通过。
- 每个模型以 `category`（`checkpoints`、`loras`、`vae`）和完整的加载器相对名称 `name` 唯一定位，重复键拒绝。把该环境实际选中的文件映射为工作集相对 `resolved_path`。必须与显式分类根加完整名称精确一致，`sha256` 必须与回执逐字相等。只给文件名、缺少解析身份或缺摘要都无法证明匹配。不会按 basename、其他分类、目录顺序或相同摘要猜测。

### 查看结果与处理阻塞

报告 `lantai.client-workset-handoff/v1` 只列规范相对路径、稳定标识、摘要、计数及受限的观察字段。
不回显回执 origin、工作区绝对路径、凭据、提示词、自定义类型名、图原文或未引用的清单条目。

| 观察 | 如何解释和处理 |
| --- | --- |
| `receipt_scope=historical_completed_pull`、`workflow_in_receipt`、`nodes[].receipt` | `present` 只说明历史回执包含精确路径。遇到 `receipt_missing` 要核对来源并固定版本。未收录的显式图可以解析，但其依赖目标只在回执中查找。 |
| `local_bytes` | 复用 `workset audit` 的文件与声明依赖报告。文件的大小和摘要是回执预期值，`state=verified` 才表示当前实测一致。遇到 `local_missing` 找回固定副本，`local_changed` 先保留改动并比对，`local_unsafe_or_unavailable` 检查链接、类型和可读性。固定图本身不一致时跳过图解析。 |
| `manual_input` | 按 `node` 和 `reason` 人工确认链接输入、自定义节点、UI 模型控件或路径映射。序号沿用预检解析顺序。 |
| `runtime_inventory.state`、`nodes[].node_state` | 清单 `observed` 只说明有该范围内的新鲜记录。`runtime_unobserved` 需补选工作流或提供对应观察，`runtime_node_unobserved` 需补确切节点版本。 |
| `nodes[].model_state` | `runtime_model_unobserved` 需补分类、完整名称、解析路径和实测摘要。`runtime_model_mismatch` 要核对 `resolved_path`、`expected_sha256` 与 `observed_sha256`。同名不同摘要明确为 `mismatch`。即使 `matched`，本机字节仍独立判断。 |

`blockers[]` 的 `class`、`reason`、`action` 供程序分派复核，部分项带 `node` 或 `path`。
有阻塞时 CLI 仍将 JSON 写到标准输出，退出码为 4，MCP 保留结构化报告并置 `isError=true`。
无阻塞时退出码 0 仅适用于上述检查范围。始终单独返回 `remote_rights=unobserved`、
`native_reopen=not_tested` 和 `execution_authorized=false`。当前项目用途与权利须另行授权核验，
原生继续编辑须单独验证。清单和回执均为本机输入，不能证明签名、当前设备身份或工程依赖闭包。

### 离线 stdio MCP

```sh
lantai mcp --handoff-only --workspace WORKSPACE
```

此模式仅注册 `workset_handoff`，无需会话，不初始化 REST 或扩展。普通带工作区的 MCP 也注册该工具，
普通模式启动仍会读取服务端元数据。离线检查请使用上面的启动参数。以工作区相对路径调用工具。

```json
{"input_file":"handoff.json","directory":"copy"}
```

小报告与 CLI 的 JSON 对象相同。大报告按 64 KiB 序列化预算分页，`blocker_count` 表示全报告阻塞数。
保留原参数，用 `next_offset` 作为 `offset`，首屏 `report_sha256` 作为 `expected_sha256` 续读。
分别顺序拼接 `nodes`、`blockers`、`local_bytes.files`、`local_bytes.dependencies`，
以 `page_complete=true` 判断传输结束。每页重读输入并重新核验文件，观察变化时丢弃旧页重来。

检查不接受输出文件，不创建缺失目录，不写入或修复副本。只读取明确选择的请求、工作流和回执列出的文件。
不会访问回执 origin、NAS、ComfyUI 接口（包括可能触发扫描的 `/object_info`），不会搜索模型目录、
下载模型、运行脚本、加载权重或渲染。请选用本机目录，操作系统挂载的远程文件系统不属于隔离保证。

[合成入口测试](../../tests/integration/workset_handoff_test.go) 用临时副本、实际可执行文件和 stdio 管道完成，
可运行 `go test -race -count=1 -run '^TestWorksetHandoffCLIAndStdio$' ./tests/integration`。
