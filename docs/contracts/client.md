# 远程 CLI 与可恢复文件客户端

`internal/cli.Run(ctx, args, stdout, stderr) int` 接收含命令名的参数，由 `cmd/lantai` 组装。`internal/client` 只调用公共 REST 与服务端返回的传输 URL；不导入领域服务，不读取服务端的数据目录，MCP 复用相同 HTTP client，任务等入口直接调用已组装的领域服务。M2 新增命令见[手动执行与远程协作](manual-execution.md)。公共接口以 [OpenAPI](../../api/openapi.yaml) 为准。Agent 发现、清单分页、完整读取和条件著录/rights 见[资源操作](agent-resources.md)，覆盖与例外见[操作目录](agent-operations.md)。

## 连接与凭据

所有命令使用 `--server https://gateway.example` 或 `LANTAI_SERVER`。网关必须是没有用户名、路径、查询参数的 HTTPS origin；`--allow-http` 仅显式允许 loopback HTTP 开发入口。客户端不提供跳过 TLS 校验开关。

私有 CA 可通过 `--ca-file /path/to/ca.pem` 或 `LANTAI_CA_FILE` 显式选择，CLI、MCP 和本机扩展命令使用同一配置。Go 客户端对应 `client.Config.CAFile`；不能同时指定 `TLSConfig`。文件必须是至多 1 MiB 的非空 PEM CA 证书包，不能含私钥、无效证书或其他内容；失败不会退回系统信任。配置仅影响该客户端的 API 与传输连接池，不修改系统信任。未指定时保持系统默认信任；IP origin 必须由证书的 IP SAN 覆盖，DNS SAN 或 CN 不能代替。CA 公开证书应由用户经可信渠道核对指纹，签发私钥不交给客户端。

```sh
lantai meta --server https://gateway.example --ca-file /path/to/ca.pem
lantai mcp --server https://gateway.example --ca-file /path/to/ca.pem --session-file session.json --workspace working-copy
```

普通 JSON 与文件传输各有独立的连接池：JSON 总超时 30 秒、每 origin 最多 16 连接；传输总超时 24 小时、最多 4 连接；拨号与 TLS 握手 10 秒、响应头 30 秒。调用方可通过 `client.Config` 调整合理的正数上限，传输连接数最多 64。取消 context 会中止请求，下载保留已同步的临时文件。当前 CLI 顺序处理文件和分片，以有界内存流式传输；不接受本机自报身份优先级。

两个连接池均不采用 `HTTP_PROXY` / `HTTPS_PROXY`，包括私网与内网域名，避免局域网传输意外绕行。当前没有显式代理配置。任何 HTTP 重定向均不跟随，凭据不会因重定向跨 origin。文件 URL 必须来自当前服务器授权响应、属于相同 origin 且位于 `/xfer/`；相对 URL 按同一网关解析。上传只替换服务端 `part_url_template` 的 `{part_number}`，不推导内部地址。

会话凭据读取顺序为 `LANTAI_SESSION_TOKEN`、`--session-file`（或 `LANTAI_SESSION`）。不接受命令行明文 token、密码或验证码参数。会话文件绑定 origin，拒绝跨服务器复用；文件不允许符号链接。Unix 要求无 group/other 权限；Windows 使用当前用户专有 ACL 创建文件，并核对 owner 与访问条目，不能检查时拒绝读取。更安全的跨平台写法是 `client.WritePrivate`。凭据和上传恢复文件经临时文件同步后原子替换；不要将这些文件加入版本控制。

```sh
# credentials.json 是私有 JSON：{"name":"H-example","password":"...","code":"..."}
lantai login --server https://gateway.example --credentials-file credentials.json --session-file session.json
lantai whoami --server https://gateway.example --session-file session.json
lantai meta --server https://gateway.example

# token.txt 是私有原始长期凭据文件；可用 LANTAI_TOKEN 代替此文件。
lantai session exchange --server https://gateway.example --token-file token.txt --session-file session.json
lantai session end --server https://gateway.example --session-file session.json
```

`login` 和 `session exchange` 可用 `--input session-options.json` 显式给出 `scopes`、`projects`、`ttl_seconds`、`purpose`、`model`。服务端决定最终会话范围。token 保存到明确指定的私有文件，stdout 不返回 token 或 CSRF token。`session end` 撤销后清空指定文件中的 token。

### 普通 Agent 会话状态与短会话续接

