# 受控文稿 Runner（显式本机入口）

首个 T06.6 开发切片只接受维护者明确选定的、单席位、单个新 doc 产物的开放制作任务，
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
使用仓库内嵌桥接程序，无 shell、无 Lantai 凭据传给 Hermes、独立临时 profile，
禁用工具、记忆与背景审查；调用前检查工具表为空、一次迭代、一次 API 尝试且无自动恢复。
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
入口指纹由内嵌桥接代码、实际 run_agent.py、Python 可执行文件字节、模型和本机 endpoint
计算，可显式提供 plan.backend_digest 进行匹配；不是完整分发包或运行环境证明。
局部计划、状态与文稿应保存在仓库之外，不提交或分享。状态目录应为专用私有目录。

## 接受及恢复

- 原服务核对领取身份、任务输入与 fence；每 5 秒续租（在执行调用期间）。
- 发起模型调用前持久记录原请求键并占用一次预算；总墙钟、最多三次文稿调用、最多 1 MiB
  产物限制。当前预算是协调端观测，不承诺供应商精确 token 或成本计量。
- 仅在确认调用完成后从固定工作目录上传文稿，带 Task/Attempt/fence，候选文件由核心复验。
  按现有 TaskRun 封存，最后 task submit。服务端读取仍区分当前任务状态和历史提交回执。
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

```sh
go test ./tests/integration -run '^TestSelectedTextProductionRunner$' -count=1
# 实际 Hermes SDK + 本地合成 streaming 模型服务（不是真实推理）
LANTAI_HERMES_PYTHON=/path/to/hermes-python \
LANTAI_HERMES_SOURCE=/path/to/isolated-hermes-source \
go test ./tests/integration -run '^TestSelectedTextProductionRunner$' -count=1
```

默认测试使用合成 executor；显式设置上述两个变量才验证真实 Hermes SDK 协议和命令入口。
可额外指定 `LANTAI_RUNNER_BINARY` 为当前候选实际构建的 lantai，以子进程执行 CLI。
两类证据均不代替真实推理、目标部署或泛化的 M3 自动后端门禁。
