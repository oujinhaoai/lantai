# 整馆备份管理与互斥备份

本页适用于新增整馆备份管理的开发版本。**已发布 rc.4 不具备这里的在线备份；已有 rc.5 在线命令也不等于具备本页新增的管理页面与每日计划。** 部署/升级仍需单独协调。部署时一次性挂载外部目录，此后管理员通过网页或同一 core 内的命令触发；备份与验证期间所有业务读写暂停。

## 部署时配置一次

1. 选用能独立于实例保存的持久备份卷。推荐把独立磁盘的原生文件系统直接挂到宿主机，再把其中的专用私有目录 bind 给 core。避开数据、密钥和安装根，以及容器层、临时盘与别名路径。以 core 实际账户和挂载视图为准，要求私有权限、单链接文件、文件与目录 fsync、同目录原子无覆盖重命名。只会写普通文件或在目标存在时能拒绝覆盖都不够。
2. 为这块备份位置选择一个稳定的非秘密标识，例如 `library-backup-volume-v1`，将它加换行写入目录下 `.lantai-backup-root` 普通文件（服务账户持有、0600、单一硬链接）。标记是防错配置，不是密码或设备身份证明，不能在缺盘后的空挂载点自动重建。
3. 在现有部署环境中设置 `LANTAI_BACKUP_DIR` 为上述宿主机目录，`LANTAI_BACKUP_ROOT_ID` 为该标识，部署时同时加载 `deploy/compose.yaml` 和 `deploy/compose.backup.yaml`（如已有 web overlay，继续保留）。bind 使用 `create_host_path:false`，不会自动创建缺失的宿主机目录。

```sh
# 使用经审查且含该功能的镜像，在部署/升级阶段执行一次。
docker compose -f deploy/compose.yaml -f deploy/compose.backup.yaml up -d
```

core 启动和空闲刷新只检查目录、身份、权限和最低剩余空间。可选备份配置异常不会阻止 core 正常业务启动。控制日志损坏时停用备份并保留现场。若 Compose 找不到 bind 源目录，容器可能根本无法创建，先确认挂载来源，不在缺盘位置重建标记。

GUI 只接受一个 Compose 文件时，将 `compose.backup.yaml` 的两项 environment 和一个 bind **一次性合入原 core**，保留原数据/密钥卷、网络、UID 和只读根；不要为每次备份创建或切换维护服务：

```yaml
services:
  core:
    environment:
      LANTAI_BACKUP_ROOT: /var/lib/lantai-backup
      LANTAI_BACKUP_ROOT_ID: ${LANTAI_BACKUP_ROOT_ID:?set the provisioned backup volume identity}
    volumes:
      - type: bind
        source: ${LANTAI_BACKUP_DIR:?set an existing private directory on the backup filesystem}
        target: /var/lib/lantai-backup
        bind:
          create_host_path: false
```

只在原私有环境文件增加 `LANTAI_BACKUP_DIR` 和 `LANTAI_BACKUP_ROOT_ID`。示例片段用于增量合并，不能替换整个原配置。首次加入挂载需要在经批准的升级或部署窗口重建 core。之后正常备份使用管理页，不再改 YAML，也不手工停启 core。只读根容器还必须给 `/tmp` 提供可写 tmpfs。模板明确设置 `mode=1777`，让 UID 65532 在容器重启后也能建立私有 `0700` 控制目录和 `0600` socket。

在 Linux 和 macOS 上，备份根及任务目录必须由服务账户持有且权限为 `0700`。core 不会代替管理员纠正共享可写目录。备份根与数据根、运行密钥根互不包含，不能把运行 `master.key` 移到其中。新完整恢复包自身包含敏感恢复材料，整个备份目录都必须私有。

原生部署在 core 的服务环境设置 `LANTAI_BACKUP_ROOT=<备份目录绝对规范路径>` 和 `LANTAI_BACKUP_ROOT_ID=<标记内容>`。管理 HTTP API 不依赖本机 socket；Linux/macOS 另支持私有本机控制 socket。Windows 的管理备份须以相应平台验证为准。

### Linux 独立挂载示例

在宿主机核实 `findmnt -T "$BACKUP_MOUNT"` 的设备、挂载点和文件系统，确认故障时可脱离原数据卷取回文件。可选独立的 ext4 或 XFS 卷，仍需通过实际发布与恢复验证。FUSE、共享目录及转换层不能依据名称或一次小文件检查承诺可发布。若当前路径缺少所需语义，改用直接暴露这些语义的独立挂载。`storage.allow_fuse` 不改变完整包的发布要求。

以下仅用于**已核对的挂载点下全新目录**，由有权配置属主的部署人员执行。`BACKUP_MOUNT` 是该挂载点的绝对路径，`LANTAI_BACKUP_ROOT_ID` 由管理员为新位置单独指定。示例使用模板默认的宿主 UID/GID 映射，启用用户命名空间时按真实映射调整。已有目录只核对，不覆盖标记或递归改权限。

