# 固定版本比较与有界本地产物

`lantai asset derive` 和 MCP `asset_derive` 共用客户端与纯数据变换库。它们只处理调用方明确选择的固定版本和本地目录，不改原件、不提交新版本、不执行原生工程或第三方插件。实际实现为 [客户端编排](../../internal/client/derivations.go) 与 [受限图片/OBJ库](../../internal/assettools/media.go)及[媒体评审库](../../internal/assettools/media_review.go)。

```sh
lantai asset derive --input derive.json --directory verified-files --artifact preview.png --output receipt.json --server https://library.example --session-file session.json
```

MCP 参数为 workspace 内的 `input_file`、`directory`、`artifact_file`、`output_file`。完整产物和回执私有保存，工具输出摘要；`batch_report_page` 可分页读取回执输入证明、比较差异与OBJ数字结构。每次派生都重新读取核心固定清单、当前用途和read-grant，并实际核对下载字节；已存在本地缓存不能绕过撤权。发布产物前再复验当前用途授权。失败不自动更换purpose，未知/部分状态不等于通过。

## 私有输入

所有输入为 `schema: "lantai.asset-derivation-input/v1"`，字段由共用Go结构定义。按action只接受适用字段，不接受URL、宿主数据根或latest别名。

| action | 必需选择 | 用途 | 产物 |
|---|---|---|---|
| `compare` | `before`、`after` 的asset_id/version_id | `archive_review` | 文件增/删/改/不变与相关manifest字段JSON |
| `thumbnail` / `proxy` | `source:{asset_id,version_id,path}` | `archive_review` | PNG |
| `obj_structure` | 同上 | `archive_review` | 有界OBJ顶点/边/面JSON |
| `obj_wireframe` | 同上 | `archive_review` | 无外部资源的固定投影SVG |
| `glb_structure` / `glb_wireframe` | 同上 | `archive_review` | 受限内嵌 GLB 网格 JSON / SVG |
| `wav_waveform` | `source:{asset_id,version_id,path}`；可选 `sample_index` | `archive_review` | PCM16/24 峰值概览 JSON，可附单个样本帧的数值核读；不接受 `edge` |
| `image_compare` | 同一资产的两个不同固定 `before` / `after` 与 `compare_path` | `archive_review` | 左基线、右当前的并排 PNG，仅两个明确同路径文件 |
| `workset_tar` | 原 `workset: WorksetInput` | `raw_export` | PAX TAR |

图像/线框的 `edge` 可为320、512、1024或2048；thumbnail 默认320，image_compare 默认512，其余图像/线框默认1024，不放大输入图像。PNG/JPEG/WebP通过实际头与解码验证；每图最多16MiB、16,777,216像素、任一边16,384。拒绝APNG和动画WebP、损坏或超预算输入。PNG输出保留解码像素的透明度，使用明确记录的最近邻采样，不应用EXIF方向、不提供通用转码或AI图像处理。

```json
{
  "schema":"lantai.asset-derivation-input/v1",
  "action":"thumbnail",
  "purpose":"archive_review",
  "source":{"asset_id":"01J00000000000000000000001","version_id":"01J00000000000000000000002","path":"image.webp"},
  "edge":320
}
```

以上ID/域名均为合成示例。OBJ最多2MiB、100,000行、20,000顶点、30,000面、60,000唯一边，每面3–64个已有顶点，坐标有限且绝对值不超过1e9。负索引按当前顶点数量解析，曲线/曲面/线元素明确拒绝。mtllib仅记录有限文本及是否截断，绝不抓取外部材料或纹理；线框SVG不包含这些外部路径。

## 媒体评审首切片

- WAV：仅 **32 MiB**（包括头和附加块，与现行视频预览上限相同）、**600 秒**以内的 RIFF/WAVE 小端整数 PCM16/24，8–192 kHz、单/双声道。支持传统 PCM 及 `WAVE_FORMAT_EXTENSIBLE` 的 PCM 子格式（有效位数等于 16/24 位容器；声道掩码为未指定、单声道 FC 或双声道 FL/FR）。`fmt ` 必须在唯一的 `data` 块之前；校验容器长度、最多 1024 块、奇数块填充、字节率、整帧对齐。附加块计入摘要/预算，但不解释 BWF 时间参考、cue、标签或外部路径。拒绝 RF64、压缩/浮点、24-in-32、多于双声道、损坏或超限文件。
- GLB：仅 8 MiB 内 glTF 2.0、内嵌单 BIN 和一网格一三角 primitive；位置为有限 float32 三维坐标、可选 uint8/16/32 索引，最多 20,000 顶点、30,000 面、60,000 边。拒绝外部 buffer、压缩/必需扩展、sparse、越界和未支持布局。只显示原始网格坐标，不渲染场景变换、材质、外部纹理、动画、蒙皮或脚本。
- 两版图像：同一资产的不同精确版本均含同一路径静态 PNG/JPEG/WebP，每图独立核验 16 MiB/像素预算与 SHA，工作目录内分别放入 before/after，相同授权用途。默认边长512（另允许既有 edge 值），左基线、右当前，PNG 只是有界并排视觉参考，不提供配准、像素差分评分或自动审定。