`session status --session-file session.json` 仅读取选定的私有会话文件（不使用环境中的其他 bearer），通过 `whoami` 核对服务端当前状态。输出 `status`、`source`、非秘密会话 ID、原 scopes/projects、会话与长期凭据各自的到期时间。服务端拒绝或不可达时会标为 rejected/expired/revoked/unknown，保留的本地资料仅为缓存；本机时钟计算的 expiring/elapsed 提示不是授权结论。旧版没有元数据的文件在仍能认证时可读取实时状态；已过期且无法确定原 ID 时不得猜测。

正常项目内 Agent 已经通过真人批准获得长期凭据后，可在其剩余有效期内显式续接原普通 CLI 会话（也可在自然到期后执行）：

```sh
lantai session status --server https://gateway.example --session-file session.json
# PREVIOUS_SESSION_ID 为上一步的实际 session_id，原键应由调用者保存。
lantai session continue --server https://gateway.example --session-file session.json \
  --token-file token.txt --id PREVIOUS_SESSION_ID --ttl-seconds 900 --idempotency-key ORIGINAL_KEY
```

只有原凭据和原明确项目范围匹配才允许，无 scope/project 覆盖，不使用环境里的长期凭据，不续接人的、委托、子会话、已结束/明确撤销或旧恢复代次会话。有效期取请求（1–3600 秒）、原会话时长、实例上限及凭据剩余时间的最小值；新会话独立计配额，不改变原会话、凭据或批准时限，不静默结束仍在执行任务的原会话。权限仍按当前角色、撤权和权利限制核对。

续接先在选定的私有会话文件保存原 ID、TTL、原键（同一文件上的续接串行），再发出请求。收到新 token 后核对服务端会话 ID 并原子保存；stdout 只有非秘密会话描述、operation ID、replayed、local_status。响应丢失时复用同一文件、ID、TTL 与键；若原结果已保存且仍有效，返回 `saved`；否则 `needs_reconciliation`，服务器不会重发 token 或再次签发。保留旧文件及待对账信息，不以新键盲试。若不得不另行换会话，先按原回执核对已签发的会话及当前授权，交由有权人员按现有策略处理。不并行用 login/setup/end/exchange 改写同一个会话文件。

这仅改善正常 Agent 接棒和短会话恢复；不会把人的密码/TOTP/会话/HumanGrant 交给 Agent，也不完成设计中的跨主体敏感动作接棒。真人必须通过既有独立的目标绑定审批和本人会话完成敏感操作。

## 命令与稳定输出

参数位于命令/子命令之后；公共参数可放在其余参数前后。所有成功输出均为一行 JSON；`--json` 显式声明这一默认行为。服务端结构化错误写 stderr，保留 `code`、`retryable`、`recovery_action`、`request_id`、`operation_id` 等；不打印网络错误中的 URL。输出删除 token、口令、一次性秘密和临时传输 URL，错误文本中的签名 URL 与请求凭据也会脱敏。调用者应按机器字段处理错误，不解析消息文字。

| 命令 | 参数与行为 |
| --- | --- |
| `meta` | 无需凭据，读取公共实例能力 |
| `capabilities` | 无需凭据，分页读取构建操作目录；不是授权或验收结果 |
| `versions` | `--asset ID [--cursor CURSOR --limit N]`，授权历史版本页 |
| `rights show` | `--asset ID --version ID`，当前有效 rights 与证据修订 |
| `rights evidence` | `--input JSON --idempotency-key KEY`，正式来源证据追加 |
| `whoami` | 读取当前身份与会话 |
| `project list` | `--limit`、`--cursor`、`--view brief\|full` |
| `project show` | `--name PROJECT_KEY` |
| `project create` | `--input project.json --idempotency-key KEY` |
| `types` | 可选 `--name TYPE` |
| `upload` | `--input push.yaml [--directory DIR] [--state FILE]`，上传并核验文件但不提交版本 |
| `upload status/cancel` | `--upload ID`，查询或取消服务端上传会话 |
| `upload check` | `--upload ID --input files.json`，显式调用授权范围内内容检查 |
| `push` | 与 upload 相同参数，上传后提交版本 |
| `commit` | `--upload ID --input commit.json --idempotency-key KEY` |
| `show` | `--asset ID [--version ID] --view brief\|full`，也支持 `--ref lantai://...` |
| `pull` | `--asset ID --version ID --directory DIR [--purpose archive_review]`，也支持永久 `--ref` |
| `metadata get` | `--asset ID` 返回当前 full 资产描述 |
| `metadata set` | `--asset ID --input patch.json --if-match '"REVISION"' --idempotency-key KEY` |
| `search` | `--query TEXT --project ID --type TYPE --limit N --cursor CURSOR --view brief\|full`，按需给出过滤条件 |
| `operation` | `--id ID`，对账稳定操作，不自动推进状态 |
| `plugin import/list/enablements/probe/commands` | 扩展包静态导入（`--input {asset_id,version_id} --idempotency-key KEY`）、登记与启用诊断、按 `--id` 重跑已授权探测、列出对本人生效的本机命令；启停经 `human prepare` |
| `ext install/list/remove/run` | 显式本机扩展：`--registry FILE`（或 `LANTAI_EXTENSIONS`）为私有注册表；`install --package DIR` 只登记服务器当前启用的精确包；`run <plugin-id> <command> --output DIR [--input-file F] [--arg A]` 复验摘要与启用后运行一次，不查 PATH/CWD；见[扩展包治理](extension-governance.md) |