```sh
(
  set -euC
  umask 077
  : "${BACKUP_MOUNT:?}" "${LANTAI_BACKUP_ROOT_ID:?}"
  mountpoint -q -- "$BACKUP_MOUNT"
  root="$BACKUP_MOUNT/lantai-backup"
  mkdir -m 0700 -- "$root"
  printf '%s\n' "$LANTAI_BACKUP_ROOT_ID" > "$root/.lantai-backup-root"
  chown 65532:65532 "$root/.lantai-backup-root" "$root"
)
```

将 `LANTAI_BACKUP_DIR` 设为上述 `lantai-backup` 目录的绝对路径，容器内仍为 `/var/lib/lantai-backup`。沿用原项目、数据卷、密钥卷、网关和原有 overlay，在获准窗口、没有活动任务时重建 core，避免运行中换挂载。保留旧卷、标记、失败任务及全部证据。新空卷只接收新任务，不能用它补造原任务的捕获点。需要续传或下载旧包时，必须恢复原绑定和内容。

### 发布检查与故障处理

“基础检查通过”只说明只读检查通过。管理页、远程 API/CLI、本机 `backup-online` 与每日计划共用一个入口。新任务在写任务日志、暂停业务和生成快照前，在将实际使用的私有任务目录里测试空目标发布和已占目标拒绝覆盖。启用或更新启用中的计划先在同卷私有临时目录检查，到期仍逐次检查真实目录。停用和已接受请求的幂等重放不写探针。