网页素材详情在所选文件旁显式显示 WAV、GLB 和 MP4/WebM 工具；“生成三帧预览”从完整核验的 32 MiB 内视频本机解码，在 10%、50%、90% 定点取三张不放大至超过320px的帧（至多600秒、4096×4096/16Mi 像素、20秒本地采样）；这不是编码 I 帧识别或通用转码，不支持客户端解码时明确失败。版本与素材管理先“比较冻结清单”，再选共同图片并排查看。图片结果缩至 512px；各项都按 archive_review 逐文件取得新鲜授权，核对完整 SHA 后处理，展示前再次取得同用途授权，并在原授权/复验最短到期、关闭或切换版本移除结果；不自动提交、下载导出、发布或改变原件。浏览器不声称能收回已获得字节。主应用 CSP 仅新增同源及本机 Blob 媒体加载，不允许外部源或脚本。

视频三帧需要浏览器真实解码，本轮未增加 CLI 通用视频解码器或 FFmpeg、服务端代理缓存和生产 GPU/DCC 渲染。Go CLI/MCP 的 WAV、GLB、图像并排共享本地受限库与原派生回执，操作前后均复验当前授权。真实素材、大模型/复杂场景、目标部署另验。

### WAV 概览与样本时间

`wav_waveform` 沿用 JSON 字段 `sample_rate`、`channels`、`frames`（每声道样本数）和 `bins`，新增 `bits_per_sample`。`bins[i]` 为 `[min,max]`，使用原始有符号整数、合并所有声道；第 i 个区间为 `[floor(i*frames/N), floor((i+1)*frames/N))`，`N=min(frames,256)`。峰值先后次序、所在样本索引及声道不从区间恢复，显示也不是剪辑或采样点选工具。

可在派生输入加 `"sample_index":24017`，或在网页生成概览前输入“样本索引”。索引是从 **0** 开始的样本帧序号，须小于 `frames`；不重采样、不四舍五入到视频帧。结果另给 `selected_sample:{"index":24017,"values":[8388607,-8388608]}`（示例为合成测试信号，数值按文件声道顺序），采样时刻相对文件音频起点为 `index/sample_rate` 秒。48 kHz 合成夹具在相同零起点下为 24 fps 第 12 个零基帧边界后 17 个音频样本帧；这不是时间码、音视频同步或编辑精度声明。回执 `parameters` 同时记录位深、概览区间数量及可选样本核读；MCP 返回有界摘要，完整 `bins` 留在私有产物。

48 kHz/24-bit 立体声 80 秒合成 stem 为 23,040,068 字节，纳入该预算。CLI/MCP 下载到原工作副本，解析/复核 SHA 使用同一字节流（48 KiB 解析块，无整份 WAV 内存缓冲）；网页在冻结大小的有界缓冲内读取，由 WebCrypto 核对完整 SHA，不是流式浏览器解码。即使只选一个样本，也核对完整文件及当前 `archive_review`，不使用未校验的 HTTP Range。超过预算时只拒绝，不扩大用途、不自动截取：可在既有权限下另外制作较短的 WAV，作为独立固定引用显式选择，并单独保存它与原版本、原区间及处理方法的来源关系；短样本的起点不替代原 stem 起点。

## 比较与归档

比较两个固定版本时，全部所选文件合计最多256个/64MiB。先核对预算再读取本地已有文件或取得传输授权，实际下载/逐文件核验两侧。文件路径相同但SHA、大小或role变化都记为changed；相关asset_type/version_note/uses/rights/metadata/producer按完整规范JSON比较，键顺序不制造变化。JSON产物保留固定值，MCP字段页只返回变化、大小及hash；完整值可从相应固定版本的 `resource_read_chunk` 获取。

工作集导出同样限制256文件/64MiB源字节，沿用原工作集目录冲突、固定入口/依赖、SHA与当前raw_export检查。只归档明确计划的路径，不枚举额外本地文件。TAR采用PAX保留Unicode和长相对路径；普通文件mode0600、uid/gid/mtime固定，无绝对目录、链接或宿主路径。对实际写入归档流重新计算SHA，变更、取消、损坏输入均不发布新产物。总产物预算65MiB；普通JSON恢复状态仍保持原8MiB限制。

工作副本根和产物父目录被钉住。产物必须在源/工作目录、输入和回执之外；已有不同产物、符号链接、目录替换或路径冲突均拒绝，不覆盖。相同产物可按相同输入重试，但仍取得新鲜远端授权。取消/失败保留既有完整文件和原下载partial，以原选择显式续办。

## 回执与MCP读取

`lantai.asset-derivation-receipt/v1` 记录工具 `lantai.bounded-asset-tools/v1`、action、purpose、参数、每份输入的实例/固定ID/manifest_digest、实际文件集合的规范摘要及数量/大小，以及产物实际SHA/大小/格式。PNG/OBJ/TAR只是本机派生产物；原生续做、人类见证与删源授权始终为false。`current_remote_verified:true` 仅描述此次实际检查，不是持续权限、核心审定或发布事实。

`batch_report_page` 的section：

- 回执默认rows：每份固定版本输入的证明元数据。
- 比较JSON默认rows：有界文件差异；fields：字段变化和前后摘要，不回显完整extra/备注。
- OBJ结构JSON默认rows：计数；vertices/edges：完整数字结构分段。

后续页带原 `expected_sha256` 与 `next_offset`，本地文件变化时必须替换旧页。每页最多20项并按实际模型结果预算缩小；历史页固定 `current_remote_verified:false`。二进制文件字节和传输URL不进入MCP上下文。