`--ref` 在访问资源前核对 `/meta` 的 `instance_id`，不能把外馆永久引用当成本馆 ID。`show` 的默认视图是 brief；`pull` 始终读取 full 精确版本。分页由服务端授权过滤，CLI 不以本地缓存推断可见性。metadata 冲突返回原错误，不静默刷新修订或覆盖。

| 退出码 | 含义 |
| --- | --- |
| 0 | 成功取得回执；提交回执中的 `description_pending` 仍须检查 |
| 1 | 服务端领域拒绝，包括无权限 |
| 2 | 参数、请求格式或 schema 错误 |
| 3 | 本机文件、网络、响应协议或客户端内部错误 |
| 4 | 冲突/前置条件失败（HTTP 409/412） |
| 5 | 认证失败（HTTP 401） |
| 6 | 服务端可重试错误或配额/限流；是否重试仍须读取 `retryable` |
| 130 | context 取消 |

## 上传与提交恢复

`push.yaml` 是本机命令输入，`project_id` 用于创建上传，其余字段传给 commit。它不是服务器 `manifest.yaml` 的替代格式。`content.files` 的 `path` 相对于 `--directory`，默认相对于输入文件目录。省略摘要时 CLI 流式计算 `sha256` 和 `size`；如果给出了摘要，真实文件必须与申报摘要和大小一致。

```yaml
project_id: PROJECT_ID
slug: sample
content:
  asset_type: doc
  files:
    - path: sample.txt
      role: source
  rights:
    usage: production
    license: CC0-1.0
    redistribute_raw: true
    noai: false
    sensitivity: normal
describe:
  title: Sample
```

```sh
lantai push --server https://gateway.example --session-file session.json --input push.yaml --state push.state.json
# 网络中断后运行完全相同的命令，保留 state；不要换 key 或另建上传。
lantai operation --server https://gateway.example --session-file session.json --id OPERATION_ID
lantai pull --server https://gateway.example --session-file session.json --asset ASSET_ID --version VERSION_ID --directory working-copy
```

`resource_push` 使用同一 `PushInput`：`input.content.rights`、`metadata`、`producer`、`describe` 和 `task` 是 JSON 对象，`uses` 是数组，不能把原始 JSON 转成字节数组。工具 schema 从嵌入的公共提交契约投影，保留字段、枚举和未知字段校验；只有本机计算的文件摘要/大小及服务端既定的可选字段作输入适配。`rights.noai` 与 `redistribute_raw` 省略时为 false；整个 `rights` 省略或为 null 时，新资产由领域拒绝，已有资产按当前规则继承。输入结构校验发生在创建本机恢复状态和远程上传之前；授权、依赖、生产者身份、提交和继承规则仍由服务端复验。

状态文件在首次网络写入前持久化两个独立的 create/commit 幂等键，绑定 origin、完整输入及文件摘要；服务端返回后保存 upload/operation ID。每次恢复重新核对本机文件与请求绑定，GET 上传状态并仅补缺少的分片。每个分片先按服务端大小流式散列，再以 `Lantai-Part-Sha256` 发送；complete 由服务端核对整个文件。不同输入复用原状态返回 `IDEMPOTENCY_CONFLICT`，恢复原输入后继续使用原状态和键；状态格式、服务器绑定错误或键缺失返回 `SCHEMA_INVALID`。这些错误均不可自动重试，`recovery_action=fix_request`，拒绝发生在远程上传请求之前，原状态不被改写。状态旁的 `.lock` 用操作系统文件锁防止同一恢复文件的并发写入；崩溃自动释放锁，保留 lock 文件是正常行为。