- 若提示不支持原子无覆盖发布，当前路径拒绝新任务。核查挂载来源，改用上面的独立卷。不要手工改名临时包或放宽覆盖限制。
- 权限、空间或配额、文件身份异常、清理失败和其他 I/O 错误分别报告。保留现场，按[管理 API](../api/backup-management.md)的“发布检查”一节排查。上次失败可能保留在页面，刷新不会重试写入。修复后重新确认发起备份，或对已有任务选择“续传此任务”。
- 新任务被拒时不产生失败任务，也不会暂停业务。已有任务在准入失败时原样保留。已安装最终包的同点续传走重新核验与刷盘，仍需发布的任务必须通过检查。只读诊断见[恢复包规则](recovery-package.md#已完成快照但完整包未发布诊断和同点续传)。

## 管理员日常操作

以自己的交互式人类管理员身份登录，并在登录时明确选择管理权限。会话须同时具备系统管理员角色与 `admin` scope；普通浏览会话、普通成员和 Agent 无权读取整馆备份状态或触发整馆备份。打开“备份管理”后：

1. 查看目录可用性、当前阶段、上次成功、历史任务与失败原因。
2. 点击“立即备份”，核对服务器生成的整馆停读写说明与目标，再输入当前 TOTP 完成敏感操作确认。
3. `draining` 等待已有请求和后台写入退出，`backing_up` 进行复制与验证，`complete` 才表示成功。没有可依据的百分比时不显示伪造进度。
4. 取消按钮只发出停止请求；`cancelling` 仍处于维护状态，直到实际工作退出。该按钮继续校验当前管理员、会话、Origin 和 CSRF，但不需要在冻结期间重新写入人类确认记录。
5. 对 `failed`、`cancelled`、`interrupted` 任务，先修复原因，再用“续传”及新的敏感操作确认恢复原任务。记录保留原捕获身份，不能用另一份副本替换。
6. 网关超时先查原任务与历史。发布失败时保留原快照和临时包。已发布的包下载中断时只需重试同一包。网页“核对本地下载”仅比较大小，落盘后仍须核验摘要与完整包。操作见[完整包下载与新目标恢复](#完整包下载与新目标恢复)。

备份期间普通业务请求返回维护响应；已登录管理员仍能刷新备份页、查看状态和取消。普通登录、签发/续期业务会话、创建/验证人类挑战及修改计划遵守维护屏障。

若普通会话在复制过程中到期，选择登录页的“备份维护身份验证”，重新输入管理员账户、口令和验证器动态码。它提供最多十分钟、仅绑定当前备份与尝试次数的独立身份，页面只显示备份状态和取消，不开放业务导航、开始、续传或计划修改。刷新会重新核验该身份；到期可再次验证，结束或重启即失效。退出后必须正常登录才能使用业务。它不延长旧会话，继续严格核对管理员资格、动态码防重放、限速、Origin 和独立 CSRF，且不写正在备份的身份数据库。

身份安全账本位于 `backups/control-auth/state.json`，与任务控制日志分开，保存限速和防重放高水位，不保存口令、动态码、种子或原始令牌。错误或被替换时拒绝新身份签发，保留原文件并诊断，不能删除来恢复登录；已有有效身份仍按实时权限验证。完整协议见[管理 API](../api/backup-management.md)。

### 每日自动计划

管理页可启用/停用每日计划、选择 IANA 时区（例如 `Asia/Shanghai`）、当地时间、排空及全任务超时。保存也需要敏感操作确认，修订号用于拒绝覆盖他人刚修改的计划；页面显示下一次运行的实际时间。计划和任务记录保存在实例数据根内，重启后保留；调度器不保存管理员令牌，不用个人会话续期，也不依赖 Docker 命令。每次自动接受前复核批准者仍是活跃的人类系统管理员；其会话到期不影响计划，主体停用或系统管理员角色撤销会停用计划，须由有效管理员重新确认启用。

- 每 10 秒检查到期计划；正常运行时允许 90 秒调度延迟。
- 同一时区的同一本地日期最多自动运行一次，手动与计划共享一个协调器，不排队并发备份。到期正忙记录 `skipped_busy`。
- 重启后已过期的待运行槽，或进程暂停超过 90 秒，记录 `missed`，随后计算未来时间，不堆积补跑；长时间离线只记录最后待运行槽。
- 夏令时回拨的重复时间取第一次真实时刻；春季跳过的不存在时间记 `dst_missing`，当天不补跑。
- 目录不可用记录 `unavailable`。手动运行仍可在目录恢复后发起；历史成功不会掩盖当前目录故障。
- 开始/续传使用持久幂等回执。请求结果不确定时，用同一操作重试并刷新历史，不另造键重复提交。计划改动不清除当天防重记录。

管理元数据与业务库分离；状态、取消仅访问控制日志和当前身份，只读身份验证不产生审计/续期写入。控制日志以私有原子写方式落盘，执行中断后变为 `interrupted`，始终先取实例锁再恢复。详见[管理 API](../api/backup-management.md)。

## 可选：本机命令

网页是正常日常入口。已有运维终端也可以使用相同 core 协调服务：

```sh
# 使用相同 Compose 文件集合/项目名；不修改 YAML，不停 core。
docker compose -f deploy/compose.yaml -f deploy/compose.backup.yaml exec -T core \
  lantai backup-online -home /var/lib/lantai

# 原生部署：以 core 相同操作系统用户运行
lantai backup-online -home /path/to/data
```

命令先输出持久任务 ID，默认等待并输出终态；完整文件位于 `<root>/<job_id>/recovery.lantai`。`complete` 才表示副本校验、完成标记和水位确认都成功；备份路径为配置 root 下的在线任务 ID。它不会在终端输出密钥。`-wait=false` 可在任务被接收后退出，任务仍由 core 执行。

```sh
lantai backup-online -home /path/to/data -status ONLINE_JOB_ID
lantai backup-online -home /path/to/data -cancel ONLINE_JOB_ID
lantai backup-online -home /path/to/data -resume ONLINE_JOB_ID
# 示例：排空最多 5 分钟，整个任务最多 4 小时
lantai backup-online -home /path/to/data -drain-seconds 300 -timeout-seconds 14400
```

容器中查询、取消、续传也使用相同 `exec -T core lantai ...`。并发第二次备份直接冲突，不会悄悄排队。复制和验证可能很久，期间新读取、下载、上传和其他业务请求均得到维护响应；现有长请求先自然排空。取消必须等实际工作停止，`cancelling` 不是已经恢复。CLI 断连不会取消任务。

## 失败与重启

检查任务终态和错误简码。目标不可写、身份不符、空间不足、超时、复制/完整性失败都不会报告成功。修复原因后，使用相同在线任务 ID 续传；不要删除源 pin、伪造 `COMPLETE`、改名拼接不同捕获点。取消也保留源 pin 和不完整文件，供续传/诊断。要彻底放弃旧备份并释放 pin，仍需另行停机运行离线 `backup -cancel <backup_id>`，这不是正常备份的必需步骤。

core 重启后，旧执行中任务变为 `interrupted`。控制日志原子写入留下的、名称/类型/权限均符合协议的临时文件，会移至数据根 `backups/online-interrupted/` 保留；即使里面是完整 JSON，也不会提升为正式任务。正式日志仍严格验证，未知或不安全条目不会被忽略。实例照常完成启动检查；不会自动继续备份，也不会从旧内存标记恢复“完成”。显式续传重新排空并取得维护锁。已有完整副本会重验后确认，已发布 `copying` 的副本继续同一个冻结点。续传以源实例的绑定记录为准：重置日志已经记录旧目录改名时，即使新目录或 manifest 尚未重建，也会先核验被保留的捕获身份，再继续同一任务。已发布的冻结点丢失、无源记录或身份/目标不一致仍拒绝，不能静默改成新捕获；若确认旧目标不可恢复，应另建新任务并保留旧记录。

续传不会仅凭目标档案能通过独立校验就确认成功。它还必须匹配源记录的 backup_id、实例、恢复 epoch、密钥 ID、捕获时间、数据库矩阵、水位和全部文件/CAS 清单；已经完成的源记录同时核对完成时间。目标被替换、混入另一任务或另一实例副本时拒绝，保留源记录与目标证据，任务 backup_id 不改绑。找回原副本后可再次显式续传。

可独立验证成品：

```sh
lantai backup-verify -backup /path/to/backups/ONLINE_JOB_ID
```

正常业务不会读取备份目录；保管方可将已经完成的目录复制到异地，并在最终介质上再校验。旧 v1 数据目录需要的旧主密钥必须独立安全保存；本分支的新 `recovery.lantai` 已包含敏感恢复材料，不需要额外密钥或恢复口令。恢复仍按[共同备份与空目录恢复](contracts/backup-restore.md)执行。

本机测试不代表 NAS 验收。挂载来源、UID/GID、NAS 的 fsync/断电行为、磁盘满/热拔盘及真实数据恢复须在批准的目标环境演练；本任务没有操作 NAS 或当前部署。

增量重启对账仅在带实验标签的合成测试中验证。手动入口还需显式开关，只操作新建的测试目录。源码说明见 `docs/design/incremental-backup-evaluation.md`。本页的管理 API、网页、命令和计划仍只走原完整备份。

整馆恢复与原卷重启不同：控制日志目录 `backups/` 不属于备份成品，空目录恢复不会复活原任务历史或自动计划。恢复完成并建立新管理员后，重新配置备份根并明确启用所需计划，避免旧自动授权随恢复复活。

活动备份期间，目录可用性显示本次准入检查的结果与 `checked_at`，`check_deferred=true` 表示延后重新探测。状态查询和取消不再次访问外部盘，避免坏挂载阻塞管理通道。任务结束后刷新恢复只读检查。

## 完整包下载与新目标恢复

本分支的新任务在私有任务目录生成 `recovery.lantai`，完整封包与回读验证仍处于同一维护窗口；失败不会报告完整成功。管理页显示整包大小与 SHA256，下载需新的 `identity.backup_export` 人类确认。短期授权绑定当前会话、任务和精确摘要，支持浏览器原生下载、Range 与 If-Range；凭据不进入 URL，维护控制身份不能下载。旧历史任务没有 package 字段时，仅是旧数据快照，界面不得称其为完整恢复包。

网页用户在原任务的历史记录中下载已批准的包。若浏览器中断，在有效期内可再次下载同一包，过期后重新验证。网页无法判断浏览器是否保存完毕，也无法保证原生下载能按断点继续。

本人管理员也可用远程 CLI 续办下载。先将 `package` 设为要保存的完整包文件路径。下例中的批准文件只含原 `grant_id` 和 `package_sha256`，沿用本人会话、原任务、批准和幂等键。私有 CA 另加 `--ca-file`。输出目录须私有，避免符号链接。

```sh
lantai backups show --server "$ORIGIN" --session-file "$SESSION" --id "$JOB" --output "$package"
lantai backups download --server "$ORIGIN" --session-file "$SESSION" --id "$JOB" \
  --input "$APPROVAL" --idempotency-key "$SAVED_KEY" --output "$package"
```

下载未完成时保留分片和状态文件，按原命令重试。若服务未声明支持安全断点或响应不匹配，CLI 会拒绝追加。核对同一包后选用新的空目标从头下载。无需再次发起整馆备份。

将完整包保存在另一设备的私有持久存储，令 `package` 指向实际保存的文件。在该设备上核对下列字节数、整包 SHA-256 与本次任务的 `package.size`、`package.sha256`，再用匹配版本验证。macOS 可用 `shasum -a 256`。不一致时保留两端证据，停止恢复。

```sh
wc -c < "$package"
sha256sum "$package"
lantai backup-verify -backup "$package"
```

验证独立恢复时断开源实例和原备份卷，仅提供这份文件，使用隔离、空白的新目标。分别记录包校验、恢复后的合成原件摘要和演练就绪结果。演练通过不解除正式恢复门闩。

将文件上传新目标的 `/setup/`，使用该新设备的安装认领能力进入恢复流程；不需要旧设备在线、单独 master.key 或另设恢复口令。core执行包与数据库校验、旧身份失效、新主密钥及索引重建，用户只完成新管理员设置与恢复点确认。自动检查和未知的捕获后事项分别展示；未知事项不伪报已对账。恢复控制协议见部署包中的 `recovery-control-api.md`，源码对应 `api/recovery-control.md`。

完整包本身是敏感的恢复能力。持包者能读取数据和恢复材料，不能把同包加密声称为抵御持包者读取。请将下载文件放在仅授权用户可读的存储中；源端取消下载权限不能撤回已经下载的副本。
