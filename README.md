# Lantai · 兰台


容器默认将只读部署模板初始化为卷内服务所有的配置文件；旧只读配置 bind 可由 [升级脚本](deploy/upgrade-config.py) 在保留原卷和配置输入、只读核验实例/五库绑定/现有密钥后自动迁入，无需手工复制配置或密钥。已有有效配置不覆盖，未知状态明确拒绝；首次写入中断可安全重试。完整包恢复保持只读根、cap_drop 与 NNP，配置恢复门禁不变。升级启动失败会仅停止当前项目 core/gateway 并核对状态；停止或核对失败时明确报告可能仍在运行，不直接重试。执行流程及限制见 [部署说明](docs/deployment.md#旧只读配置-bind-的自动迁移)。
**面向 Agent 的素材档案库与协作工作台。**

简体中文 · [English](README.en.md)

Lantai 管理图像、视频、音频、配置、文档，以及 3D 模型、动作、角色和场景。多个 Agent 在项目权限内完成入藏、著录、制作、校验与交接，人负责审定。每次交付保留明确的版本、来源、检查证据和操作记录，让下一位参与者能找到并复现所用素材。

“兰台”取名自汉代的图籍档案收藏机构。Agent 如令史，负责存取与整理；人对审定结论负责。

新增[隔离恢复演练](docs/contracts/recovery-drill.md)：`serve-drill` 仅开放独立恢复副本的本机受限服务，保留正式恢复门闩，允许源实例继续在线而不虚报停机或备份后对账完成。外部执行、备份与自动调度关闭；演练数据不能直接提升为正式接管。

在“我的项目”打开项目详情，或运行 `lantai project show --name PROJECT_KEY`、MCP `project_read`，可核对当前会话的个人素材读取权限和下一步。项目所有者和兼任项目成员的系统管理员可通过 [CLI 本人确认](docs/contracts/client.md#个人素材读取名单)加入或退出本项目的 `personal.readers`。角色本身不授予个人素材读取权。

## 当前状态

项目处于**开发起步阶段**。已建立 Go 工程与公共契约：标识、摘要与规范化、请求幂等与回执、错误模型、事件信封、操作阶段、跨模块接口与桩，以及执行与扩展宿主的公共约定。M1 的实例底座与身份模块也已实现：数据根单实例锁、五库按库迁移与兼容矩阵、维护屏障与就绪门禁，本机一次性初始化（口令、TOTP、恢复码）、会话与委托、实时授权与撤权顺序、凭据与策略管理的动作绑定人类授权，以及受限的因子恢复。资源与存储的 M1 部分（T02）也已实现：跨平台路径规则、版本清单的规范化与冻结、带代次的路径别名与引用解析、说明的条件修订，内容寻址的原件库、分片上传与断点续传、绑定操作的内容复用授权、绑定本人会话并逐请求复核的读取授权与 Range 下载、幂等的版本文件安装与隔离、证据追加，以及交互/批量两档的传输准入。台账与溯源的 M1 部分（T03）已补齐持久占名、版本预留与提交、说明生效修订、权威读取与恢复核对、不可变来源链和用途限制；事件与查询的 M1 部分（T04）已实现多源 outbox 收录、事务消费与待执行命令、审计导出与水位约束裁剪、可重建目录/文本/关联投影和内部重同步模型。上述模块已使用真实实例、身份、文件与 SQLite 库联合测试；M1 整体门禁仍另行验收。

T05/T06 的 M1 交付为任务、流程与执行协议、状态判定、静态接口桩和正反例；T05 的 M2 任务与流程已作为内部服务实现（见下文）。T07 提供真实 REST 与薄 CLI：经会话完成项目/类型查询、可恢复上传与幂等提交、精确版本调阅/下载、条件著录更新、查询和 operation 状态。`lantai serve` 静态组装真实模块，提供分开的 API/传输内部监听、开发 merged 模式及仅本机运维端点；JSON 与文件传输采用独立连接池。

[SD 卡只读清单](docs/contracts/asset-import.md#先看清单再独立选入)使用 `asset import preflight` 检查配对、缺搭档和阻塞项。仍须明确选择目录并审阅正式计划。

管理员可用 [`backups show` 和 `backups download`](docs/contracts/backup-clients.md#原任务的发布与下载诊断) 诊断发布与下载、按原任务安全重试。网页支持本地大小核对。[一镜头三份试音](docs/design/production-next-slices.md#在隔离实例运行试音样例)用合成资料演示明确选择、固定版本、用途复验与工作集审计。[两镜头短剧样例](docs/design/production-next-slices.md#两镜头合成镜头板)用真实 CLI 核对脚本、静帧和测试音频，分别查看并行质检与人审，比较第二镜头退回前后的固定候选。

远程 CLI 的 `download-link` 与 `backups download-link`、stdio MCP 的 `resource_download_link` 与 `backup_download_link` 可获取限时下载描述符（URL、摘要、大小、有效期及必要请求头）；下载仍绑定原会话，整馆备份另须本人管理员的精确包批准。使用与边界见[下载链接](docs/contracts/download-links.md)。

T08 已提供共同备份与空目录恢复：四个权威库和可变文件（包括仍保留的回收站版本及证据）在同一维护屏障捕获，持久 backup pin 保护原件复制，中断可续跑；恢复提升代际、撤销旧凭据、轮换主密钥，完成新管理员设置、索引重建及本机对账后才允许启动。`backup`、`backup-verify`、`restore`、`restore-complete`、`fsck`、`recover`、`reindex` 与既有 `init`、`migrate`、`doctor`、`recover-admin`、`serve` 构成本机命令；新升级要求完整备份。已提供单 HTTPS 网关、容器/systemd 通用模板、本机健康/就绪/指标与脱敏访问日志。T09 已实现统一清单和官方内置静态登记，可核验包及核心发布来源。

开发分支新增管理员网页备份管理、持久每日计划和[运行中互斥备份](docs/online-backup.md)。部署时一次性挂载可独立保存的私有备份卷。管理员网页、认证 API、每日计划和 `backup-online` 共用 core 协调器。每个新任务在实际目录检查原子无覆盖发布，失败时保持业务运行。通过后排空业务请求及后台写入，备份和验证全程暂停业务。支持状态、取消和重启后的显式续传。普通会话在复制中到期时可重新严格认证，取得仅限当前备份查询/取消的短期控制身份。此能力不属于已发布 rc.4，尚未完成 NAS 验收。

本分支新增[自包含恢复包](docs/recovery-package.md)：默认备份自动包含恢复所需材料，页面、API、每日计划和命令共用 core 实现。新目标从安装入口上传单包，无需原设备、另拷主密钥或恢复口令；确认新管理员和恢复点后才开放业务。包本身具有敏感恢复能力，下载须重新确认管理员授权，文件须按私密资料保管。此新增能力不追认为 rc.6 已具备，发布及 NAS 现场验收另行进行。

素材管理与完整备份的[联合开发回归](docs/testing/asset-recovery.md)覆盖九类合成资料的批次入藏与重试、精确检索、历史固定版本、工作集，以及只持完整包恢复后原资产追加 v3、三版本验证和同 origin 旧 pending/unknown 状态对账。导入历史回执与本次远端验证有独立标志，迁移核验不能只相信本地缓存。另有显式启用的[恢复后 Blender/ComfyUI 原生续做](docs/testing/asset-native-continuation.md)，以及审批、Hold/GC、跨身份权限的恢复组合测试。客户端本地计划和状态仍单独保管；这不代表真实素材迁移、独立验收或 NAS 已完成。

M2 的 T01/T02 领域适配已加入：资源与插件管理的动作绑定人审批次、项目里程碑与负责人条件配置、回收/恢复/清除文件适配与 GC 保留检查，以及版本化项目上下文/决议读取。审定、任务查询、插件启用和 GC 调度的接口均已由 T03/T05/T09/T08 接线；任务、人审和生命周期远程入口已由 T07 接线，里程碑配置与受权进度也提供 REST 入口；到期清除与 GC 调度默认关闭，需部署配置显式开启。详见[M2 协作适配契约](docs/contracts/collaboration-foundation.md)。

T03/T04 已新增内部领域接口：不可变讨论、锁与人类控制命令、固定验收目标与证据接受、人审批次、发布回执和撤销联动，以及权限事件读取、重同步和身份收件箱。回收、恢复、Hold 和清除已接入持久意图、真实文件恢复、别名代次、旧授权失效、到期提醒和墓碑盘点。权利断言支持追加收紧、人审更正与解除、新证据校验及当前关系复验；已接受的审定和权利证据纳入恢复盘点。首次验收配置经显式 owner 提交和真实人审批准，审定及固定范围豁免有共享协议与稳定标识。审定、讨论与回收事项通过真实台账和当前成员角色接入收件箱，重建事务失败保留原投影及已读位置；不可复验内容权限的墓碑不返回旧路径或原因。目录/批量回收固定授权集合并返回逐项结果；普通删除保留占名，管理员可单独批准释放。未完成删除持续占用配额，成功时刻决定滚动计数窗口；当前 owner 可对账取消尚未移动文件的失败删除，原子释放配额并阻止旧操作再执行。整资产回收可保留旧回收/清除历史，恢复不改变旧条目的独立保留期与 Hold；无文件容器不触发字节动作。证据盘点覆盖回收区孤立记录并核对当前位置，保留异常文件供对账。目录归档按固定集合逐项提交，项目归档核对完整目标和项目级空闲状态，保留历史读取；提醒投递失败可在维护模式分页查询和重试。真实身份与文件测试已覆盖部分接受边界；任务端口现由 T05 真实模块提供，检查执行由 T06、远程协作入口由 T07 接线。详见[审定与协作接口](docs/contracts/review-collaboration.md)。

T05 的 M2 已新增内部任务与流程服务：单席位任务的创建、指派、原子领取、心跳、释放、到期回收、取消、交付、完成与返工，旧 Attempt/fence/恢复代次在领取、交付、证据和台账版本提交的最终接受点一律拒绝；执行权失效后须对账停止与副作用才重新开放。exclusive/advisory 签出由台账提交时的守卫复验。阻塞与交接引用不可变讨论，答复只解除等待。固定顺序流程（制作 →（检查）→（质检）→ 审定 → 发布）按 config 资产中精确版本的定义运行，事件驱动推进、待发命令幂等派发，返工新开轮次并保留历史，只在台账发布成功后完成制作任务、解除下游任务依赖并完成流程；暂停阻止派发与审定，取消传播到任务。T03 审定执行桥、归档空闲判断、任务讨论、T04 收件箱和里程碑进度已接入真实任务端口。检查端口已由 T06 真实 Job 服务接入；T07 提供远程入口与显式 Flow 派发，仍不启动业务自动触发或定时清扫。详见[任务与业务流程契约](docs/contracts/tasks.md)。

T06/T07 已接入手动会话执行、持久检查点与累积预算、人机问答、取消/对账，独立 Job 租约和官方 corecheck 一次性子进程；REST/CLI 覆盖任务、Flow、执行、审定、生命周期、上下文与协作读取。官方 Go SDK stdio MCP 和最小 Python 客户端调用同一 API。 MCP 本机上传的对象输入按公共提交契约校验，覆盖四客户端上传、幂等重放及备份恢复的一致性回归。候选和检查结果须经核心复验，执行成功不代替人审。一次性检查器可返回绑定实际配置的命名业务检查，四项核心检查独立保留；最终人审复验当前启用、审定和项目白名单，历史证据保持可读。详见[手动执行与远程协作](docs/contracts/manual-execution.md)。

Windows 审计清单等原子替换对文件占用错误做有界重试，持续失败保留旧文件与审计水位并明确报错。

普通 Agent 可用 `session status` 区分服务器核验的会话状态、会话到期与长期凭据到期；`session continue` 在原明确授权及有效凭据内换取短会话，原键重放只返回回执，不重新签发秘密。真人审批与敏感操作不变；不自动获取凭据或跨主体接棒。见[客户端会话](docs/contracts/client.md#普通-agent-会话状态与短会话续接)。

CLI/MCP 会明确提示“文件已提交、初始著录待完成”的部分成功回执，并保留精确版本引用。`ingest` 与著录所需的 `organize` 分别授权；不因著录待完成而自动扩权或新建上传。见[客户端恢复与最小权限](docs/contracts/client.md#文件已提交初始著录未完成)。

显式 `search candidates` / MCP `resource_candidates` 提供单项目中文多词、精确标签和本机 n-gram 相似候选。可重建的 1–2 字倒排使候选不再限于旧 512 个身份；当前权限、来源限制、删除状态及匹配结果仍按权威事实复核。返回投影覆盖标志、方法、分数与固定版本引用，不读取原素材正文，也不接入语义或跨模态模型。见[候选检索](docs/contracts/query.md#单项目候选检索)。

仅 `index` 从 2 升到 3 时，先核验升级前完整备份，再停机显式执行 `migrate`。首次启动在 HTTP 监听前重建倒排。回退须用旧程序向独立空目录恢复升级前的完整包。见[升级与独立恢复验证](docs/release-artifacts.md#index-23)。

`lantai asset` 提供素材画像适配、授权分页后的精确标签交集查找、固定版本工作集，以及显式清单的 `import plan/apply/verify`。计划只读并列出未选资料；apply 复用原上传/提交状态，verify 在独立目录逐文件比对。`references plan/copy/rollback` 为明确选中的笔记生成可审阅改链和独立回退副本，保留声明的切换后固定版本清单。角色、来源和业务状态是普通著录，历史“已通过”不会转成核心审定或发布事实。追加版本保留各自画像快照，当前著录另走条件更新。见[素材管理操作](docs/contracts/asset-workflows.md)、[画像与组合查找](docs/contracts/asset-profile.md)和[固定工作集](docs/contracts/workset.md)。这些客户端能力不自动执行工程、迁移真实目录或替代整馆灾备；真实迁移仍需目标环境与恢复验收。

T09 的 M2 已实现一次性文件协议宿主（私有目录、环境白名单、入口核验副本、期限与输出限额、进程组/作业对象回收、临时目录清理失败时拒绝结果，如实发布不具备的隔离能力）、外部包静态导入与台账审定引用、HumanGrant 启停与配置 revision、启用前受限探测、项目白名单、排空/撤权、§11.2 熔断，外部检查器可在固定 Flow 中产出证据；`lantai plugin`/`lantai ext` 与 MCP 投影提供显式本机命令，[`sdk/go/extension`](sdk/go/extension/) 是最小插件 SDK。T08 的到期提醒/清除与可恢复 GC 调度器按作业登记执行、中断续跑，默认关闭。详见[扩展包治理](docs/contracts/extension-governance.md)与[生命周期调度](docs/contracts/lifecycle-scheduler.md)。

网页侧栏将“首页”“我的项目”放在管理入口之前；公开[人工验收帮助](docs/user-guide/acceptance.md)按创建项目与权限、五入口步骤、实际证据和停止条件组织，目录与正文无需 JavaScript。Web 更新独立交付，具体兼容核心以制品 manifest 为准。

资源详情提供可搜索的版本文件列表与非遮罩预览侧栏；桌面可拖动分隔条或用方向键调整比例，在当前浏览器记忆并可恢复默认，小屏改为上下布局。勾选“自动预览”后切换文件自动更新；初始不读取原件，下载仍单独申请，音视频不自动播放。

`web/` 开发候选提供五个管理入口：素材库、迁移中心、工程工作集、备份与恢复、系统管理。八字段画像条件修改、当前有效用途/权利及证据更正、人审/发布/回收站/审计均复用核心权限；工作集可按固定基线回交新版本，再明确修订工作集，旧引用不漂移。批次台账保存责任人、最后动作、阶段和固定证据；服务端复验当前用途、文件、完整工作集、恢复与实际设备作业，缺失、失败、pending、unknown 不会成为接受结论。迁移、工作集、恢复记录可保存为私人 config 资产，随完整包恢复后重新加载。

M1-07 原生续做现有明确的[人审证据闭合路径](api/native-continuation.md)：固定工作集、真实回交字节及支持证据，经原 T05/T06 检查和遵循当前 T03 政策的本人会话／新鲜 TOTP/HumanGrant 审定后（允许人类自审时可由操作者本人完成，禁止时仍须独立审定），由批次最终复核当前适用性。只上传 JSON 或勾选不会通过；取消、撤销及恢复纪元变化使旧证据失效。该门禁属于人类见证，不是核心自动证明 DCC 运行；真实软件和浏览器仍须实测。

首方设备通道通过独立的最长15分钟单项目本人 CLI 会话认领，在网页复核一次码及工作区别名；网页派发原八动作，设备只做出站严格 HTTPS 轮询。本机 inspect 后网页逐个批准精确摘要，T06 持有唯一 JobAttempt/fence；取消、撤权、到期、断线和重启保留原状态与未知副作用。完整私有计划留在本机，后续作业使用绑定结果引用，不传绝对目录或凭据。`lantai assistant inspect|run` 文件方式继续保留。本轮不安装到真实电脑或签发生产持续凭据。缩略图/代理、OBJ线框和依赖解析均有明确格式及预算。见[管理工作台指南](docs/user-guide/admin.md)、[设备协议](api/device-control.md)和[助手说明](internal/localassistant/README.md)。这些能力不追认为已发布版本，真实浏览器、NAS 和原生工程续做仍须各自验收。第三方网页、常驻扩展、自动执行器、AI分类、双向同步、跨馆和自动删源仍未启用；设备助手不是操作系统安全沙箱。

- [架构与一级目录](docs/architecture.md)
- [公共契约](docs/contracts/README.md)
- [共同备份与恢复](docs/contracts/backup-restore.md) / [单网关部署模板](docs/deployment.md)
- [首次管理员设置（逐步指南）](docs/first-setup.md)：引导码在哪里读、Mac/手机如何手动添加 TOTP、恢复码如何保存，以及过期或断线后的判断。
- [发布制品](docs/release-artifacts.md)：维护者手动从通过完整 main CI 的精确提交构建镜像、六平台二进制、Web/help 与部署包及摘要；私有 CA 可由 CLI/MCP 的 `--ca-file` 显式信任。
- [开发与验证命令](docs/development.md)
- [迁移前的软件补验](docs/testing/asset-readiness-gaps.md)：合成 1GiB HTTPS、许可收紧与短会话续办，实际设备和独立验收另行完成。
- [提交定点强杀、恢复与原生文件故障驱动](docs/testing/commit-fault-matrix.md)
- [模块任务与开发顺序](docs/tasks/README.md)
- [服务端、客户端与网页扩展设计](docs/extensions.md)
- [文档导航](docs/README.md)


检查结果先验证完整原始协议，公开检查证据包装保留精确执行来源。正常排空允许在途调用收尾；已完成检查用于新的人审或发布时，仍要求当前启用与探测资格，历史证据保持可读。

Agent 操作覆盖目录：`lantai capabilities` / MCP `capability_list`，逐项列出实际入口、缺口与权限例外；见[操作目录](docs/contracts/agent-operations.md)。

资源客户端补充项目/类型/成员发现、历史版本、准确文件清单分页、完整 JSON 分段读取，以及条件著录和当前 rights 的 MCP 适配；见[Agent 资源操作](docs/contracts/agent-resources.md)。

真人管理员可通过远程 `backups start/resume/cancel/schedule-get/schedule-set` 操作原备份任务和每日计划；历史支持显式有界分页，MCP `backup_read` 可读取计划和历史。写操作仍要求原会话的精确批准，普通 Agent 仍被拒绝；见[备份远程客户端](docs/contracts/backup-clients.md)。

MCP 的 `import_*`、`workset_*`、`references_*` 批次工具复用原 CLI 客户端、显式工作区与原状态；完整计划/回执私有保存，`batch_report_page` 只返回有界元数据。上传状态、取消、去重检查与独立提交保留原上传和幂等键；见[批次工具](docs/contracts/agent-batches.md)。

管理档案与迁移批次支持 CLI/MCP 准备、原状态保存、发现、准确读取、显式修订及原核心核验；未完成导入状态和真人见证边界保留，见[管理档案契约](docs/contracts/management-records.md)。

MCP 补充任务管理、显式 Flow 派发、Run 取消/对账、Job 操作与有界记录读取；权限和真人输入边界沿用原领域规则，见[Agent 编排适配](docs/contracts/agent-orchestration.md)。

协作 MCP 覆盖收件箱已读、完整重同步、审定目标、有效审定后发布、普通回收/恢复及里程碑；CLI/MCP 里程碑和扩展发现支持有界分页/分段，现行人类治理边界保持，见[协作适配](docs/contracts/agent-collaboration.md)。

新增 `asset metadata plan/apply` 与对应 MCP 批量著录工具：逐资产冻结原 revision/patch，复用原条件 PATCH 和独立稳定 key，保留部分/冲突并重读核验当前结果；见[批量著录](docs/contracts/metadata-batches.md)。

固定业务 Flow 提供显式版本 2+ 的[并行质检汇合](docs/contracts/parallel-qa.md)：2–4 个独立 checker 席位，报告绑定固定候选版本和质检 Attempt。全部合法结案后才可返工或提交真人审定，未知分支保留待对账。`lantai flow qa` / MCP `flow_qa_read` 只读本轮汇合；旧顺序定义、显式派发和发布权限不变。

显式本机 `runner comfy` 提供[固定素材 ComfyUI 生产回收](docs/contracts/comfy-production.md) 首切片：固定工作集、单次渲染 attempt、对账、技术质检与来源绑定入藏；`runner comfy-status` 只读原 attempt。可选已授权登记与 boot 证据不证明远程节点身份或未执行；归档幂等不等同渲染去重，v0.47.0 合成支持、实际模型/GPU/跨机另验。

`runner handoff-prepare/receipt/reconcile/status` 提供[固定制作交接对账](docs/contracts/comfy-production.md#跨机制作交接对账)。原机离线提取脱敏回执，接收方按当前设备登记、任务与运行核对原 attempt、输入和返回 PNG。断联保留未决，技术观察不授予执行或审定权。仅本机合成验证。

显式本机 `runner text` 提供[受控文稿 Runner](docs/contracts/production-runner.md)：选择一项未领取过的新文稿任务，沿用服务端租约、预算、检查点和交付；回执关联封存结果、固定版本及可用 `pull` 独立核验的 SHA-256。固定合成探针仅用隔离 Hermes 与 loopback 模型夹具验证，不代表真实 OpenAI 推理或计费；不自动派发、审定或发布。

`asset dependencies` / MCP `dependency_analyze` 为明确选中的 OBJ/MTL/ComfyUI 文本提供有界、摘要绑定的依赖候选，保留未知项且不加载外部内容；见[选定依赖分析](docs/contracts/selected-dependencies.md)。

`asset workset handoff` 和本地 stdio MCP `workset_handoff` 提供[只读交接清单](docs/contracts/selected-dependencies.md#工作集只读交接清单)。人和 Agent 可分别核对历史回执、本机字节和自备的 ComfyUI 静态清单。用 `lantai mcp --handoff-only --workspace DIR` 离线启动。清单不检查远端权利、不测试原生重开，也不授予执行权。

CLI/MCP 已提供私人固定工作集记录的列举、保存/重开、原状态返库和显式采纳；旧引用保持固定，实际核心回执与当前用途复验后才准备新记录，见[工作集契约](docs/contracts/workset.md#私人工作集记录与明确返库)。

素材详情提供显式本地 MP4/WebM 三个定点帧、32 MiB 内 PCM16/24 WAV 峰值概览与可选单样本帧数值核读，以及受限内嵌 GLB 网格线框；冻结版本比较后可选择共同图片并排。按当前用途检查、完整 SHA 与有界处理，仅本页查看，不自动入藏或审定，不提供采样精确编辑、真实 DCC/GPU 渲染或通用转码。见[媒体派生](docs/contracts/asset-derivations.md)。

管理员可用本机 `backup-package-status` 只读核验完成快照、最终完整包和保留临时包，原失败任务续传可安全重用唯一精确匹配且已验证的完整临时包；详细脱敏阶段错误、容量检查和无替换发布见[恢复包](docs/recovery-package.md#已完成快照但完整包未发布诊断和同点续传)。

`runner queue/status/nodes` 为当前授权范围内的手动任务候选、原私有 Runner 与服务端独立对账、设备登记观察。项目详情和协作页的 [Runner 只读视图](docs/contracts/production-runner.md#项目内的-runner-只读视图)分别展示任务、服务端运行记录、本人可见的交付回执和节点登记。预览不会入队、派发或探测节点，预算及人工审批规则不变。

[SD 卡批量导入](docs/contracts/asset-import.md#sd-卡逐文件入藏)在 macOS/Linux 的 CLI 与 stdio MCP 上沿用 `asset import plan/apply/verify`，按源相对路径分别记录 RAW、JPEG、WAV 和配对关系。执行需独立确认计划摘要，原状态可续办并核验固定版本。Runner 只读视图按证据区分等待授权、输入欠缺、执行未知和产物待核验，提供查询原尝试、Job 和 Runner 回执的命令。节点登记不表示在线。

`asset workset audit` 复验固定工作集本机实际字节及依赖，`asset import audit` 复验原计划并按声明项目估算重复字节；不授予远程权限、不自动合并/删除。真实跨机制作、多模态检索和短片交付仍按[分阶段设计](docs/design/production-next-slices.md)另验。

现行完整备份格式和独立恢复不变；管理员本机 `backup-evaluate` 只读核验两份同实例/代次完整包或兼容快照，估算相同不可变 CAS 字节；`backup-store import/export` 在本机 macOS/Linux 专用私有目录中离线导入已经完成的包，复用已核验 CAS 原件并逐点导出字节完全相同的独立完整包。另有显式构建标签的[在线增量合成验证](docs/design/incremental-backup-evaluation.md#在线增量合成首切片)，测试二进制支持 stdin 手动验证和按原 ID 的重启对账，分别列出共享点完成与独立包核验结果。实验不接入现有管理 API、界面、在线命令或计划，不引入 GC 或新恢复格式。

固定版本比较、PNG/JPEG/WebP缩略图与PNG代理、受限OBJ/内嵌GLB结构与线框、PCM16/24 WAV峰值与可选单样本帧数值核读、固定两版图像并排及Unicode工作集TAR已有CLI/MCP[有界派生入口](docs/contracts/asset-derivations.md)；实际源授权与字节重验，产物和完整回执私有保存，拒绝后不自动换用途。

新目标恢复控制和恢复后所选版本证据已有[CLI入口](docs/contracts/recovery-clients.md)，复用原安装认领、本人因素和HumanOnly实例读取；证据来自真实核心回执及实际逐文件检查，历史重开不恢复当前通过结论。

使用方可加载仓库内的 [Lantai 操作 skill](sdk/skills/lantai-operations/SKILL.md)，按已安装 CLI/MCP 完成发现、操作和原状态对账；[安装与验证](docs/contracts/operation-skill.md)区分协议测试与真实客户端实测。[真人接棒评估](docs/design/agent-human-handoff.md)仅为设计，HumanOnly 与原批准边界保持。

## 要解决的问题

- **素材有据可查**：稳定资产 ID、不可变版本、文件清单、来源与许可记录。
- **协作有明确交接**：任务、执行轮次、租约和验收证据，迟到的执行结果不能覆盖当前工作。
- **审定和发布可追溯**：质检建议、人审结论和当前发布版本分别记录，支持退回、重新提交和发布回滚。
- **失败能够恢复**：文件提交、操作回执、事件重放、回收站与备份恢复按明确协议推进。
- **自动化有扩展位置**：为任务式 Agent workflow 预留执行适配器、检查点、预算、人工等待与触发机制。

实现优先级：**数据正确 → Agent 可用 → 协作顺畅 → 人可查看 → 展示体验**。

## 架构方向

采用 **Go 模块化单体 + 文件存储 + 五个 SQLite 库**。CLI、MCP 和独立网页通过公开接口访问核心；节点执行素材处理或托管 Agent，会话权限由服务端签发。

```mermaid
flowchart LR
    Client[CLI / MCP / Web / Node] --> Gateway[HTTPS Gateway]
    Gateway --> API[JSON API]
    Gateway --> Transfer[File Transfer]
    subgraph Core[One Go Core Process]
        API --> Modules[Domain Modules]
        Transfer --> Modules
        Modules --> Files[Blobs / Manifests / Evidence]
        Modules --> DB[Five SQLite Databases]
        Ops[Local Operations Listener] --> Modules
    end
```

一个网关端口对外提供服务。核心内部将接口、文件传输和本机运维分开监听；后续推送另加长连接监听。这些监听仍属于同一核心进程。网页交互和批量传输使用不同的资源配额，客户端使用服务端返回的传输地址。

| 存储 | 职责 |
|---|---|
| 文件 | 原件、不可变清单、有修订的著录与追加证据 |
| `main.db` | 身份、权限、策略、敏感操作授权与扩展登记/启用配置 |
| `ledger.db` | 版本登记、审定、发布、锁定与生命周期 |
| `runtime.db` | 会话、任务、租约、流程、作业与扩展实例 |
| `events.db` | 事件派送记录与审计水位 |
| `index.db` | 可重建的目录与检索投影 |

每张表由一个模块负责写入；跨模块、跨库不共享事务、不联表。业务结果、操作回执和 outbox 在所属库内一起提交，后续动作通过可重放事件推进。

## 任务式 Workflow

编排分成两层：

- **业务 Flow**：确定性地推进制作、检查、质检、人审与发布。
- **Agent 执行**：在一个 Task 的授权范围内规划步骤、调用工具、委派子 Agent 并交付候选结果。

执行层预留统一的启动、查询、恢复、取消和取结果协议。DeerFlow 或其他 Agent runtime 可以成为后续适配后端。执行成功仍需经过兰台的验收与发布规则；执行后端不能直接修改审定台账。

M1 预留协议，M2 先接手动 Agent 会话，M3 再接自动运行器与事件、定时触发。详见 [任务与流程](docs/tasks/T05-tasks-workflow.md)和 [Agent 执行与节点](docs/tasks/T06-execution-nodes.md)。

## 插件扩展

插件包统一使用 `extension.yaml`，schema 为 `lantai.extension/v1`，处理器字段也归入这份清单。M1 只实现统一清单、扩展点 ID、内置静态登记，以及产物和证据中的插件 ID、版本与包摘要；仅启用服务端/节点的 processor、validator 扩展点，CLI/Web 字段预留。通用依赖注入、跨插件依赖图与服务容器按实际需求另行建设。

M2 通过文件协议运行一次性处理器（spawn/run/exit），补包治理、撤权、排空、熔断与显式 CLI 扩展；不要求常驻控制协议。M3 提供官方组件与声明式网页插槽，第三方网页隔离另按需求立项，不属于 M3 承诺。核心保留授权、提交、审定、发布与任务租约的最终判断，子进程不等于安全沙箱。[扩展设计](docs/extensions.md)是插件实现规格的唯一权威，[参考评估](docs/references/plugin-systems.md)提供依据，[T09 任务](docs/tasks/T09-extension-platform.md)记录实施范围；M1 的清单与官方内置 `corecheck` 静态组件，以及 M2 的一次性宿主、包治理、熔断与显式 CLI 已实现；常驻控制协议、跨插件依赖与网页宿主未启用。

## 一级目录

容器首次部署支持一个 Compose 配置、一次 `up`：自动准备空卷，通过同一 HTTPS 入口的受保护安装页设置管理员、TOTP 并保存恢复码。重启复用现有实例，不自动迁移或重置数据；旧本机 `init` 继续支持。这是最小安装页，业务网页与网页插件仍按原计划。见[部署说明](docs/deployment.md)。

```text
lantai/
├── api/        # HTTP 契约与生成规则
├── cmd/        # Go 可执行程序入口
├── deploy/     # 通用部署与服务管理模板
├── docs/       # 公开架构、决策与开发任务
├── internal/   # Go 核心、领域模块及内部适配器
├── plugins/    # 官方扩展包、各端贡献与示例
├── schemas/    # 数据、事件、插件与执行协议的 schema
├── scripts/    # 构建、生成、检查与开发辅助脚本
├── sdk/        # 外部客户端与插件 SDK
├── tests/      # 跨模块契约、故障、集成与端到端测试
└── web/        # 独立构建和部署的网页工程
```

源码随对应任务创建。目前已有 `cmd/lantai` 入口（含本机实例命令、服务启动与远程 CLI）、`internal/` 中的公共契约、命令组件、实例生命周期（`operations`）、身份模块（`identity`）、资源存储模块（`catalog`、`storage`）、台账与溯源（`ledger`、`provenance`）、事件与查询（`events`、`query`）、`extensions` 的内置登记、`operations` 的共同备份恢复、`internal/application` 的真实组装、`transport/httpapi` 与 `client`/`cli`、`tests/integration` 的跨模块集成测试、`schemas/` 的公共 schema 与正反例、`api/` 的公共 HTTP 契约和 `scripts/` 的生成与检查脚本；`deploy/` 含通用部署模板，`plugins/corecheck` 含官方静态组件；网页与 SDK 的后续实现按阶段加入。生产数据、数据库、备份和本地配置放在仓库之外。具体边界见[目录说明](docs/architecture.md#top-level-layout)。

## 路线

| 阶段 | 交付重点 |
|---|---|
| M1 数据底座 | 身份与权限、可靠入藏、精确版本调阅、事件、检索重建、备份恢复和跨平台验证 |
| M2 协作底座 | 任务与租约、固定流程、手动 Agent 执行、检查与质检、CLI 人审、发布、回收站和 MCP |
| M3 数据处理与自动化 | 更多处理插件、自动运行器、任务内子 Agent、触发机制与最小网页 |
| M4 数据迁移 | M2 门禁通过后，按独立迁移计划验收与导入；可与 M3 并行 |
| M5–M8 扩展 | 展示增强、语义检索与 DCC 集成、推送与 IM、存储扩容与馆际协作 |

首批开发从 **T00 工程与契约** 开始，再按[任务依赖](docs/tasks/README.md)推进 M1；实例底座（T08.1）、身份安全（T01）、资源存储（T02）、台账/溯源（T03）与事件/查询（T04）已实现各自的 M1 范围，T05/T06 的 M1 协议与 T07 的 REST/CLI 纵向存取也已接入。功能、性能和恢复能力以验收记录为准。

## 参与开发

核心与 CLI 使用 Go（工具链由 `go.mod` 固定），网页计划使用 TypeScript/React，处理插件按处理能力选择语言。提交前运行 `scripts/check.sh`；修改契约后运行 `scripts/generate.sh`。命令、依赖与平台验证状态见[开发与验证](docs/development.md)和[依赖与许可证](docs/dependencies.md)。

公开仓库只接受通用代码、文档、配置模板和合成测试数据。真实素材、凭据、主机地址、私有目录、生产配置与内部笔记原文保留在私有环境。新增第三方代码时保留其许可证与归属信息。

## 许可证

本项目使用 [GNU GPL v3](LICENSE)。