发送提交前先保存 `committing`。响应丢失后读取原 operation，再以同一 commit key 重放，取回权威回执；不会生成第二个版本或自动换键。禁用 Go HTTP 客户端基于 `Idempotency-Key` 的隐式请求体重放，恢复流程由显式对账控制。若服务端返回需要恢复/人工处理的错误，保留状态并返回该错误。单独使用 `commit` 时调用者负责持久保存其输入、key 与 upload ID。

状态文件不保存会话或授权 URL。它包含业务请求摘要、对象 ID、键和已收到的版本回执，应按私有工作数据保存。取消上传是显式 `upload cancel`；context 取消只停止本机请求并保留恢复机会，不擅自销毁服务端内容。

MCP 的上传源目录、下载目标目录以及 `state` 的父目录必须预先存在于配置的工作区内。目录缺失、不可访问或实际为普通文件时，返回本地 `SCHEMA_INVALID`、`retryable=false`、`recovery_action=fix_request`，不附带 operation ID，也不发起远程上传。调用方先创建工作区内的目录或选择已有目录，再复用原输入和 state 路径；客户端不自动创建父目录。路径穿越、逃逸工作区的符号链接和 state 符号链接仍被拒绝。

### 文件已提交、初始著录未完成

`description_pending=true` 与 `description_error` 是提交回执已有的部分成功字段：`asset_id`、`version_id`、`committed_at` 和永久引用指向**已经提交**的文件版本，初始标题等著录尚未生效。这不同于提交响应丢失、结果未知，也不同于文件入藏失败。可以立即用回执中的精确版本执行 `show` / `resource_read` 和 `pull` / `resource_pull`。

CLI 的 `push` / `commit` 保留 stdout 的原始 JSON 和退出码 0，在 stderr 另给出警告；MCP 保留原 `structuredContent`、成功状态和永久资源链接，另附文本说明。自动化调用方必须检查已有的 `description_pending`，不能只看进程退出码或 MCP `isError`，也不要靠解析提示文字裁决业务结果。

最小权限要分开考虑：

| 目标 | 角色与 scope |
| --- | --- |
| 上传并提交文件 | 同一项目的 `contributor` 或 `owner`，以及 `ingest` |
| 精确读取和下载 | 该项目的可读角色以及 `read`；文件用途与权利规则仍须通过 |
| 完成自己新资产的初始著录 | 合适的项目角色以及 `organize`；`contributor` 可以修改自己资产的著录 |

仅 `read,ingest,self` 的 contributor 可以完成文件闭环，但不能完成需要 `catalog.patch_own_metadata` 的初始著录；此时回执可出现 `description_error=FORBIDDEN`。初始著录即使省略 `describe` 也会尝试生成，删掉标题字段不是权限修复。客户端不会为此增加 scope 或角色。

恢复时保留原输入、state、upload/operation ID 和幂等键，先区分已提交文件与待完成著录。**不要换 state/key、另建上传或重新创建资产来“修复”这个已提交版本。** 后续是否完成著录，须按现有权限和服务状态单独决定；需要新权限时由用户授权。相同输入与 state 的显式重放会取回原版本并尝试原后续步骤，权限仍不足时继续返回同一部分成功回执，不会新建版本。真实案例及测试见[最小权限入藏的部分成功](../testing/minimal-ingest-partial-result.md)。

MCP 调用方报告超时，不证明适配器收到了取消通知，也不证明服务端事务已经结束。只有取消传播到适配器的请求 context，客户端才会中止相应 HTTP 请求；已经接受的服务端命令仍须对账。调用方应保留原输入、状态文件和幂等键，使用已有 operation ID 查询结果，再按上述恢复流程继续。没有 operation ID 的本机冲突按 `fix_request` 处理；不能轮询不存在的操作，也不能因超时自动换键或创建第二次提交。真实 Codex 的取消通知与进程结束行为须以对应版本的实测证据为准。

## 候选检索

目录 `search` 仍按字面子串、asset_id 游标分页；现在 CLI 也接受可重复 `--tag` 精确标签。需要当前项目的多词或相似候选时显式使用：

```sh
lantai search candidates --project PROJECT_ID --mode terms --query '雨夜 街巷' --tag '场景' --limit 10
lantai search candidates --project PROJECT_ID --mode similar --query '雨夜街景'
lantai search candidates --project PROJECT_ID --mode similar --similar-to ASSET_ID
```

