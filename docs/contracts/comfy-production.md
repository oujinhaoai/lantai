# 固定工作集 ComfyUI 生产回收（本机显式入口）

`lantai runner comfy` 将已有固定工作集、依赖预检和入藏客户端串在一起。
不改 ComfyUI 的执行协议，不要求运行在 Lantai 核心内；默认不启动任何服务、
不扫描任务、不访问远程 GPU、不下载模型。仅支持操作人员选定的本机
ComfyUI **v0.42.5** 隔离 loopback HTTP 服务。操作人员必须确保此服务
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

## 开发验证

```sh
go test ./tests/integration -run '^TestComfyProductionReconcileAndArchive$' -count=1
LANTAI_COMFY_PYTHON=/path/to/comfy-python \
LANTAI_COMFY_SOURCE=/path/to/isolated-comfy-source \
go test ./tests/integration -run '^TestComfyProductionReconcileAndArchive$' -count=1
```

默认合成服务模拟接受后响应丢失、丢失 history 且产物存在仍未决、队列已见后重启、
固定模型清单绑定及单独真实 Lantai 提交响应丢失；显式环境变量启动实际独立 CPU
ComfyUI stock 节点，检查源旧版、逐像素缩放、原入藏和重复归档，关闭测试进程。
可额外指定 `LANTAI_RUNNER_BINARY` 为当前候选实际构建的 lantai，以子进程执行 CLI。
不把模拟模型文件视作真实模型/GPU 证据。
