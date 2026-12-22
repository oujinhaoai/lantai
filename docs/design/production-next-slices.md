# 内容生产后续切片设计

目的为正常创作、版本化素材与明确可追踪批准；各步骤仅在用户授权和既有 project/rights 内。本文不建立新的执行或审批真源，也不授权启动生产节点或下载模型。T02/T05/T06/T07 的现有 API、文档契约、HumanGrant、租约和所有者是实现基线。

## 跨机 ComfyUI 固定生产

当前已实施的本机首切片：原 `runner comfy` attempt 增加已授权登记、可选 boot 观察、持续未知与只读 `runner comfy-status`，仅本机合成 v0.47.0；无跨机实际执行或 GPU 验收。实现规格见[ComfyUI 生产回收](../contracts/comfy-production.md)。另有[跨机制作交接对账](../contracts/comfy-production.md#跨机制作交接对账)，限已有制作记录、显式传递与本机合成核对。下列实际跨机执行及后续目标仍为设计。

- 操作者选择单项目、明确制作 Task/Revision、固定输入工作集和 workflow digest、具体模型版本或管理员审阅的本机模型条目标识与摘要、分类根、输出要求/来源和预算。节点状态来自现行 T01/T06 设备/执行观察，不把 active 等于可运行；node/workspace binding 由原设备协议持有，服务器记录可追踪的固定标识而非本机绝对路径。
- 本机执行前先沿现有授权拉取固定 workset，解析依赖候选，再用 `asset workset audit` 核对所需实际文件；未解决节点/模型或权利不能猜测，模型不自动下载、无任意工具/网络触发。执行严格选定的正常生成任务，实际能力和设备批准走原 owner；Run/Attempt/fence、输入版本、计划批准和输出回收以既有流程为准。
- 生产记录须分别固定可继续编辑的 UI workflow、可精确提交的 API graph、独立 prompt（各自版本与摘要），不可覆盖的 `run_id` 绑定这些输入、实际软件/模型/编码器版本、配置与输入/输出字节摘要。共享权重由已验证模型 inventory（名称、版本、大小、SHA-256 与验证日期）引用；不随每个项目复制，也不以运行时文件名替代已核验版本。模型 inventory 的变更需重新核对，保留原运行引用。
- 不重新采样的 upscale、remux、re-encode 同样建立独立 run_id、明确 `mode`、`source_run`、`post_processing`，同时记录上游原始输出与本次派生/交付件的字节 SHA-256；不可覆盖原始版本。MP4 容器字节 SHA 用于完整性，不代表精确复现；解码帧摘要（例如 `framemd5_sha256`，记录工具版本、解码/帧序与方法）用于另行复现验证。容器 metadata/编码差别与实际画面一致性分开，音轨、帧、时长和编码均纳入技术判定。
- `generated` 只表示产生候选；`verified`/`rejected` 分别表示已做明确技术质量判定，不能代替 Lantai 的业务人审、固定版本入藏、权利及发布；未支持字段或未核验模型、原始与派生摘要缺失仍不提升为可复用基准。
- 保存明确 render attempt、workflow/model 版本、输入摘要、候选结果摘要和来源及技术 QC；响应丢失/重启等未决按原 attempt 对账 queue/history/匹配产物，未证明未执行不重派。归档回执幂等不冒充渲染幂等；人工质检/审定和最终发布独立，保留人审拒绝/返工路径。
- 先 Mini 仅合成图/模型描述的协议与缺失/冲突/续传矩阵；再单独授权隔离的真实 ComfyUI 节点/GPU，验证真实固定工作集、版本与回收、终止和未决。真实设备、GPU 证据、视频/音轨/复现、性能、跨机权限和网络归档不能由模拟或既有 CPU PNG 冒烟测试推导。

## 多模态检索

- 候选索引单项目绑定 `(asset_id, version_id, file_sha256, modality, encoder_id/version, input purpose, projection_revision)`；只用已明确授权且当前允许处理、无 NoAI 限制的固定资源；不传输真实内容至外部 provider，不自行下载大型模型。模型/编码器是可替换的隔离 adapter，结果是候选分数及来源、覆盖/截断/模型版本，不等于权利或审定。
- 搜索前按项目和授权范围访问安全投影，返回前按原权限、当前权利、资产删除/撤销、固定版本复核；索引失效/丢失时显式不完整。删除/收紧/模型更换触发失效或重建；原所有者台账、事件、删除和审计仍为真源。禁止跨项目向量相似泄露、缓存兜底绕权、未选择原件读取。
- 第一阶段使用合成媒体与确定性可替换的本地描述/向量接口验证版本、失败、变更撤销与隐私过滤；不称为真实模型语义质量。第二阶段独立获准的本地模型/真实合成样本测试文字→图、图→图、音视频是各自验收，记录召回和截断、延时、资源用量；评估失败回滚旧投影，不对生产数据或外部服务默认启用。

## 短剧项目内容契约

沿既有项目、doc/config、图片、音视频资源与版本化著录：先以选定项目的配置/剧本文档绑定 series/episode/scene/shot 的稳定业务 ID、顺序及 revisions；所有剧本、故事板、角色/场景参考、配音、画面、剪辑时间线、字幕/最终成片各为明确固定版本关系及来源；逐镜头挂接独立 prompt、UI/API workflow、不可变生成 run_id、原始输出和后处理 run ID，沿上节分别保留技术 QA 与人审/入藏，不用成片容器摘要代替解码帧复现证据。权利（人物、声音、素材授权）、使用目的及证据独立；创作建议不能作为事实/授权，脚本与演员/音色/视觉素材实际权利由人确认。既有工作集定义依赖与入口，不跨项目猜测路径。Task/Flow 仍由 T05 控制制作、技术质检、共同复核、返工和真人批准，最终输出/版本/交付/发布原 owner 复核。

先合成一集两镜头的小项目：脚本、固定输入、画面/音频样例、手工创建任务、并行质检合流、返工与人工接受；断点恢复后原镜头/角色/权利/来源不漂移、工作集实际缺失拒绝、两个版本比较、独立完整包恢复经真实入口。不新增自动生成或批量发布；真正 H3/ComfyUI 生成、跨机编辑、音画连贯性、真实短剧项目与大规模生产需逐阶段确认，不能把设计或合成样本当成已验收业务。

### 首个可审查样例：一镜头、三份试音、一个明确选择

下列项目配置约定已用于[合成 CLI 样例](#在隔离实例运行试音样例)，不新增核心类型、HTTP 接口或状态机。固定引用统一使用 `(asset_id, version_id, path, sha256)`；有必要时记录 `instance_id` 和 `manifest_digest`。本地合成文件尚未提交时只记录路径、大小和摘要，不能伪造固定版本或将本机记录当成远端授权。

| 业务对象 | 复用的载体与最少信息 |
|---|---|
| 镜头 | 项目内 `config` / `doc` 文件，记录 stable `episode_id`、`shot_id`、顺序及本文档的固定版本；引用固定脚本和工作集。新顺序或参考选择另提交配置版本，不改旧镜头版本。 |
| 三份试听候选 | 三份独立合成 `audio`，例如三段无真人的测试信号。镜头配置列出三个候选的固定引用，另用 `selected_audition` 指定其中一个用于本次**测试**。未选项可供比较，不进入下游复用工作集，不因为有技术回执就成为角色音色或可复用输入。 |
| 合成配方 | `config` 固定版本，记录确切选择的试音、输入图/视轨的固定引用、实际命令所需参数及工具版本；若用 ComfyUI，分开钉住 UI/API 图、输入图及显式依赖。配置另用 `selected_recipe` 指定与试音匹配的确切配方，不从同名或最新版本补齐。 |
| 未审定影片候选 | `video` 固定候选版本，来源 `uses` 及制作记录绑定所用试音、配方与工作集；容器 SHA 与技术回执分别存证。若仅生成本地候选则不自动入藏。固定候选不等于已审定或已发布。 |

操作者只明确选定一份试音和一份匹配的配方作合成测试素材。重读时核对两者固定引用、字节、当前用途和权利，再生成工作集；试音不在候选列表、配方引用不是本次所选、依赖缺失、摘要不符、用途收紧或换了版本均拒绝，不静默替换，也不把未选项加入闭包。样本核读、编解码/时长 QC、工作集审计和恢复 readback 都是技术观察，不能成为创意验收、正式角色档案、自动发布或自动归档的依据。实际返工、审定与发布仍走原有 T05/T03；重新选择生成新配置版本并保留历史。

### 在隔离实例运行试音样例

使用本机 loopback 测试服务器、空合成项目和有入藏与读取权限的合成会话。先按
[开发说明](../development.md)构建 CLI。示例使用 Python 3 标准库调用该可执行文件，
参数中的私有目录均放在源码树外。若使用私有 HTTPS，在子命令前加 `--ca-file`。
下例中 `$WORK` 为已建好的私有目录，`seed`、`take-b` 必须尚不存在。

```sh
python3 scripts/shot-audition.py --lantai "$LANTAI" --server "$ORIGIN" \
  --session-file "$SESSION" --directory "$WORK/seed" create --project "$PROJECT_ID" --select B
python3 scripts/shot-audition.py --lantai "$LANTAI" --server "$ORIGIN" \
  --session-file "$SESSION" --directory "$WORK/take-b" open --selection "$WORK/seed/selection.json"
"$LANTAI" asset workset audit --input "$WORK/take-b/production-receipt.json" \
  --directory "$WORK/take-b/production"
go test -count=1 -run '^TestShotAuditionCLI$' ./tests/integration
```

`create` 明确写入七项合成素材。A/B/C 分别为 220/440/660 Hz 测试信号，另有图像、
脚本、配方和镜头配置。选择没有默认值。所有 ID 来自真实提交回执，`selection.json`
是本次核对依据，请保留原件及提交状态。样例使用固定占名，每个新建示例使用单独空项目。
`open` 先在 review 中重读镜头和配方，核对选择、项目、依赖、用途和字节，再用
`production` 用途获取并审计制作副本。制作工作集仅含所选试音、图像、脚本及匹配
配方。重读用同一份选择文件与新的输出目录。失败时保留现场，不自动修复或另选最新版。
本地 audit 只证明本次文件检查，当前权利须联机复验。样例不生成影片，不执行配置中的命令，
不审批、发布或推导真实声音权利。

### 两镜头合成镜头板

《纸船》样例用同一项目中的剧本、两幅底图、两段 PCM 测试音和两个独立制作 Flow。
第一镜头放船，第二镜头让纸船停在灯下。第二镜头首版的船偏离灯光，退回后只移动这只船。
[集成样例](../../tests/integration/shot_board_test.go)在临时空实例创建合成项目，调用真实入藏、
任务、官方 corecheck、两名独立检查者和 HumanGrant 审阅入口，用独立 CLI 进程反复打开镜头板。
在仓库根目录使用 Go、Python 3 和本机 loopback 即可复跑，测试结束后临时实例和工作副本一并清理。

```sh
go test -race -count=1 -v -run '^TestTwoShotBoardCLI$' ./tests/integration
```

| 时点 | shot-01 | shot-02 |
|---|---|---|
| 首次检查 | 第 1 版，技术 QA 通过，待人审 | 第 1 版，技术 QA 通过，待人审 |
| 合成审阅人分别给出决定 | 批准并暂停在发布前 | `return`，台账显示 `changes_requested` |
| 重交并重新质检 | 同一候选、审定记录及 Flow 修订 | 同一制作任务，新 attempt、第 2 版和新审阅目标，待人审 |
| 两个独立测试分支 | 保持批准，未发布 | 分别验证 `approve` 和终止流程的 `reject`，均未发布 |

**固定选择与来源。** [只读脚本](../../scripts/shot-board.py)只接收已准备好的本机合成项目。
私有选择文件包含 `project_id` 和 `board`，打开第 2 版时另须给出 `previous`。两者均为
`board.json` 的固定文件引用。每个引用完整记录 `instance_id`、`asset_id`、`version_id`、
`manifest_digest`、`path` 和 `sha256`。取值来自提交回执及对应文件，不能用最新版本补齐。

- 镜头板是一个 `config` 资产。文件记录 `series_id`、`episode_id`、`scene_id`、`revision`、
  `script` 和有序 `shots`。剧本 `script.json` 是同场次的 `doc`，按顺序列出 `shot_id`、`order` 和 `line`。
- 每镜记录 `shot_id`、`order`、`revision`、`flow_id`、`task_id`、`attempt_id`、`target_id`，
  以及 `plate`、`audio`、`recipe`、`candidate` 四个固定引用。镜头板的 `uses` 指向剧本、
  两份配方和两份候选。配方引用剧本、底图、测试音，固定模式 `synthetic_still`、用途
  `production` 和 160×90 尺寸。候选 `candidate.png` 引用这三项输入及配方，与 Flow 输入一致。
- 第 2 版镜头板及第二镜候选各自以原固定版本为基线。第一镜头全部字段、剧本及第二镜头的
  输入、配方、Flow 和制作任务保持不变。原候选必须有同一 Flow 的退回历史、质检证据和原审阅目标。
  跨镜头替用、旧板冒充当前轮次、缺失前版、错误摘要及依赖缺失均停止。

**重读已有样例。** 使用仅限 loopback 的测试会话，输出目录必须尚不存在。以下变量指向仓库外
的私有文件和目录，HTTPS 可另加 `--ca-file`。选择文件的构造见上述测试的 `open`。

```sh
python3 scripts/shot-board.py --lantai "$LANTAI" --server "$ORIGIN" \
  --session-file "$SESSION" --selection "$SELECTION" --directory "$WORK/readback"
"$LANTAI" asset workset audit --input "$WORK/readback/materials-receipt.json" \
  --directory "$WORK/readback/materials"
```

`configs` 和 `materials` 分别保留镜头板及带入口和依赖的制作工作集，每次拉取都审计实际字节。
修订版另用 `asset derive` 的 [image_compare](../contracts/asset-derivations.md#媒体评审首切片)
复验两版 `archive_review` 权利，生成左侧退回版、右侧新版的 `comparison.png` 和独立回执。
标准输出按镜头列出固定引用、`technical_qa` 和 `human_review`。技术结果来自当前 Flow
及冻结证据，人审来自同一项目的 `resync` 审阅目标与版本状态，最多取十页、每页一百项。
结果只代表本次分别读取的观察，写操作仍须由原领域复验。脚本不派发、不执行配方、不作决定或发布。
样例只验证合成静帧、测试音和重读，完整包恢复、真实短片、音画连贯性及跨机制作仍待独立验收。