沿用公共 server/session 参数。MCP 对应 `resource_candidates`（project_id、mode、query 或 similar_to，tags、asset_type、limit）。响应带 method、score、complete/truncated、state、固定版本引用；只在同一项目内经实时权限及权利核对的安全著录上匹配。每次覆盖至多 16,384 个投影身份，返回至多 20 条；`truncated=true` 不可当成全项目排名或完整工作集，`complete=true` 也不是索引已追上全部业务事件的保证。新著录词可能等待投影追赶。`character_ngrams/v1` 是本机字面 n-gram 相似，并非语义模型。需进一步通过精确版本读取和用途核对取用。细节见[查询投影](query.md#单项目候选检索)。

## 精确拉取与中断恢复

CLI `pull --purpose` 与 MCP `resource_pull.purpose` 使用公共 read-grant 契约中的固定用途：`archive_review`、`reference`、`production`、`generative_input`、`raw_export`。CLI 默认 `archive_review`；MCP 必须显式选择枚举值，不能填自由文本理由。工具 schema 从同一契约投影枚举；合法枚举不表示已获授权，服务端仍按用途检查权利与访问权限。

pull 先取得 exact manifest，为每个文件申请当前会话的 read grant，核对路径、摘要、大小一致后才使用服务端 URL。新运行重新授权，不持久化短时 URL。已有相同内容文件会重新计算摘要后跳过；内容不同则返回 `PATH_CONFLICT`，不可自动重试，`recovery_action=fix_request`。此时保留原文件，不开始文件传输、不创建下载临时文件；调用方保留原目标并选择空目标目录，不自动覆盖。

下载写入同目录 `NAME.lantai-part`，绑定信息写入 `NAME.lantai-download.json`。稳定的 `NAME.lantai-lock` 跨进程文件锁覆盖读取、续传、校验与发布全程；同目标并发下载立即返回可见的本机错误，锁文件保留以避免锁定不同 inode。Range 恢复必须得到正确的 206 和精确 `Content-Range`；服务端忽略 Range 时不追加字节。完整大小和 SHA-256 通过后，以硬链接原子发布且不覆盖已有目标，再移除临时文件。摘要失败会把部分数据归零，避免后续继续使用损坏内容。目标文件系统必须支持同目录硬链接；不支持时保留已验证的部分文件并返回错误。

上传源和下载目标均使用 Go `os.Root` 限制在指定的工作目录内，符号链接不能逃出该目录。拒绝绝对路径、`..`、Windows 特殊路径、保留设备名、非 NFC 路径、大小写/目录冲突和恢复文件保留后缀。上传与下载均使用固定 256 KiB 缓冲区，不把素材整体读入内存。JSON 请求/响应与本机命令输入上限 8 MiB。

## 人员设置与管理命令

CLI 不自行确认 HumanGrant。管理员显式完成三步：

1. `identity challenge --input command.json`，输入含 `action`、`command` 和可选 `operation_id`，审阅服务端 challenge。
2. `identity verify --id CHALLENGE_ID --credentials-file code.json`，私有 JSON 含 `code`。
3. `identity execute --input granted-command.json --idempotency-key KEY`，输入含相同 action/command 与 `grant_id`。登记主体或签发凭据还必须指定新的 `--secret-file`。

`identity principal --id ID` 与 `identity members --project ID` 提供只读核对。受支持 action 由服务端白名单限制。

新成员使用 `session setup --credentials-file setup.json --session-file session.json`（私有 JSON 含 name/code），然后 `identity enroll --secret-file enrollment.json`、`identity password --credentials-file password.json`、`identity confirm --credentials-file code.json --secret-file recovery.json`。含 TOTP seed、配置 URI、恢复码或一次性凭据的完整响应只保存至指定私有文件，不输出到终端。已有秘密输出文件不被覆盖。发生响应丢失时应对账，不自动重新签发一次性秘密。

### 个人素材读取名单

先用 `lantai project show --name PROJECT_KEY`、MCP `project_read` 或网页“我的项目”中的项目详情核对当前会话。已授权的单项目查询在 brief 和 full 中都返回 `personal_read.allowed` 与 `personal_read.guidance`。前者只表示查询时本会话能否通过本项目的 `personal.read` 检查，后者提示下一步。即使项目为空也返回相同格式。项目列表、创建回执和旧版服务端可能没有该字段，缺失表示未知。权限变化后重新读取项目，勿从搜索结果推断名单或素材是否存在。

若为 `false`，先核对账号、项目和会话范围。普通成员及 Agent 请联系项目负责人。本人确认只变更本人权限，不能替 Agent 或其他人加入。若为 `true`，每次读取和下载仍须通过固定版本、实际用途等检查。

项目的 `personal.readers` 默认为空。读取标为 `personal` 的素材时，项目成员资格、会话读取范围和该名单同时生效。项目所有者或兼任项目成员的系统管理员只能通过本人的 CLI 会话加入或退出名单。发起挑战、执行命令和重放回执时均复核 CLI 会话、项目成员资格和策略管理权限。**变更影响整个项目，包括以后新增的个人素材。** 它保留其他读者和素材原有的用途、来源及分发限制。

用 `login` 创建仅限目标项目的本人会话，`--input` 选择 `read`、`admin` 和 `self`。登录时不要传 `purpose` 或 `model`。下列命令沿用已配置的 `LANTAI_SERVER` 和私有会话文件 `LANTAI_SESSION`。

1. 运行 `lantai whoami` 核对本人和项目。运行 `lantai identity members --project PROJECT_ID`，取响应顶层的 `revision` 作为项目访问控制修订。它与资产版本号、项目著录修订及策略行修订相互独立。
2. 将下面的 `project_id` 和示例值 `7` 替换为实际值，保存为 `command.json`。运行 `lantai identity challenge --input command.json`。核对服务端返回的完整摘要、目标账号、项目、操作方向和修订。仅本人可继续批准。
3. 按上节的 `identity verify` 和 `identity execute` 流程使用新的动态码及相同命令。执行请求只在顶层加入 `grant_id`。同一请求的响应丢失时保留原幂等键。若项目访问控制修订变化，重新核对项目后再发起授权。
4. 用 `show --asset ASSET_ID --version VERSION_ID` 和 `pull --asset ASSET_ID --version VERSION_ID --purpose archive_review --directory EMPTY_DIR` 验证可见性及归档提取。需要退出名单时，读取新修订，再用 `remove_self` 重新申请本人授权。撤销不删除已下载到本地的文件。

```json
{
  "action": "identity.set_project_policy",
  "command": {
    "project_id": "PROJECT_ID",
    "key": "personal.readers",
    "change": "add_self",
    "expected_project_revision": 7
  }
}
```

此接口仅接受 `personal.readers` 的 `add_self` 和 `remove_self`。服务端从已认证会话绑定主体，拒绝指定其他人、提交整份名单或修改别的策略。未接入本命令的旧服务端会拒绝动作。

## 验证边界

包测试覆盖同源凭据保护、拒绝重定向、URL/凭据脱敏、私有文件、并发状态锁、连接池隔离、取消、分片丢响应、同键提交对账、Range 中断续传、摘要失败、目标路径约束、稳定退出码和条件更新。真实服务闭环由服务集成测试负责；这些开发测试不替代独立 TEST 卡要求的 1 GiB 压测、100 次接口 p95 或 Linux/macOS/Windows 实机行为证据。交叉编译只证明编译兼容。

## 限时下载链接

`download-link` / `backups download-link` 与对应 stdio MCP 工具只返回下载描述符；GET 仍需要同一会话。整馆包链接复用管理员的精确包 HumanGrant，不签发证明或提升 Agent 权限。命令、响应、私有保存及下载方式见[下载链接](download-links.md)。

`Client.ReadResourceJSON` 是完整资源分段/文件清单适配器的专用 GET 入口：只接受
规范的准确 full asset/full version 或当前 rights 路径，成功响应硬预算为
`6 × 16 MiB + 64 KiB`，用于覆盖默认 16 MiB manifest 的最坏 JSON 转义及固定外层。
它不改变 `Client.Do`、写请求或错误响应的 8 MiB 限制，也不接受其它路径、额外
query、编码路径、fragment 或跨 origin URL。对象超过预算明确失败；当前著录
extra 没有全局大小保证。每个分段重新读取、授权并校验，详细完整性规则见
[Agent 资源操作](agent-resources.md)。

CLI `show --view full` / `metadata get`、MCP 准确资源 full/rights 以及客户端内部
准确 manifest 和当前对象读取统一调用 `ReadResourceJSON`；普通 brief/list
调用仍用 `Do`。MCP 输出仍严格限于完整序列化 64 KiB，大 whole 结果返回
`QUOTA_EXCEEDED` 并明确指引 `resource_read_chunk` 或 `resource_files`，不把
大资源的底层 8 MiB 读取失败当作分段结果。CLI full JSON 可以完整重定向；
读取预算扩大不改变写请求、固定版本校验、原幂等键或每次实时授权。
