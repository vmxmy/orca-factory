# orca-factory driver

这是用于取代 LLM coordinator 的 Go 驱动器，包含调度器、单票执行器、合并通道、部署屏障、用量账本和处置 Agent；整体演进计划见地图 [ZII-826](https://linear.app/ziikoo/issue/ZII-826)。

调度器推进已验证的队首 PR：head 落后 main 时先对固定 head/main 的合并结果跑完整 gate，未落后时直接以 head CI 为准；GitHub 回读确认 squash 后按该 SHA 验证部署及 smoke，全部通过才写回 Done、放行下一 PR；连续且已就绪的自部署 PR 可按下文批规则先合并、再共享部署。合并通道自己保证合并结果基于最新 main，因此 main 的分支保护不得开启“合并前须与 main 同步”（`required_status_checks.strict`），否则落后的 PR 永远不会变成 `clean`。交接、合并 intent 和部署进度存在配置选定的票据主账本评论，重启按冻结身份恢复；缺验证证据或 CI 未明确成功继续等待，lane 2 未自动合并、命中 `AGENT_LANE2_MANUAL_GLOBS` 或 `AGENT_LANE3_GLOBS` 则转处置 Agent 复核或直接转人工并移出队列（详见下文）。合并结果 gate（含 `AGENT_INSTALL_CMD`）在 serve 进程内后台运行，巡检不等待它，照常派工与认领；gate 结束后的下一轮巡检再按结果 squash、转打回或等待。每仓库同一时间只有一个合并 gate 或 squash：队首换人时旧 gate 不取消，新队首等它退出，旧结果丢弃。结论只在内存：红结论在打回写入失败时重试仍判红、不重跑；serve 重启时正在跑的 gate 被杀掉并清理 worktree，下一轮重跑，不当成绿。合并结果 gate/correction 的 #142 接点与持久格式见 `CONTRACTS.md`。自部署的 `awaitIdle` 与维护冻结看不到后台合并 gate：部署重启会打断别的仓库正在跑的 gate，下一轮重跑（`agent-gate-heavy.flock` 随进程释放，不会残留）；自部署由 `installSelf` 自动执行，这个缺口记在 OF-300。 冻结 head 的 CI 已结束且失败时，失败 check 所属的 GitHub Actions workflow run 若还没重跑过（`run_attempt == 1`），合并通道先重跑失败 job 一次并保持 Waiting；重跑后再红、没有可重跑的 Actions run（例如 GitGuardian）或重跑请求出错，才转 Correction（OF-701）。失败 run 仍在重跑中时保持 Waiting，不重跑；在两次读取之间已转绿的 run 只抵消它自己的失败 check，其余失败照规则重跑或转 Correction；多个失败 run 各重跑一次，请求出错转 Correction。

`driver serve --dry-run` 不合并、不写回、不 fetch；scope 使用已读取的声明。旧票检查若需要 fetch 会打印省略原因并报告等待，不据此推断可以释放或重派。

SCOPE 避让：`AGENT_SCOPE_AVOID` 不为 `0` 时，在途票的 SCOPE 是占用。推送 `agent/<票号>/` 分支前用票面声明，推送后用实际改动；同一轮新认领的票也追加占用。候选票的声明 SCOPE 与占用重叠时，决策日志记 `skip`、原因 `scope`。`AGENT_SCOPE_SHARED` 列出不参与避让的共享文件，空格分隔，可用路径或 glob（OF-294）。判定重叠前，候选 SCOPE 与占用中被某个模式完整覆盖的条目被去掉：与模式相等、位于模式目录下，或按 SCOPE 的 glob 规则匹配（`*` 跨目录）。只被覆盖一部分的条目保留，例如声明了整个 `web/src/i18n/`。适用于按 key 追加的字典类文件。代价是这些文件可被多张票并行修改，文本冲突在合并通道转为打回修改。该键只影响调度器认领，不改变 gate 的 SCOPE 检查、票面声明和合并通道；为空时行为不变。

## 新机器搭建

在新机器上搭建本地流水线只用一条命令：

```sh
bin/orca-factory bootstrap <factory 仓库地址或本地路径>
```

参数为本地路径时复用该检出；检出有未提交改动时拒绝构建。参数为 URL 时 clone 到 `${ORCA_FACTORY_REPO:-$HOME/github/orca-factory}`；该目录已存在而 origin 与 URL 不一致时拒绝。命令先在临时目录构建 driver 并运行 `orca-factory-driver doctor --bootstrap`，前提不全时打印人工清单并以非 0 退出，不留下任何文件；它不安装系统包，不代替人登录。前提齐全后先用 `board-columns --check` 核对 Orca 看板的阶段列：缺列时提示退出 Orca、运行 `board-columns`、再启动 Orca，并以非 0 退出，不写文件（运行中的 Orca 会覆盖写入的列）。随后运行 `install`，启动 `orca-factory-driver.service` 与 watch timer，最后要求 `orca-factory-driver doctor` 没有 `fail` 与 `unknown`（服务启动后崩溃时为 `unknown`）。go 必须在 driver 服务的 PATH 中（如 `/usr/local/bin/go`）；服务 PATH 不含 `/usr/local/go/bin`。driver 正在运行且 `install --dry-run` 有 `replace` 时，它不替换文件，提示改用 `deploy.sh`（先 drain 再备份）升级并以非 0 退出。每步先检查是否已完成，重跑从第一个未完成的步骤继续。飞书需求网关不由它启动。接入下游项目用 `orca-factory-driver onboard`（终端向导，阶段由外部事实推导并可续接，OF-197）。

## GitHub Issues 主账本

项目配置必须显式设置 `AGENT_ISSUE_BACKEND=github`（配 `AGENT_GH_REPO=owner/repo`）或 `feishu`。空值或 `linear` 直接报错，不静默选择默认后端；无双写或自动 fallback。

`driver issues snapshot/read/create/adopt/update/comment` 是统一 GitHub CLI。原生未纳管票可见但不领取；adopt 校验「要做」、CHECK、SCOPE 和正文 `DEPENDENCIES` 的完整 canonical ID 数组。旧 UUID/ZII 与 checkpoint/receipts 身份不变，GitHub repo/number/URL 独立。发现缓存与历史来源时间不授权关键动作；认领、恢复、resolver、proposal、squash 和 smoke 都使用完整 fresh 证据。

`issues comment` 写入的事件在飞书账本里是 operator 来源。调度器和执行器不采信 operator 事件里的 `merge-handoff-v1`、`merge-progress-v1`、`阶段:`、`归属:` 与 `转人: `，所以不能靠手写评论改归属或合并状态。人工恢复领取用 `issues update` 改标签，部署屏障用 `resume-deployment`，人工合并后用 `release`，转人票用飞书卡片。规则见 [CONTRACTS.md](CONTRACTS.md) 的「合并交接」。

关闭或 ImportHold 禁止新执行/合并，历史部署屏障仍在 FIFO 中观察对账。auto-failed 不普通重试。任务 PR 引用 Issue URL，不用 Closes/Fixes 提前关闭票。看板与 status 只展示 GitHub request 额度。

迁移及生产切换见 [票据主账本](../docs/agents/issue-tracker.md)。`driver maintenance drain|freeze|resume|status` 保存本机维护状态；drain 禁新派工，freeze 需本机合作 sessions/writes 空闲并阻外部写入。这不证明远端写者已退出。真实导出、held import、release-hold 和配置切换分别授权，不因为部署二进制就切 backend。`driver issues backend` 只读输出当前进程选定的后端与 `AGENT_GH_REPO`。

GitHub 客户端读取 rate-limit 响应头，只供看板与 status 观测额度，调度器不按额度暂停；403 权限错误不伪装成 quota。

调度器启动执行器与 `driver resolve` 终端时，将服务进程的非空 `GH_CONFIG_DIR` 加到启动命令中，使它们与调度器使用同一套 gh 凭据；只传配置目录，不传令牌。该路径必须是绝对路径，否则调度器启动失败。服务未配置或值为空时，启动命令保持不变。worker 不受影响，仍使用 Orca 终端的环境与个人 gh 配置。已在运行的执行器保留旧环境，重新启动后才生效。

## 飞书账本后端

飞书后端把票据账本放在一个飞书多维表格（Base）中。代码托管、PR 与合并通道仍走 GitHub。设计与字段定义见 [飞书多维表格票据账本](../docs/specs/feishu-bitable-ledger.md)。

### 初始化 Base

1. 新建一个 Base。用人的身份建表即可，可以用 `lark-cli`，应用不需要 `base:app:create`。
2. 建三张表：`项目`、`票据`、`事件`。字段名、类型和选项以规格第 4 节为准；driver 实际校验的清单在 `internal/issues/feishu.go` 的 `feishuTables`。
3. 在 `项目` 表加一行：`仓库远端` 填 `AGENT_FEISHU_PROJECT` 的值（如 `github.com/vmxmy/orca-factory`），填写 `编号前缀`，勾选 `启用`。

### 应用权限与协作者

1. 应用管理员在开发者后台为应用申请并发布规格第 9 节列出的 `base:*` 权限。
2. 把应用以 **edit** 权限加为该 Base 的协作者。只授予 scope 不够：未加协作者时读取成功，写入返回 `91403`，读记录历史返回 `code 1`。
3. Base 开启高级权限时，不要给应用分配受限角色。未分配角色的协作者应用读写全部行与字段（规格 Q4）。

### 配置

| 位置 | 配置项 | 说明 |
| --- | --- | --- |
| 仓库 `agent-graph.env` | `AGENT_ISSUE_BACKEND=feishu` | 选飞书后端 |
| 仓库 `agent-graph.env` 或方案 | `AGENT_FEISHU_BASE` | Base URL（含 `/base/<token>`）或 base token。仓库未写时取所选方案的值，校验规则相同；仓库写了（含空值）以仓库为准 |
| 仓库 `agent-graph.env` | `AGENT_FEISHU_PROJECT` | 本仓库在 `项目` 表的 `仓库远端` |
| 仓库 `agent-graph.env` | `AGENT_GH_REPO` | 仍用于代码托管、PR 与合并 |
| 机器 `driver.env`（服务的 `EnvironmentFile`） | `AGENT_FEISHU_APP_ID`、`AGENT_FEISHU_APP_SECRET` | 应用凭据。不进仓库，不写日志 |
| 机器 `driver.env` | `AGENT_FEISHU_ENDPOINT` | 可选。默认 `https://open.feishu.cn`；Lark 或私有化部署时改 |

启动时 driver 读取三张表的字段并校验。缺字段、类型不符或缺选项时启动失败，不领票。

### 建票校验

飞书 `Create` 在行为追踪校验后，读取同仓库未完成票的 SCOPE。新票与已有票的 SCOPE 重叠且未在 `blockers` 或 `related` 中声明该票时，拒绝创建并列出冲突票号、UUID 和双方 SCOPE 项。Done、Canceled 和 Duplicate 的票不参与比较；其他仓库的票不参与比较。

字面路径与 glob 使用 gate 的匹配规则，`*` 可跨目录；两个 glob 按固定前缀目录保守判断，目录相同或一方包含另一方时视为重叠。发生冲突时，按 `scripts/agent-gates/roles/intake.md` 的「依赖选法」把冲突票 UUID 加入 `blockers` 或 `related`：新票用到冲突票的交付物（接口、数据结构、页面或文档结构、迁移或上线后的行为）时加入 `blockers`，只改到同一批文件时加入 `related`。两份完整数组都要显式提交；确认需求重复则不建票。系统不自动添加关系，也不补扫已有票。此校验不受调度器的 `AGENT_SCOPE_AVOID` 或 `AGENT_SCOPE_SHARED` 设置影响。

### 可选群通知

1. 在应用开发者后台启用机器人能力，申请并发布 `im:message:send_as_bot` 权限，参见[发送消息接口](https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/reference/im-v1/message/create)。
2. 建立接收异常通知的飞书群，在群设置中添加该应用机器人。取得此群的 `chat_id`（`oc_...`），不要使用群名称、邀请链接或用户 ID。
3. 在机器 `~/.config/orca-factory/driver.env` 设置 `AGENT_FEISHU_NOTIFY_CHAT=oc_...`，复用已有应用凭据。单个仓库可在 `agent-graph.env` 设置同名值覆盖机器默认，设置空值可关闭该仓库通知。仓库设置的群同时是该项目的需求群，见“项目选择”。进程环境覆盖机器文件；仓库配置优先。`AGENT_FEISHU_BASE` 使用完整 Base URL，使消息带可点击的记录链接。
4. 按现有服务管理流程重新加载配置。此次功能提交不自动建群、加机器人、发测试消息或切换生产配置。

调度器观察到转人（含处置 Agent）、证据冲突或部署失败时发送票号、标题、类别、原因摘要及记录链接。未配置群时保持原行为。每个票据的同类别、同原因只尝试发送一次，发送前在事件表写去重标记；发送失败也保留标记，重启不会补发。事件读写失败不发送，下轮重新检查。消息发送失败只记 warn，不阻断调度。

暂停期间不通知。通知使用本轮快照已读取的评论判断原因和去重；启用下面的自动扩 SCOPE 时，尚未通知的转人请求在批准前另行重读票据和评论，已通知的不再重读。快照因票级归属或处置凭证的证据冲突失败时，仍通知本轮已完整读取评论的异常票和其他待通知票，整轮快照继续报错并停止调度。合并证据冲突也会通知，包括没有执行归属的纳管票；底层事件读取失败时不绕过证据校验发送通知。

日志中的 `230001` 表示请求参数无效，应核对 chat_id；`230002` 表示机器人不在群内；`99991672` 表示缺少权限，应按错误列出的 scope 申请并发布。修复配置不会重发已有标记的通知。`serve --dry-run` 不发通知。

### 真实环境测试

`TestFeishuLive` 以应用身份在测试 Base 上跑一遍：建票并纳管、快照可领取、认领读回、写事件并逐字节读回、直接改 SCOPE 后票变为 held、直接改事件后读取报证据冲突，测试结束先删除本次创建的事件，再删除票；事件未完整发现或删除失败时报告错误并保留票，避免留下失去关联票的事件。

```sh
cd driver
set -a; . <机器 driver.env>; set +a
AGENT_FEISHU_LIVE=1 AGENT_FEISHU_BASE=<测试 Base> AGENT_FEISHU_PROJECT=<仓库远端> \
  go test ./internal/issues -run TestFeishuLive -count=1 -v
```

凭据只经环境变量传入，不写进命令行或日志。未设置 `AGENT_FEISHU_LIVE=1` 或缺任一变量时测试跳过。只对测试 Base 运行。

### 排查

| 现象 | 原因与处理 |
| --- | --- |
| `doctor` 的 `orca_runtime` 为 `fail`，`terminal create` 连续返回 `runtime_error` | 调度器跨票累计 3 次后暂停认领、派工、合并通道和执行器死亡判定，并通过已配置的飞书通知通道通知一次。失败的认领保留 attempt，不转处置。调度器每轮创建一个只运行 `true` 的探测终端并关闭它，成功后恢复派工；doctor 只读状态快照，不创建终端，detail 显示 `paused_at` 与 `restarts`。暂停满 10 分钟仍失败时 driver 执行 `systemctl --user restart orca-serve.service`，之后每 30 分钟最多一次，每次结果都发飞书通知。3 次后仍失败只再发一次「需人工」通知：手动重启 `orca-serve` 服务，并查看其日志里的 profile 写入超时 |
| `doctor` 的 `orca_runtime` 为 `fail`，Orca 自动化读取完全失联满 10 分钟 | driver 自动重启 `orca-serve.service`，与 terminal create 运行时故障共用 30 分钟间隔和 3 次上限；不会重启桌面实例或 `orca-daemon`。首次不可达记录 `unreachableSince`，成功读取后清零，doctor detail 带 `unreachable_since`。失联只按每轮自动化读取计时：serve 启动时首次项目发现等待 Orca 期间、或没有可接管项目时不计时、不重启，需人工重启 `orca-serve`。维护 `frozen` 时不重启，也不发 Orca 运行时通知。失联期间认领、派工和合并通道沿用原行为，不回退到配置仓库创建探测终端。重启结果与上限后的「需人工」通知发往最近一次成功巡检时首个可调度仓库（不含退役仓库）的通知通道；启动后尚无成功巡检或无可调度仓库时只写 WARN 日志，由 doctor 报告。读取恢复不清零共用重启计数，任一路径终端创建成功后清零 |
| `doctor` 的 `host_memory` 为 `warn`，详情有 `since` | 调度器从 driver 所在 cgroup 逐级向上读取到根。`memory.max` 的值为 `max` 时跳过本层。缺少 `memory.max` 时，该层目录有 `cgroup.controllers` 才跳过本层。每个 cgroup v2 目录（含根）都有这个文件。该层同时缺少这两个文件，说明 `/sys/fs/cgroup` 未挂载 cgroup v2 或路径已失效。调度器记录该层错误并继续向上读取，详情中的 `cgroup_error` 显示首个错误。`/proc/self/cgroup` 没有 `0::` 行时，driver 不在 cgroup v2 中，调度器只用主机读数。每个有限层级的可用量为 `memory.max - memory.current + inactive_file + active_file`，最低按零计。调度器取主机与这些层级的最小可用量和最大 `some avg60`。可用量低于 6 GiB 或压力不低于 20 时，调度器暂停认领新票和新建执行器或处置 Agent 终端，决策日志原因为 `memory`，不耗令牌、不加 attempt。已在跑的终端、心跳、所有权检查和合并通道照常。有效可用量不低于 10 GiB 且压力低于 5 后自动恢复。调度器另读主机 `/proc/pressure/io` 的 `some avg60`（不读 cgroup 的 `io.pressure`），不低于 20 也暂停，低于 5 才恢复，决策原因仍为 `memory`；详情与快照分别为 `io_some_avg60`、`hostMemory.reading.ioSomeAvg60`。快照的 `hostMemory.reading.source` 与 doctor 的 `source` 显示限制来源，值为 `host` 或 cgroup 路径。来源是 cgroup 时，用 `systemd-cgls` 与该切片的 `memory.peak` 找占用大户。连续暂停满 15 分钟后，调度器向机器配置的飞书通知群发送读数、来源及连续暂停时长；暂停期间 IO 压力不低于 50 时本轮立即发送，不等 15 分钟。维护 `frozen` 时不发送。未配置机器通知群时，调度器每轮写 WARN 并重试，补好配置后可在同一段暂停内发送。发送失败也在下一轮重试，每段连续暂停只成功通知一次。飞书已收到但响应丢失时，重试可能多发一条。 |
| `host_memory` 详情有 `error` | 本轮主机内存读取失败，调度器不按内存暂停。快照中的读数保留最后一次有效值。再次暂停时，15 分钟通知从该轮重新计时。如果上一段暂停已发过通知，新一段连续暂停满 15 分钟时会再通知一次。 |
| `host_memory` 详情有 `cgroup_error`（快照字段 `hostMemory.cgroupError`） | 调度器按主机与本轮读到的 cgroup 层级判断是否暂停。读取失败的层级本轮不计入，错误信息指出首个失败位置。 |
| `feishu API code 91403` | 应用未加为 Base 协作者，或权限低于 edit。按“应用权限与协作者”第 2 步添加。该错误不重试 |
| `feishu API code 99991672: missing scopes ...` | 应用缺 scope。按错误列出的 scope 申请并发布。该错误按全局故障处理，不重试 |
| `feishu table <表> schema mismatch: ...` | 字段缺失、类型不符或缺选项。按错误逐项修正 Base，再重启 driver |
| `feishu table <表> missing or duplicated` | 表名不是 `项目`、`票据`、`事件`，或有重名表 |
| `feishu ignored fields ...` | 写入了只读字段，说明字段类型被改过。核对表结构 |
| `feishu read-back not settled ...`、`write not confirmed` | 写入结果未知。飞书写后读有延迟，driver 不派工，下一轮再对账。持续出现时检查网络和飞书服务状态 |
| `feishu event ... evidence conflict` | 事件被人改过或关联到多张票。合并通道停下等待，需人工核对记录历史 |
| `feishu API code 800004006` | 一页响应体超过 10 MiB。driver 已把页大小逐次减半重读同一位置；减到 1 条仍超限才报此错，说明单条记录超过 10 MiB |
| 读账本或项目发现每轮都在 30 秒处报 `context deadline exceeded`，同时命令行新进程读同一账本正常 | 经 `HTTPS_PROXY` 的 HTTP/2 连接在代理一侧已失效，本机仍显示 ESTAB，之后的请求都复用这条连接（OF-295）。飞书与 GitHub 客户端现在检查 HTTP/2 连接：15 秒没收到帧就发 PING，5 秒内没有回应就关闭连接。这一轮的在途请求按暂时故障失败，下一轮换新连接。修复后仍持续出现，说明是别的原因：用 `ss -tnp` 查 serve 进程的连接，再查代理与网络 |

每轮巡检按客户端读事件：非全量轮先复用上一轮已归入 `closed`、且状态与更新时间均未变的票的完整历史，再把本项目其余的票分块（每块至多 10 张），每块用一次「票据」过滤分页读取，再按票分组。请求数约等于块数加上多出的事件页数。块取得小，是因为四个项目共用一张事件表，任何写入都会让进行中的分页读取从头重读；一次读取跨的页越少，被写入打断的机会越小。`scheduler inspection` 摘要的 `duration_ms` 是本轮总耗时，`phase_ms` 按阶段拆分：`projects`（项目发现与 Automation 核对）、`snapshot`（读全部账本）、`dispatch`、`merge`、`runners`、`claim`，各阶段相加约等于 `duration_ms`。`merge` 不含合并结果 gate 的运行时间；gate 退出时另写一条 INFO `merge gate finished`，带 `ticket`、`repository`、`queue_id`、`duration_ms`、`result`（`green`、`red`、`infrastructure`、`canceled`）与 `worktree_cleanup_failed`，基础设施失败另带 `err`。`ledger` 与 `events` 是本轮全部票据列表与事件读取的累计耗时，包括嵌在其他阶段里的快照。

关闭票只有通过归属与处置证据解析并归入 `closed` 才能复用历史。Done 仍归合并通道或处置 Agent、存在部署屏障、证据解析失败的票照常读取；Canceled / Cancelled 沿用原有关闭分类。复用的历史仍参与当日运行统计与依赖判断。两次全量轮之间（最多 10 轮），已结清关闭票上新写的事件若未改变票的状态或更新时间，不会被读到；重新打开或更新时间变化时当轮重读，全量轮仍重读全部票。全量轮开始即丢弃记住的历史。如果某个客户端在全量轮读取失败，下一轮会重读该客户端的全部票。缓存只在当前调度器进程内，启动后的首轮和原有全量频率不变，`driver exec`、`driver resolve` 与 `status --fresh` 的启动读取不变。

## 内置定时协调与恢复

`driver serve` 持有单实例锁并持续执行调度循环，负责发现、认领、执行器恢复和合并推进。它不需要 Orca Automation 定时启动协调 Agent；同仓库的旧 `agent-linear-scan` 必须保持关闭，开启或无法核实其状态都会阻止驱动器认领，避免两个协调者竞争。启用的 automation 明确没有关联仓库（`projectId` 为空字符串，`runContext` 与 `sourceContext` 为 `null`），且运行在文件夹工作区（`workspaceId` 为 `folder:<id>`）时，按该文件夹的路径判断：文件夹与仓库目录相同、互相包含，或位于该仓库的 linked worktree 中，仍拒绝该仓库；否则不影响认领。同一仓库的另一份独立克隆不在路径判断范围内。字段缺失或属于其他工作区类型时，仍按无法判断归属拒绝全部仓库。无法核实（自动化读取失败，或查不到上述文件夹的路径）时该仓库被拒绝 10 分钟，缓存在状态根 `automations-refused/`，到期后重读；停服或本轮取消导致的失败不缓存；“开启”仍要重启才解除。成功读到的 automation 列表在 30 秒内由各仓库共用，读失败不共用。

恢复与处置按仓库轮转：下一轮从上一轮最后拿到恢复或处置名额的仓库之后开始，仓库内保留快照顺序。认领仍按优先级、创建时间和票 ID 排序。三类动作共用令牌桶，每次申请按当前时钟与 `refill_per_second` 补充；桶容量和每轮成功申请的总次数都以 `capacity` 为上限。写入失败或启动结果不确定也占用已申请的名额，默认容量、补充速率与在途上限保持不变。

名额不足时，决策日志记录 `event=skip, reason=token`，恢复与处置另记 `action`。实时 status 快照在该票的 `blockedReason` 写入 `token`，下轮观察或成功推进后更新；`status --fresh` 只读账本，不预测名额分配。

每轮结束后，serve 等到计划的下一次巡检时间 `NextTickAt` 或工作区回收到期时间，两者取较早者。等待期间每秒检查状态根目录的 `scheduler-wake.json`，发现新请求便结束等待，交由调度器判断是否提前巡检；取消时立即返回。wake 仍保留上轮巡检结束后至少 30 秒的最小间隔，但等待循环不再额外按 30 秒取整。工作区回收仍每 10 分钟触发，状态快照仍只在执行巡检后写入。

排查停止推进时，先区分服务进程、调度周期和任务状态：

```sh
systemctl --user status orca-factory-driver.service --no-pager
journalctl --user -u orca-factory-driver.service -n 50 --no-pager
orca-factory-driver status --json
```

`status --fresh --repo <仓库路径> --json` 只读该仓库当前账本，使用与巡检相同的完整票、评论、关系和归属解析，输出同一 `View` 形状。它不写缓存、不领票、不派工，不受 Orca 自动化是否启用影响。`--fresh` 与 `--repo` 必须同时出现。读取失败输出 `state: unknown` 和空票数组、stderr 原因，并退出 1；不回落缓存。读取成功退出 0 只证明观察完成，依赖停滞仍在票行诊断中。intake 在建票或加 ready 后使用这个入口。

票行可带 `scopeWaits`，每项包含占用票 `identifier`、候选声明范围 `candidatePath`、占用范围 `occupiedPath`、`rule` 和 `source`。`source=actual` 表示成功读取占用票的实际分支改动，`declared` 表示分支不存在或读取失败时保留声明范围；后者的 occupiedPath 可能是 glob，不是已经改动的文件。两侧都按 `AGENT_SCOPE_SHARED` 排除完全共享的条目，`AGENT_SCOPE_AVOID=0` 时不诊断 SCOPE 等待，也不读分支。规则按准入原顺序匹配：equal、occupied-directory、candidate-directory、candidate-pattern、occupied-pattern。当前候选与已归属或 legacy 票冲突时，`blockedReason` 写 `scope wait: <占用票> candidate=... occupied=... rule=... source=...`。依赖、held 等已有阻塞原因优先，SCOPE 不改写为依赖。

巡检状态与 fresh 查询复用同一次占用证据构建和匹配。fresh 只观察快照中已有占用，不预测同一轮候选领取顺序；没有 scopeWaits 不能证明容量、token、维护或其他准入检查通过。配置或账本读取失败沿用 unknown 与非零退出，声明 SCOPE 无法读取时保留现有调度语义，不把未知范围当作领取授权。较新的归属推送会清除旧候选专用的 scopeWaits 及其前缀原因，保留其他阻塞和依赖观察。

票行可带 `dependencies`，每项是未完成根依赖的 `identifier`、`title`、`state`、`labels`、`owner`、`candidate`、`status`、`reason`、从本票到根的 `chain` 以及去重的受影响可见票 `affected`。`candidate` 只表示标签与 Todo/Backlog 状态资格，不代表容量、维护、scope 或 fresh 动作检查已经通过。`status=waiting` 表示已有归属或等待领取检查；`stalled` 表示无归属且状态、标签或 held 阻止推进；`unknown` 表示缺票、未知状态、分页不完整或遍历上限；`cycle` 表示依赖环。每条路径最多 64 层，每票最多访问 1000 个依赖。`executionState=unregistered` 表示执行器归属已预约，但 terminal 或 run 尚未登记；`term=- run=-` 的派发回执不能证明执行器已经启动。该票的 `blockedReason` 显示启动待确认，作为依赖根时 `status=unknown`，不触发自动重发。登记 terminal/run 后该标记省略；这只证明登记完成，不另行证明进程存活。根票即使没有 ready、归属或工作区也可在依赖诊断中出现，不会加入领取列表。正常完成的父票从依赖中移除。文本 `status` 输出每票 `blockedReason`，其中包含根状态、原因、路径与受影响票。

`status` 读取观察缓存，`ok` 不能单独证明服务进程存活；`stale` 表示上次完整观察已过期。票行的 `backend` 是所在仓库选定的账本；`title` 是票的标题；`since` 是观察缓存第一次看到这张票处于当前归属、阶段与 stage 的时间，归属、阶段或 stage 变化后重新计时，只有实时观察缓存提供；`url` 与 `held` 只由 GitHub 后端提供；`blockedReason` 说明票为何不能推进（导入保留、合并证据问题、依赖证据不完整、未完成的 blocker 或 SCOPE 冲突），只是观察，不授权任何动作。部署屏障中的票有 `deployment`，取自持久化部署进度，包含 `queueId`、`sha`、`workflow`、`state` 与 `reason`，smoke 命令不输出；没有部署进度时省略。`queuePosition` 是同仓库排队合并票的位次，从 1 起，按 `Handoff.EnqueuedAt` 先后、相同时按 `QueueID` 排序；没有 `Handoff`、有合并证据问题或不在排队合并阶段时省略。`lane` 取合并交接冻结的 lane；`corrections` 是 `{"count":n,"limit":m}`，`count` 是合并交接记下的打回次数（同一队列身份的合并进度记得更多时取进度的数），`limit` 是打回上限。这两项只在票有合并交接时出现，没有交接时省略；交接里的 lane 不在 1–3、打回次数为负数时省略对应字段；`count` 为 0 表示确认没有打回。它们只是观察，不是合并或恢复授权。除本轮调度产生的 `blockedReason=token` 仅在实时观察缓存提供外，以上字段在实时观察缓存与快照文件中一致。`stage=human` 的票行还有可选的 `humanKind` 与 `humanReason`。`humanKind` 优先取 `scope`，表示处置结果的 `ScopeRequest` 非空；其次取 `deploy`，表示已有合并 SHA 且部署未通过；其余为 `takeover`。`humanReason` 复用通知原因，将换行等空白折叠为空格，按 Unicode 字符截取前 120 个，空原因省略。其他 stage 省略这两个字段；旧快照也保留转人票。这些字段只是观察数据，不是放行或批准的授权，不触发通知或新评论。顶层 `nextScanAt` 是 serve 计划的下一次巡检时间，只在 `state` 为 `ok` 时出现，契约见 [CONTRACTS.md](CONTRACTS.md)。日志中的 `snapshot_available=false` 表示本轮没有完整快照，不能把同时显示的 `candidates=0` 当成主账本没有任务。

顶层可选 `today`，例如 `{"merged":3,"escalated":1,"medianMinutes":12.5}`，汇总本轮已读 ledger 评论中、服务本地时区当天零点起至观察时刻结束的运行。跨午夜的运行按 `finished_at` 归属，合并与转人数来自 `merged`、`escalated`，不计 `no_ticket`。同仓库的 `(ticket, started_at)` 去重；每个已读取的账本中，有 ledger 票时读取其评论，否则读取任务评论；飞书沿用 O5 的来源优先级，不增加请求。周期中位数取这些运行有效的非负 `minutes`，偶数样本取中间两项的平均值；没有时长证据时省略 `medianMinutes`。当天没有有效完成记录时省略整个 `today`，不写全零占位。实时缓存和快照文件都保留该字段；读取跨日旧缓存时省略昨日汇总，等待下一轮观察。它不影响调度行为。

票行可选 `stages`，例如 `[{"name":"worker 运行中","seconds":120},{"name":"gate","seconds":80}]`。它复用本轮已读评论的阶段与时间戳，不增加飞书请求。记录按时间排序，连续同名阶段合为一项，最多保留最近 20 项；最后一项是当前阶段截至观察时刻已停留的整数秒数。没有有效时间线、时间晚于观察时刻或末项与当前阶段不一致时省略。实时缓存与旧快照使用同一投影；执行器的整行推送可能暂时清除该字段，下一轮完整观察再补齐。旧快照中的秒数不会随读取增长。`stages` 只是观察数据，不是合并或恢复授权，不改变 carry 规则与调度行为。

票面 CHECK 写错导致执行器反复 correction 时，先改正票面，再在账本追加一条以 `gate-spec-refresh:` 开头的评论，例如 `gate-spec-refresh: 已改正 CHECK`。执行器在下一次 gate 运行前写回执 `gate-spec-refresh 已执行 attempt=N term=<终端>` 并退出；调度器按原 attempt 重启该阶段，新执行器用新票面重写 `gate.spec`，不计执行器失败和 correction 次数。每个 attempt 只生效一次，同一 attempt 内再写的指令被忽略。指令到达时若执行器已进入交接，账本出现 `gate-spec-refresh 未执行：已进入交接，按旧 spec 冻结`，交接按旧 spec 继续。指令只作用于执行器阶段；已进入合并交接的票不受影响。指令没有作者校验，契约见 [CONTRACTS.md](CONTRACTS.md)。

worker 需要修改 SCOPE 外文件时，在 `worker_done --outcome failed` 的正文里单独写一行 `SCOPE-BLOCKED: <文件路径> [<文件路径>…]`，执行器读当前 `gate.spec`，确认每个路径都是只含 ASCII 字母、数字和 `_` `.` `/` `-` 的仓库相对路径，且不匹配 `SCOPE`，再判断是否自动批准。未获批准时，执行器写 `workerScopeBlocked` 转移，把票交给处置 Agent，账本证据列出这些文件，不消耗 correction 次数。任一路径不合格时整行作废，这次失败仍按普通 worker 失败打回。写在其他位置的文字不算信号。

生效模式为 `auto` 时，执行器对有效的 `SCOPE-BLOCKED` 申请使用处置阶段的确定性规则。在 `manual` 或缺省模式下，仓库 `AGENT_AUTO_REVIEW` 的逗号分隔列表中只要有一项去掉首尾空白后等于 `scope` 或 `top`，也优先使用这套规则。两种情况都无需 `resolver-state` 记录或 `AGENT_WORKER_AUTO_SCOPE` 开关。申请每次最多 10 个仓库内字面路径，不得命中 lane 3 或控制文件；worker、普通处置和终审合计每票最多自动批准 4 次。票未取消、具有 SCOPE 和 LANE 预判、合并证据有效、部署屏障未暂停，且没有冻结的合并 spec，才能批准。控制文件排除规则与下方自动扩 SCOPE 一节相同，任何条件不满足都整批转处置 Agent。

批准时先写一条 `扩SCOPE：worker-auto <RFC3339>` 审计评论，附条件、批准次数与路径，再更新票面、简报和 gate spec，通过 `workerScopeExtended` 进入 correction，不计 correction，按原档位重派。该评论计入处置阶段的批准上限，但不含归属、阶段或 `resolver-state` 行。正常重试遇到票面已包含的路径不重复写入。读写失败停止执行，写入故障窗口沿用已有 worker 扩展流程。

在 driver 进程环境设置 `AGENT_WORKER_AUTO_SCOPE=1` 可启用安全文件自动扩 SCOPE，默认关闭，其他值也视为关闭。该开关从进程环境读取，仅写入 `agent-graph.env` 不会生效。在 `manual` 或缺省模式下，若仓库没有显式配置 `scope` 或 `top`（包括仅配置 `release`），才由此开关决定是否使用下面的白名单。开关关闭时直接转处置 Agent。

启用后，执行器只自动批准已有字面 Go 源文件同目录的 `*_test.go` 和 `README.md`，类别分别是「同包 Go 测试」和「同包 README」。原 SCOPE 中的 glob 和测试文件不能作为同包依据。所有申请路径仍须通过 intake 共用的字面路径与 lane 3 校验。路径任一段为 `.github`、`agent-gates`、`deploy`、`prod`、`production`、`migrations`、`data`，以 `.env` 开头，或含 `secret`、`credential` 时拒绝自动扩展，比较不区分大小写。混入任何非安全文件就整批交处置 Agent，取消的票、票面 lane 3、缺少 SCOPE 或已有冻结合并 spec 的票也不自动扩展。

自动批准先写审计评论，每个文件一行 `自动扩 SCOPE：<路径>，依据：<类别>`，再更新票面 SCOPE、当前简报和 gate spec。票面 SCOPE 已包含这些路径时，不再写评论和票面。评论成功但写票面失败后重试，会再写一条相同审计评论。任一读写失败都会停止本次执行，不派 correction。自动模式（`AutoApproveWorkerScope`）批准后通过 `workerScopeExtended` 进入 correction，不计 correction、不升档、不开 correction 会话，执行器代写一段固定说明作为本轮 correction 文本后按原档位重派 worker，次数受每票自动批准上限约束。`AGENT_WORKER_AUTO_SCOPE` 旧开关批准后按 `workerFail` 进入 correction，仍消耗一次 correction，不消耗 infra，受 correction 总次数限制。后续 gate、审查、CI 和 SCOPE 校验照常执行，凭据、生产 DDL 与数据不在自动批准范围内。


correction coordinator 判定打回停滞或口径分歧时也不再派 worker。它读「历史 FAIL 摘要」，同一失败反复出现、写不出新做法，或判红只差裁定票面口径（理由以 `口径：` 开头）时，在 correction 文件首行写 `STALLED: <理由>`。执行器读第一个非空行，在任一次 correction 读到这一行时都写 `correctionStalled` 转移，把票交给处置 Agent，账本证据带 `停滞判断: <理由>`，correction 次数不再增加。这个判断只能提前转处置，不重派、不放行。

worker 可通过仓库 `scripts/agent-gates/agent-graph.env` 中的 `AGENT_WORKER_SKILLS` 配置开工前加载的技能，例如 `AGENT_WORKER_SKILLS=tdd,pkg:review_2-A`。值是逗号分隔的非空技能名，每个名字只允许 ASCII 字母、数字、连字符、下划线和冒号，不允许空格或空项。缺省或显式空值不插入任何内容，仓库不默认开启；仓库未赋值时沿用执行器进程环境，仓库赋值优先。非法值让执行器启动失败，错误包含键名和非法值，driver 不检查技能是否存在。

首轮 worker 和 correction 子任务都在角色文本 `driver-worker.md`、可选的 `local-worker.md` 之后、简报之前收到以下指令，名字保持配置顺序：

> 开工前用 Skill 工具依次加载：tdd,pkg:review_2-A。这些 skill 与本角色的限制冲突时，以本角色为准。

此设置只对支持 Skill 工具的 agent（claude 系）有效，其他 agent 会忽略加载指令。角色限制优先于 skill，不使用斜杠命令注入。所有 worker 档位共用本次执行器读取的列表，不按单票或标签指定，也不作用于 reviewer、resolver。执行器在生成首轮和纠正派工提示词时记录 `worker skills` 日志，`worker_skills` 是逗号分隔的列表，空配置记录空字符串，`correction` 是纠正次数。

worker 运行期有两道看守，都由 `driver exec` 读取环境变量，缺失或不是正整数时用默认值。
- 终端空闲：worker 终端的 `lastOutputAt` 超过 `AGENT_WORKER_IDLE_MINUTES`（整数分钟，默认 15）未更新时，执行器先向该终端发一次提醒，每次派工只发一次。提醒确认开始新 turn 后重新计时；再满一个周期仍无输出时写 `workerStall`，计一次基础设施预算。终端继续静默时每满一个周期再计一次，第 3 次按预算耗尽转处置 Agent。终端有新输出时从新输出起计时。
- 运行时长：单次派工从开始起满 `AGENT_WORKER_MAX_MINUTES`（整数分钟，默认 120）仍没有 `worker_done` 时，执行器写 `workerOverrun`，直接转处置 Agent，不计基础设施预算和 correction 次数。账本证据带 `运行超时: 已运行 <N> 分钟；终端最后输出 <时间>`。开始时间存在 checkpoint，执行器重启后沿用。

两种转处置都不释放、不停止 worker。

轮询 Orca 读失败计一次基础设施预算；之后只要有一轮轮询读取成功，就退回这次计数，连续失败满 3 次才转处置 Agent。

执行器验证已推送提交时，gate 子进程的总时限为 60 分钟，显式传入 `GATE_LOCK_WAIT=1800`，允许最多等待重锁 30 分钟。安装命令等通用调用和 reviewer 仍限时 10 分钟。worker 看守只在等待 worker 结果时运行；进入 gate 阶段后，执行器的独立心跳仍每 30 秒更新，等锁不会停止心跳。

无候选票、仍有在途归属或合并屏障时，服务在线但不新派发可以是正常状态。

### 守护进程被杀后的恢复

已有 PR、没有 checkpoint 且账本缺少冻结合并交接时，执行器首次恢复就转处置 Agent，正常退出。账本事件以 `Agent处置: existing PR has no frozen handoff` 开头，证据包含 PR 号和分支 head，`attempt=2` 沿用原来第二次失败后转处置的值；无需等待 `executor failed twice`。由处置 Agent 核验保留的 PR 与分支，执行器不会启动 worker 或补跑 gate、reviewer。交接损坏或冲突仍报错等待，有 checkpoint 时缺交接仍重新取证。调度器接管 legacy 票时同样处理：票有 PR 但账本缺少冻结交接时转处置 Agent，不直接进合并通道。

终端句柄存在或派工显示 active 都不能证明执行器进程还活着：进程被外部 `kill` 后，终端和派工记录可能长时间保持原样。调度器因此读取 `driver exec`（处置 Agent 为 `driver resolve`）每 30 秒写入的心跳文件 `<状态根>/<仓库名>/<票号>/executor.heartbeat.json`（处置 Agent 为 `resolver.heartbeat.json`），字段与判定见 [CONTRACTS.md](CONTRACTS.md)。`<仓库名>` 取 `LoadRepository` 读到的 `AGENT_GH_REPO`；`driver exec` 的 `executor.log` 与 `driver resolve` 的日志、锁在同一目录。

1. 查看调度日志里 `event=heartbeat` 的行，`result` 为 `alive`、`dead` 或 `uncertain`。
2. `dead`（pid 不存在，且心跳带 `exited: true` 或超过 5 分钟未更新）：调度器复读心跳并重新判定、复读票据归属，仍为 `dead` 且归属未变才对该 Run 内未结算或 `workerState=abandoned` 的派工执行 `worker-abandon`（已 abandoned 的重调回执仍列出残留终端，上次关终端失败可在下一轮补关），关闭执行器的残留终端，同时关闭 abandon 回执 `residualResources` 列出的 worker 残留终端（Orca 只隔离派工、不关 worker 终端），删除已判死的心跳，再从 checkpoint 重启执行器。重启后的执行器看到 worker 为 `abandoned` 且无报告，按 worker 退出转 correction；处置 Agent 看到同样状态时把这次处置记为 failed。同一轮日志随后出现 `event=launch`。处置 Agent 回收的是它自己的 Run（处置记录中的 `run`；首次保存处置记录前被杀时只用心跳中的 `run`），不碰原执行器的 Run。
   票面仍是 `term=-`（执行器已写心跳、尚未登记终端）时同样先看心跳：`alive` 或 `uncertain` 不重派；没有心跳，或心跳早于本轮认领（上一轮正常退出留下），按登记宽限期判断；回收时不列执行器终端，改关闭心跳 `terminal` 记录的执行器终端和 abandon 回执列出的 worker 残留终端。
3. `uncertain`（心跳没有 `exited: true`、新鲜但 pid 不存在，或心跳过期但 pid 存在）：调度器只记录，不重派。pid 复用、时钟漂移或心跳目录不可写都可能造成。不要删除心跳文件：删除后调度器回到终端与派工证据，残留终端或 active 派工会让票一直等待，也失去随后判 `dead` 的证据。
   - 心跳新鲜但 pid 不存在：执行器和处置流程返回前会写 `exited: true`，有此标记时当轮判 `dead`，按第 2 步回收。没有此标记时保留心跳，超时后下一轮判 `dead`；旧版本、强杀或退出标记写入失败均按此规则处理。标记写入失败会记录 `executor heartbeat finish` 或 `resolver heartbeat finish` 错误，不改变退出码。
   - 心跳过期但 pid 存在：用 `ps -p <pid> -o args=` 核对。是卡住的 `driver exec` 或 `driver resolve` 时结束该进程，下一轮判 `dead` 回收。pid 已被其他进程复用时，心跳不会再变为 `dead`；人工按第 2 步对该 Run 执行 `worker-abandon` 并关闭残留终端，之后再删除心跳。
4. 回收失败时日志出现 `dead process reap failed`，票保持原状，下一轮重试。同一张票回收连续失败满 15 分钟，调度器向该仓库的飞书通知群发一次通知；回收成功或不再判死后清零。有 2 张及以上的票回收连续失败满 15 分钟时，调度器暂停认领新票（决策原因 `reap`），已有归属的票照常推进，这些票恢复，或有一轮没有对它们做心跳判定（如离开快照）后，重新计时并自动解除。
5. 阈值调整：给 `driver serve` 设置 `AGENT_HEARTBEAT_TIMEOUT_MINUTES`（整数分钟，默认 5）。
6. 没有心跳文件的在途执行器（升级前启动的）仍按终端与派工证据判断，不会被误判为 `dead`。

上线时先完成检查与审查，保存旧二进制及其提交信息。人工部署使用仓库内的 [deploy/ops/deploy.sh](deploy/ops/deploy.sh)，`install` 把它装到 `~/.local/share/orca-factory-ops/deploy.sh`。脚本按下列顺序执行，备份旧二进制到 `~/.local/state/orca-factory/deploy-backups/`，并与自部署共用 `deploy.lock`。构建用的检出由环境变量 `ORCA_FACTORY_REPO` 指定，默认 `$HOME/github/orca-factory`。部署顺序：

在 drain 前，脚本先运行 `git fetch -q origin`，仅在非零退出时重试，最多尝试 3 次，两次等待分别为 5 秒、15 秒。三次均失败时输出「尚未 drain，未改动任何状态」并以非零状态退出，不进入排空、备份或重启。重试仅覆盖 drain 前的 fetch；随后的 `git merge --ff-only` 和 drain 之后的步骤均不重试。

1. 注册 HUP、INT、TERM 处理，再运行 `orca-factory-driver maintenance drain`，成功后注册退出 trap，负责失败时恢复派工。
2. 运行 `orca-factory-driver maintenance status`，等 `writersActive` 与 `sessionsActive` 都为 false（没有正在运行的执行器、处置 Agent 和已准入写入）。不要求在途票归零：drain 拒绝重新派工，在途票（例如等待 correction 重新派工的票）可能永远不归零；重启后执行器从 checkpoint 恢复。等待超时（建议 1 小时）时先运行 `maintenance resume`，放弃本次部署。
3. 备份旧二进制，构建到 `.new` 文件，再替换二进制并重启 driver 与飞书 gateway 服务。
4. 等待 5 秒，用 `systemctl --user is-active` 检查两个服务存活，再运行 `orca-factory-driver maintenance resume`。

drain 后任一步失败，脚本通过退出 trap 恢复：二进制尚未替换时直接 resume；已经替换时先从备份目录恢复旧二进制并重启两个服务，再用恢复后的旧程序 resume。恢复文件或重启失败时停止，不继续 resume。恢复成功仍保留本次部署的非零退出码。

第 1 步开始后、`maintenance resume` 成功前收到 HUP、INT 或 TERM，脚本按同一失败路径恢复，分别以 129、130、143 退出；正在运行的前台命令先结束，再开始恢复，恢复期间忽略后续的同类信号。脚本运行前维护模式已是 `draining` 或 `frozen` 时，收到信号只退出，不恢复二进制也不恢复派工，由设置维护的人处理。SIGKILL 无法捕获，强杀后须人工运行 `maintenance status`，仍是 `draining` 时先核对已安装的二进制，再运行 `maintenance resume`。

drain 成功后 serve 不再认领或派工，已有执行器与处置 Agent 继续收敛。drain 与 resume 只等待已准入的认领与派工结束，不等待普通外部写入；默认最多等 2 分钟，用 `--wait 30s` 等时长调整。等待期间新认领与派工被拒绝；超时报错且状态不变。保留 driver.toml、凭据、账本和在途执行器；失败时恢复旧二进制，不删除数据库、不清空 checkpoint。验证服务存活、旧 Automation 关闭和连续调度周期；单次 `status` 成功不代表端到端验收通过。

### 运维资产安装

`orca-factory-driver install` 从二进制内嵌的 [deploy/](deploy/) 写入下列文件：

| 仓库来源 | 安装位置 |
| --- | --- |
| `deploy/systemd/*.service`、`*.timer` | `~/.config/systemd/user/` |
| `deploy/systemd/orca-factory-driver.service.d/env.conf` | 同名 drop-in，读取 `~/.config/orca-factory/driver.env` |
| `deploy/systemd/orca-factory-driver.service.d/*.conf.example` | 同目录模板，只列环境变量名；复制为 `.conf` 并填值后才生效 |
| `deploy/systemd/orca-ci-proxy.socket.d/freebind.conf` | `orca-ci-proxy.socket` 的 drop-in |
| `deploy/ops/deploy.sh`、`merge.sh` | `~/.local/share/orca-factory-ops/`，可执行 |

每个文件按内容决定动作：不存在时 `create`；内容相同时 `unchanged`，不写入；内容不同时 `replace`，先把旧文件改名为 `<文件>.bak-<UTC 时间>` 再写入。二进制只做 `create`、`unchanged` 或 `replace`，不留备份，备份由 `deploy.sh` 负责。`install --dry-run` 逐个列出动作和路径，不写文件、不运行命令。写完后运行 `systemctl --user daemon-reload` 和 `systemctl --user enable orca-factory-driver-watch.timer orca-factory-pressure.timer`。连续运行两次，第二次不写任何文件。

`merge.sh <pr> <ticket> [worktree]` 等 PR 检查结束后 squash 合并，确认 `MERGED`，再把票标为 Done。只有 worktree 的 HEAD 等于 GitHub 返回的 PR head 或是它的祖先，且没有未提交改动时，才清理 worktree 与分支。未跟踪文件也会阻止清理，忽略文件除外。不满足条件或无法确认时保留 worktree 与分支，输出原因并继续后续步骤。置 Done 失败时脚本以非零状态退出。检出同样由 `ORCA_FACTORY_REPO` 指定。

人工合并 PR 后，可在已加载项目 `agent-graph.env` 的终端执行：

```sh
set -a
. scripts/agent-gates/agent-graph.env
set +a
orca-factory-driver release OF-461 --pr 123 --sha <完整合并提交SHA>
# 同时完成票据时，在上面的命令末尾加 --done
```

`release` 先回读 GitHub，确认 PR 已合入该仓库的 main 且合并提交与 `--sha` 相符，并读取合并提交改动的文件；任一文件命中 `AGENT_LANE3_GLOBS` 时拒绝。之后运行安装的 `~/.local/share/orca-factory-ops/deploy.sh`，最后用安装后的二进制执行 `doctor --json`。它不替代 drain 与备份，这两步仍由部署脚本完成。脚本部署当前 origin/main，可能包含指定合并提交之后的变更；评论分别记录合并提交与 doctor 观察到的实际部署版本。

部署失败、doctor 返回非零、报告含 `fail` 或 `unknown`、报告无法解析或缺少部署版本时，命令输出原因并以非零退出，不写评论、不置 Done。全部通过后写一条人工合并形态的 `merge-progress-v1` 评论，不带 `deployment` 对象。评论同时带 `阶段: 已合并` 与 `归属: 无`，与合并通道自己的合并回执一致，所以被发现阶段误收进合并通道、却没有冻结交接的人工合并票会退出合并通道，不再堵住整仓库的合并队列；默认不改票据状态，只有 `--done` 才在评论写入成功后置 Done。评论或状态写入失败也返回非零。该命令不合并 PR，不处理 lane 3；已有 deployment 回执的票使用 `resume-deployment` 对账。

### 内存与压力采样（OF-718）

`orca-factory-pressure.timer` 每分钟整点运行一次 `orca-factory-driver pressure`。每次运行向 `<状态根>/pressure/<YYYY-MM-DD>.jsonl`（本地日期）追加一行 JSON。状态根取 `AGENT_DRIVER_STATE_ROOT`，默认 `~/.local/state/orca-factory`。一行的字段：

- `time`：RFC3339 时间。
- `host`：`MemAvailable`、`SwapFree`（字节）；`cpu`、`io`、`memory` 是 `/proc/pressure/*` 的 `some` 与 `full` 行各自的 `avg10`、`avg60`。某个文件读不出或缺少所需的行与字段时，该行照写，`host.error` 记原因。
- `cgroups`：从 `/sys/fs/cgroup` 向下最多 7 层，`memory.current` ≥ 256 MiB 的每个 cgroup 一项：`path`、`memory.current`、`memory.max`（无上限为 `null`）、`memory.swap.current`、`memory.events` 的 `high`/`max`/`oom`/`oom_kill`、`memory.pressure` 的 `some.avg10`/`some.avg60`/`full.avg10`、`io.pressure` 的 `some.avg10`/`some.avg60`。文件不存在时省略该字段；某个 cgroup 读失败或缺少所需字段（四项计数、所需 PSI 行及其 avg10/avg60）时只跳过这一项。

每次运行删掉 `pressure/` 下文件名为 `YYYY-MM-DD.jsonl`、日期早于今天 8 天的常规文件，其余文件不删也不改。`pressure/` 本身是符号链接时跳过清理，在 stderr 说明。

命令没有进程内期限，运行上限只由 `orca-factory-pressure.service` 的 `TimeoutStartSec=50s` 决定。这一行在内存里组好后，以 `O_APPEND|O_CREATE|O_WRONLY` 打开当天文件，用一次写入追加整行（含换行）；追加失败仍照常清理旧文件，然后以非 0 退出。不加锁、不先截断、不重试。Linux 的 write(2) 允许部分写入，所以进程在写入途中被杀掉时，文件末尾可能留下半行，下一分钟的记录会接在这半行之后。读取时跳过无法解析的行。阈值 256 MiB、7 层、保留 8 天与每分钟频率不可配置。只采样，不告警。

找某个时间段内内存压力最大的 cgroup：

```sh
jq -cR 'fromjson? | select(.time >= "2026-11-30T14:00" and .time < "2026-11-30T15:00")
  | .time as $t | .cgroups[]
  | {t: $t, path, some60: .["memory.pressure"].some.avg60, io60: .["io.pressure"].some.avg60}' \
  ~/.local/state/orca-factory/pressure/2026-11-30.jsonl \
  | jq -s 'map(select(.some60 != null)) | sort_by(-.some60) | .[:10]'
```

把第二个 `jq` 里的两处 `.some60` 都换成 `.io60`，即按 IO 压力排序。自部署的 `deploy.sh` 只替换二进制，不安装单元。本功能上线后，需手动运行一次 `orca-factory-driver install`，写入并启用这个定时器。

### 自部署（OF-152）

仓库 `agent-graph.env` 设 `AGENT_SELF_DEPLOY=1` 时，serve 在合并通道的部署屏障里自己执行上述顺序。该开关要求 `AGENT_SMOKE_CMD` 非空、`AGENT_DEPLOY_WORKFLOW` 为空。本仓库的 smoke 是 `orca-factory-driver doctor --json`。状态目录指 `~/.local/state/orca-factory/`。

连续自部署 PR 按同仓库 FIFO 组批，代码常量 `selfDeployBatchLimit` 默认为 3。队首合并后，只尝试紧邻、交接已冻结、CI 全绿、smoke 配置相同且尚未开始部署的下一票。每票仍通过原有 gate、审查、CI 和 lane 检查，不跨仓库、不跳过等待票；下一票需要异步 gate 时，先部署已经合并的票。后续候选在合并前未就绪或出错时结束扩批，已确认合并的前缀照常部署，该候选留待成为队首时处理；GitHub 回读该候选已合并或无法回读时保留屏障、不部署前缀，下一轮回读对账后整批部署最终 SHA。已有恢复决定的单票不加入新批，单票仍沿用原来的部署记录。

每票 `merge-progress-v1.merge_sha` 保留自己的 squash SHA。批内 `deployment.batch` 共享成员的 `ticket_id`、`queue_id`、`merge_sha` 与最后一票的部署 `sha`，绑定后不可改。以下步骤中的 `<sha>`、版本核对、备份、看守和 smoke 环境 `AGENT_MERGE_SHA` 都使用该最终部署 SHA。整批只构建安装一次，正常运行只 smoke 一次；所有成员的 intent 写入确认后才执行，所有成员的 passed 写入确认后才逐票 Done。

部署或 smoke 失败归属整批，所有成员进入部署暂停、不写 Done，二进制已替换时仍由 `rollbackSelf` 恢复批前版本。smoke 失败先尽力写全批 paused，再回滚并保持 draining 重启；恢复进程完成本批维护排空的收尾。看守回滚后也按批成员暂停。评论写入不完整时保留仓库屏障：执行状态分歧转处置 Agent；某票已确认 passed 而其他票仍为同一 smoke-intent 时，补齐同一次成功结果，不重复 smoke。

批恢复命令仍绑定所选票原来的 queue 和 squash SHA，同时核对所有成员，再给全批写同一恢复决定。任一成员不允许该转换便拒绝，dry-run 核验全批且不写入。恢复写入中断会保留屏障，使用相同动作、操作者和理由可续写已持久化的决定；如果巡检已将成员再次暂停，则需新的恢复决定。部分 smoke-intent 写入留下不同执行标志时，整批 retry-smoke 根据任一成员的 smoke 预留或已持久化的 retry-smoke 决定恢复；confirm-passed 先核对当前 driver 版本包含 `batch.sha`，再把操作员核实的通过结果记给全批；dry-run 和中断后的恢复重放也执行该核对。不能修改批成员或冻结 handoff 来绕过。

1. 取得状态目录下的 `deploy.lock`。它与人工 `deploy.sh` 是同一把 flock；锁被占用时本轮跳过，下一轮重试。取得锁后先读维护模式，是 `frozen` 时按第 2 步的 frozen 规则保持 `pending`；否则核对当前 serve 的 `main.version` 是否满足「版本覆盖」：等于目标 SHA 或在仓库检出里是其后代（`git merge-base --is-ancestor`，`deploy.sh` 写入的短 SHA 也适用，OF-558），或两者之间 `git diff --name-only --no-renames` 不含 driver 二进制输入（OF-835）。二进制输入定义为以 `driver/` 开头且不以 `.md` 或 `_test.go` 结尾的路径；构建在 `driver/` 子模块目录执行 `go build ./cmd/driver`，`driver/` 以外的文件不进入编译后的二进制。批部署按最终部署 SHA（`batch.sha`）计算。满足版本覆盖时不 drain、不等空闲、不备份、不构建、不替换、不重启，账本写 `deploy-intent` 后直接走第 8 步的 smoke。版本为空、无法解析或差异算不出来时按有二进制输入处理，照常安装。
2. 保持 `deployment.state=pending`，先读维护模式。模式是 `running` 时，写 `self-deploy/<sha>.drained` 标记并 drain，部署结束时凭该标记恢复 `running`；结束时模式已不是 `draining`（例如构建期间人工 freeze）则只删标记，不改维护模式。drain 与恢复 `running` 都用 `maintenance.SetFromWithin` 按读到的模式条件写入：读模式之后人工改成 `draining` 或 `frozen` 时不写，不写标记，人工设的模式保留。模式是人工设的 `draining` 时，照常部署，不写标记，结束后维护模式仍是 `draining`，由人工恢复。模式是 `frozen` 时，不构建、不重启，部署保持 `pending`，回执 `reason` 写「维护模式为 frozen，暂不部署」，并删除本次的 `drained` 与 `idle-wait` 标记，维护状态改由人工管理，解除冻结后重新计算等待起点；下一轮再读。首次进入等待时写 `self-deploy/<sha>.idle-wait` 标记（`<RFC3339Nano 开始时刻> <已回报的等待时长>`）记下等待起点。之后每轮巡检取锁，按上述规则再读维护模式：已变回 `running`（例如两轮之间人工 `deploy.sh` 退出时恢复）就重新 drain 并写 `drained` 标记，不重设等待起点；是 `frozen` 就按 frozen 规则处理。再检查一次 `writersActive`，为 false 才继续，不再等待 `sessionsActive`（活着的执行器与处置 Agent 运行在 driver 单元 cgroup 之外，重启后由新 serve 按心跳接管，排空期间到达派工点被拒后也会原地 Resume；人工 `deploy.sh` 仍等两者）；否则本轮放锁返回等待，下一轮再查，最多 1 小时（OF-580、OF-836）。空闲后、写 `deploy-intent` 前再核对一次维护模式，此时是 `frozen` 同样不部署。等待不占用调度循环：同一 serve 的其他仓库照常合并、部署、回收已有执行器与处置结果，status 快照照常刷新；drain 是全局维护状态，所有仓库的新认领与派工照旧被拒，本仓库合并队列仍等这次部署完成。版本并存的约束见 [CONTRACTS.md](CONTRACTS.md) 的「自部署期间的版本并存」。
3. 空闲后，账本写 `deployment.state=deploy-intent`。安装开始（第 6 步）后，serve 不会再次安装这个 SHA。
4. 把当前二进制备份到 `deploy-backups/self-<sha>/`。备份已存在时不覆盖。
5. 在 `self-deploy/<sha>` 建临时 worktree，检出 squash SHA，用 `go build -ldflags "-X main.version=<sha>"` 构建到 `<二进制>.new`。
6. 写 `self-deploy/<sha>.installing` 标记，用 `systemd-run --user --on-active=600` 起看守单元 `orca-factory-self-deploy-guard-<sha前12位>`，再用 rename 原子替换二进制。
7. 运行 `systemctl --user --no-block restart orca-factory-feishu-gateway orca-factory-driver`。两个单元同时重启，不保证先后；driver 单元停止时结束当前 serve。
8. 新 serve 读到 `deploy-intent` 后重新取锁，确认自身 `main.version` 等于 squash SHA，写 `smoke-intent`，跑 smoke（超时 5 分钟）。smoke 只判定版本、serve 已就绪（systemd 的 MainPID 是本进程）、已安装的 `orca-factory-feishu-gateway` 单元为 active（没有安装该单元时不判定）、doctor 能输出报告（配置能加载）、Orca 可达；doctor 的其他 fail 只记 WARN。通过后写 `smoke-passed` 标记，停掉看守单元，`maintenance resume`，写 `passed`，写 Done，放行下一 PR。

失败与崩溃：

- 第 2 步等待空闲超时：释放本次 `drained` 标记对应的 drain，恢复 `running`，回执保持 `pending`，不修改 `reruns` 或 `started_at`。把「超时时刻 + 已超时次数」写入本机 `<state root>/self-deploy/<sha>.idle-timeout`，格式为 `<RFC3339Nano 超时时刻> <已超时次数>`，时刻为 UTC，字段以一个空格分隔；重试以该 marker 计时，`selfDeployIdleRetry` 默认 15 分钟，到期前不重新 drain 或构建，serve 重启后仍有效。空闲等待成功后删除 marker。超时、`paused` 与 `passed` 都删除 `idle-wait` 标记，下一次等待重新计时。等待期间每 `selfDeployIdleReport`（默认 10 分钟）在既有 `reason` 字段回报「等待写入空闲，已等待 …（第 N 轮）」，超时写「等待写入空闲超时，已等待 …（第 N 轮）」；轮次使连续多轮的回执不会被去重。`reason` 仅供展示，不参与重试判定。等待中的进度回执写入失败只记 WARN，不中断等待。等待期间不构建、不暂停合并通道，也不转处置 Agent；原 FIFO 部署屏障仍保留。`retry-workflow` 授权的重装也遵守此规则。每轮巡检结束时还会检查一次全部 `idle-wait` 标记，起点超过 1 小时的走同一超时释放路径，因此仓库被拒、快照失败或票读不到时 drain 也会结束。这条路径不写回执；票重新读到后，`deploySelf` 按 `idle-timeout` 退避。测试见 `scheduler.TestSelfDeployDrainEndsWhenTicketUnread`。
- 排空的其他错误、第 4 到 6 步失败或超时后恢复维护模式失败：写 `paused`，resume，转处置 Agent。二进制未被替换，不重启。
- 第 7 步失败：从备份恢复二进制，写 `rolled-back` 标记，重启。恢复后的 serve 读到标记，写 `paused` 并 resume。
- 第 2 步中 serve 被杀：回执仍为 `pending`，新 serve 按 `idle-wait` 标记的起点继续等待，不重新计时。
- 第 3 到 5 步中 serve 被杀（含关机）：没有 `installing` 标记，说明安装从未开始。部署没有恢复记录时，新 serve 把账本写回 `pending`（`reruns` 加 1），下一轮从第 1 步重新排空、构建、安装、重启。车道不暂停。
- 第 6、7 步之间 serve 被杀：systemd 用新二进制重启 serve，照第 8 步继续。
- `--no-block` 返回后旧 serve 还在跑：它的版本不是 squash SHA 而磁盘是，只等待，不 smoke、不暂停。
- 第 8 步版本不符（磁盘也不符，例如人工 `deploy.sh` 在重启空档装了别的版本）：有 `installing` 标记，二进制状态不确定。写 `paused` 并 resume，不回滚。`installing` 标记在暂停时保留，`passed` 回执确认后删除，或账本回到 `pending`（`retry-workflow`）后写 `deploy-intent` 前删除，所以暂停回执丢失不会触发重装。有恢复记录（`retry-smoke` 或 `retry-workflow`）的部署版本不符时一律暂停，不看标记。
- 第 1 步判定当前 serve 已包含 squash SHA 后 smoke 失败：本次部署没有替换二进制，不回滚，写 `paused` 转处置 Agent。第 8 步 serve 版本不等于 squash SHA 但是其后代时同样照常 smoke，失败也只暂停、不回滚。
- 第 8 步 smoke 失败：停看守，从备份恢复二进制，写 `rolled-back` 标记（含原因），保持 draining 重启。恢复后的 serve 读到标记，写 `paused`、resume，交给处置 Agent，不再部署。失败的二进制在重启前不会认领票。
- smoke 通过但 resume 失败：写 `paused`（`smoke_passed` 仍为 false），转处置 Agent。
- smoke 中 serve 被杀（账本停在 `smoke-intent`）：新 serve 重新 smoke。
- 新二进制启动即崩或 10 分钟内没通过 smoke：看守单元最多等 7 分钟取得 `deploy.lock`，等不到只记日志退出。取得锁后确认仍无 `smoke-passed` 标记、且已安装二进制的 `version` 仍是 squash SHA，才换回备份、写 `self-deploy/<sha>.rolled-back`、重启两个单元。恢复后的 serve 读到标记，停看守、写 `paused`、resume 并删除标记。serve 的 smoke 与标记写入都在锁内，看守不会在 smoke 进行中换回旧二进制；人工 `deploy.sh` 装的版本不是 squash SHA，看守不会把它换掉。

处置 Agent 或人工按 `resume-deployment` 的既有动作处理暂停的部署。self 部署的 `retry-smoke` 回到 `deploy-intent`，只重跑第 8 步，不重新构建或安装；当前 driver 版本不包含 squash SHA 时会再次暂停。smoke 开始前暂停的（构建失败、版本不符）用 `retry-workflow` 重新安装：账本回到 `pending`，下一轮从第 1 步重做，保留第一次的备份。重装写入 `deploy-intent` 后、安装前再次被打断时暂停，可再次 `retry-workflow`。smoke 开始过、或上次恢复是 `retry-smoke` 的部署拒绝 `retry-workflow`（`retry-smoke` 会清除 smoke 开始标志，恢复记录仍保留）。人工已用 `deploy.sh` 部署并验证 smoke 后，可用已安装的 driver 执行 `confirm-passed`；当前 driver 版本必须包含部署 SHA，回滚后的旧版本会被拒绝。

## 调度范围（项目发现）

调度器不读 `driver.toml` 的仓库清单。它与飞书需求网关共用项目发现（`driver/internal/projects` 的 `Discover`，OF-42）：联立本机 Orca 仓库清单、飞书项目表与各仓库的流水线 check，得到可接管项目。规则如下（OF-43）：

本机 Orca 仓库清单中存在、但 `scripts/agent-gates/` 目录完全不存在的仓库，不接管的原因是「可接入」而不是「未装流水线」（OF-49）：这是从未接入过流水线的仓库，与「目录已存在但缺 `agent-graph.env`」或「已装但 check 失败」区分开，后两者仍各自保留原有原因。飞书需求助手的项目选择卡片据此在「暂不可用」之外单列一段「可接入」，列出这些仓库本机检出目录名与远端，提示「需审批人接入后可用」，每个仓库带一个「接入」按钮（OF-50，见下文“自动接入”）。流水线已安装、check 通过（或只是 OF-53 的 core 落后）但项目表行仍「启用」=false 的仓库，原因是「项目未启用」，卡片在「可接入」之外再单列一段「待启用」，每个仓库带一个「启用」按钮（OF-54，见下文“自动启用”）。

1. serve 启动时运行一次发现，成功后才开始调度（OF-137）。开机时 driver 可能比 Orca 先启动，所以首轮发现按失败类别处理：
   - 重试：Orca 返回 `runtime_unavailable`，或超时、网络、连接类瞬时故障。serve 不退出，按退避重试：从 5s 开始逐次翻倍，最长 60s。等待期间不读账本、不认领、不派工。依赖恢复后首轮发现成功，serve 照常进入调度。等待期间收到 SIGTERM 时 serve 立即正常退出。
   - 退出：飞书凭证缺失、飞书认证失败、飞书项目表无权限、Orca 二进制不存在或不可执行、Orca 返回 `unauthorized`/`authentication_required`/`runtime_access_denied`，以及项目配置错误等其他错误。这些失败不会自行恢复，serve 以 1 退出，错误写明依赖与原因类别，如 `initial project discovery failed: Feishu authentication_failed`。
   - 日志：同一依赖、同一原因只在首次和此后每满 10 分钟各写一条 WARN `project discovery waiting for dependency; scheduling not started`，字段 `dependency` 与 `reason` 只含依赖名和原因类别（如 `Orca runtime_unavailable`），不含凭证或原始响应。其余重试写 Debug。
   `install` 生成的 serve 与飞书需求网关单元带 `RestartSec=10s` 和 `[Unit]` 段的 `StartLimitIntervalSec=0`：进程反复崩溃时 systemd 每 10s 重启一次，不因启动次数上限停在 failed。
   gh 的 GitHub 凭证存在桌面 login keyring 中。机器重启后，需登录桌面会话解锁 keyring；解锁前 gh 读不到凭证，doctor 的 `credentials` 报 fail，watch 会就此发出告警。
2. serve 每 10 分钟重新发现一次。间隔不是每轮调度，因为每次发现都要读 Orca、飞书项目表并逐个运行 check。发现前先列 Orca 仓库，对工作区存在 `scripts/agent-gates/agent-graph.env` 的每个仓库执行 `git -C <path> fetch --quiet origin main`（单仓超时 30 秒）；fetch 失败时写一条 WARN `origin/main fetch failed`（带 `path` 与 `err`），沿用本机已有的 `origin/main`，不报错也不拒绝仓库。只有 `projectSource` 路径（`serve`、`serve --dry-run`、`prune-workspaces`）会在发现前 fetch；其余一次性命令（`projects --json`、`doctor`、`gear`、`onboard`、飞书需求网关、`selftest --live`、`driver config`）不 fetch，直接读本机已有的 `origin/main`。发现失败时保留上一次的项目集合，写一条 WARN。
3. 新加入的项目在下一次发现后开始领票。
4. 项目移出可接管集合后，调度器停止领取该项目的新票（决策日志原因为 `retired`）。该项目的在途执行器、处置 Agent、合并通道与部署屏障照常推进到结束，不中断、不重派。该项目不再有在途票后，调度器停止读取它。
   serve 启动时与每次重新发现时，项目不可接管、但其 `agent-graph.env` 可读且声明飞书账本（与 `resume-deployment` 同一判据，OF-44）时，调度器读取该项目的账本（OF-98）。账本中有 driver 拥有的在途票（执行器、合并通道、处置 Agent、部署屏障）时，该项目按 `retired` 跟踪，规则同上，并写一条 WARN `project not taken over but has in-flight tickets`，带 `path`、`reason` 与 `tickets`（票号）；该项目在跟踪期间不重复写。没有在途票时不跟踪。读取账本失败时，失败原因并入该项目的 `project not taken over` 原因，下次发现重试。
5. 发现结果中不接管的项目（含原因）变化时，每个项目写一条 WARN `project not taken over`，带 `path` 与 `reason`；结果不变不重复写。每次发现还写一条 INFO `projects discovered`，列出 `eligible` 与 `retired`；每轮调度的 `scheduler inspection` 摘要也带 `retired`。已接管项目的本机 origin 远端与 Orca 缓存的 canonicalKey 不再一致时（OF-56：登记后本机改了 origin，Orca 不会自动刷新），`projects --json` 的 `Eligible` 行上用 `RemoteMismatch` 标出规范化后的本机 origin，接管判定不受影响——这可能是有意的仓库迁移，由人决定是否处理；serve 对同一仓库的同一漂移只写一次 WARN `live remote drifted from Orca identity`，漂移恢复或变成另一个值时各重新评估一次。
6. 已接管项目 `origin/main` 上的 `agent-graph.env` 变更在合并后的下一次发现比较新旧配置生效（OF-45），主检出落后或工作区有未提交改动不影响读取，工作区改动不再热加载：账本身份键（`AGENT_ISSUE_BACKEND`、`AGENT_FEISHU_BASE`、`AGENT_FEISHU_PROJECT`、`AGENT_GH_REPO`）不变时，整条配置（含 `MaxInFlight`、`StaleHours`、`AGENT_SCOPE_AVOID` 等）热替换，写一条 INFO 列出变化的键名，不记值；账本身份键变化时保留旧配置继续运行，写一条 WARN 要求重启 serve 生效，同一变化只写一次。已冻结在合并交接、部署意图中的证据不受影响，继续按冻结值执行。
7. check 结果分三态（OF-53）。发现运行 `<factory_root>/bin/orca-factory check --ref origin/main <仓库路径>`，候选仓库的 `scripts/agent-gates/` 与 factory 的 `core/`（含历史与退役清单）两侧都按 `origin/main` 只读 git 对象，主检出落后或有未提交改动不影响结论；同步 PR 合并并 fetch 后，下一次发现不再报 BEHIND。退出 0 表示 core 副本一致。退出 3 表示 core 落后：每个与当前 `core/` 不一致的文件都等于 factory git 历史中该路径的某个已提交版本，或是 core 新增而副本缺失，或是 core 已删除而副本仍等于某个已提交版本（`update` 删除它），`check` 对这些文件输出 `check: BEHIND   <文件>`。其他非零退出（core 已删除但被改过的文件、遗留占位、缺项目文件等）判为「check 失败」，不接管；退出 1 且除 `ok`、`BEHIND` 外全部问题是 core 文件的 `DIFFERS`/`OVERRIDDEN` 时，原因为「core 副本被本地修改」，`projects --json` 的 `Rejected` 行用 `CoreModified` 列出文件，同样不接管（`TestDiscoverCoreModifiedReason`）。core 落后的项目仍可接管，`projects --json` 的 `CoreBehind` 列出落后文件；落后文件集合变化时每个项目写一条 WARN `project core behind`，不变不重复写。check 通过但 `agent-graph.env` 读取失败（包括值在单引号外含 `$`）时，不接管原因为「配置无效：<错误>」；错误点名键名，不含值。
8. serve 对 core 落后的已接管项目自动开同步 PR（OF-53）。每次发现都执行，以下判定保证同一 factory 版本只开一次：
   1. 取 factory 检出的短 SHA，分支名为 `chore/orca-factory-core-sync-<短SHA>`。
   2. 该仓库 origin 已有这个分支，或本仓库自己（非 fork，head 仓库即目标仓库）的该分支已有未合并 PR，则跳过。本仓库其他 `chore/orca-factory-core-sync-` 开头的未合并 PR 属于旧 factory 版本，先按 PR 编号 `gh pr close --delete-branch` 关闭再继续。fork 开的同名 PR 既不算已存在，也不会被关闭（OF-120：无人合并时旧同步 PR 不再让项目永远停在旧 core）。
   3. 在 `~/.cache/orca-factory/core-sync/<远端键>/` 以 origin/main 建分离头 worktree，运行 `<factory_root>/bin/orca-factory update`，只 `git add scripts/agent-gates`。没有改动则跳过（origin/main 已同步）。
   4. 提交、push 该分支、`gh pr create`。
   5. 第 2 步发现当前版本的同步分支已存在时，先用 `gh pr list --head <分支> --state all` 查本仓库该分支的 PR；一个都没有（分支已推送但当初 `gh pr create` 失败）就补建 PR（OF-159），补建失败写 WARN `core sync failed`，同一原因只写一次，下一次发现重试。随后 driver 尝试自动合并该 PR（OF-133）。以下条件全部满足才执行 `gh pr merge --squash --match-head-commit <head>`，合并后回读 state 必须为 `MERGED`：
      1. PR 来自本仓库：`isCrossRepository` 为 false，且 `headRepositoryOwner`/`headRepository` 等于目标仓库。gh 只按分支名匹配 PR，fork 可以开同名分支。
      2. PR 的 head 分支正是当前 factory 版本的 `chore/orca-factory-core-sync-<短SHA>`，state 为 `OPEN`。
      3. PR 改动的所有文件都在 `scripts/agent-gates/` 下。`gh pr view --json files` 最多返回 100 个文件，取到的文件数达到 100，或不等于 `changedFiles`，都不合并。
      4. `mergeable` 为 `MERGEABLE`。
      5. `gh pr checks --required` 至少返回一项，且每一项都是 `pass`。基线分支没有必需检查时，改看该 PR 的全部检查：至少一项，每一项是 `pass` 或 `skipping`（OF-168）。检查仍在运行时记「core sync 等待 CI」，下一轮再判；检查失败或没有任何检查都不算通过。

      第 1 条核对过后，检查、合并与回读都按 PR 编号进行。任一条件不满足就不合并，写 WARN `core sync failed` 说明原因，下一次发现重试；同一项目、同一 PR、同一原因只写一次 WARN，原因变化或合并成功后重新计。PR 已是 `MERGED` 时直接返回，不报错。
   6. 删除本地 worktree。失败只写 WARN `core sync failed`，下一次发现重试。
9. serve 对因「core 副本被本地修改」被拒绝的仓库自动开恢复 PR（OF-771），每次发现调用一次，仓库保持拒绝接管状态直到人合并该 PR（之后 check 一致或只是落后，按现有规则接管与同步）。driver 从不自动合并、从不关闭恢复 PR，也不执行 `gh pr view`、`gh pr checks`、`gh pr merge`、`gh pr close`。执行顺序：
   1. 取 factory 检出的短 SHA，分支名为 `chore/orca-factory-core-restore-<短SHA>`。
   2. `gh pr list --state open` 中已有本仓库（非 fork，head 仓库即目标仓库）任意 factory 版本的 `chore/orca-factory-core-restore-` 未合并 PR，则直接返回，不关闭旧 PR。
   3. `gh pr list --head <分支> --state all` 中已有本仓库该分支的 PR（任何状态，含人工关闭），则直接返回。
   4. `git ls-remote --heads origin <分支>` 为空时，在 `~/.cache/orca-factory/core-restore/<远端键>/` 以 `origin/main` 建分离头 worktree，运行 `<factory_root>/bin/orca-factory update`，只 `git add -- scripts/agent-gates`，无改动（`origin/main` 已一致）则返回；有改动则提交 `chore: 恢复 orca-factory core 到 <短SHA>` 并推送到该分支，随后删除本地 worktree。远端分支已存在时跳过本步（OF-159：推送成功但当初建 PR 失败）。
   5. `git fetch --quiet origin refs/heads/<分支>`，再 `git show --numstat --format= FETCH_HEAD` 统计每个改动文件的新增与删除行数。
   6. `gh pr create --head <分支> --base main` 开恢复 PR，标题为 `chore: 恢复 orca-factory core 到 <短SHA>`。正文列出被本地修改的 core 文件名、每文件一行 ``- `<路径>` +<新增> -<删除>``（不含 diff 内容）、原句「driver 不会自动合并本 PR」及处理办法（改动是有意的则关闭本 PR 并把项目差异移到 `gate.project.sh`、`agent-graph.env` 或 `local-*.md` 覆盖层；合并后下一次发现重新接管）。失败写 WARN `core restore failed`，同一仓库同一原因只报一次，不改变接管判定、不中断本次发现。
10. serve 每次发现后，把每个已接管项目自己的检出快进到 origin/main（OF-121）：只在检出位于 `main` 且无已跟踪改动时 `git merge --ff-only`，否则写 WARN `checkout not fast-forwarded` 并保持原样。处置 Agent 的角色文件读这个检出，过期检出会让已合并的角色改动不生效。

人工核对用 `orca-factory-driver projects --json`：它运行同一发现函数，结果即调度器下一次发现得到的接管集合。`serve --dry-run` 先打印 `project eligible` / `project rejected` 行，再推演一轮。`resolve` 读取当前目录仓库的 `agent-graph.env`；`selftest --live` 运行一次发现。`resume-deployment` 不运行发现（OF-44）：它不联立飞书项目表、不跑流水线 check，而是直接枚举本机 Orca 仓库清单中每个 `agent-graph.env` 可读且声明飞书账本（`AGENT_ISSUE_BACKEND=feishu` 且 `AGENT_FEISHU_BASE` 非空）的仓库。项目移出可接管集合后（未启用、项目表无对应行、check 变红等任意原因），只要其 `agent-graph.env` 还在且声明飞书账本，`resume-deployment` 仍能找到并处置其部署屏障，不必先恢复项目表启用状态。

### 自动接入

`orca-factory-driver onboard [--repo <本机检出路径>] [--dry-run]` 是接入终端向导（OF-197）。阶段只从外部事实推导（项目表行、origin/main、`gh pr list` 回读、本机 worktree/分支现场、接入锁），不写进度文件；中断后重跑同一命令，从第一个未完成阶段续接。无参数进入向导选单，列出发现结果中「可接入」与「项目未启用」的仓库；`--repo` 跳过选单。`--repo --dry-run` 保持打印 JSON 计划与 `preflight` 数组（OF-52）：步骤、worktree 路径、编号前缀、`agent-graph.env` 默认值、`pending` 键与全部检查结果，任一失败以非 0 退出。

向导每轮观察后按序判定阶段（先命中先生效）：行已启用 → 完成；锁被占 → 受阻；origin/main 已有 `agent-graph.env` 但项目表没有行 → 受阻；已安装 → 启用；PR OPEN → 等待合并；PR MERGED 但 origin/main 没有 env → 受阻；PR CLOSED 且本地 `feat/agent-graph` 仍指向该 PR 的 head → 受阻；现场是本机自己的接入 worktree（`feat/agent-graph` 且与主检出同一 git 目录）→ 续接；现场干净 → 开始接入；其余 → 受阻并列出残留与补法。已关闭的 PR 只挡它自己留下的分支：现场干净时重跑会开新 PR；之后的会话没开出 PR 时，按「Agent 已结束」提示续接（OF-199）。发现原因不参与路由：合并后主检出未快进时发现仍报「可接入」，向导照样进入启用阶段。

```mermaid
flowchart LR
    A[observe：项目表行/origin/main/PR 回读/现场/锁] --> V[deriveStage 纯推导]
    V -- 开始/续接 --> P[接入前置检查 7 项<br/>FAIL 修好回车重查，q 退出]
    P --> S[session：锁→写行→worktree（续接跳过）<br/>交互式 Claude Code，/exit 返回]
    S --> A
    V -- 等待合并 --> W[打印 PR 链接<br/>回车重查；q 退出并提示从启用续接]
    V -- 启用 --> E[enabler.run：合并复核→快进→check→启用→清理]
    E --> A
    V -- 完成 --> D0[退出 0]
    V -- 受阻 --> D1[打印原因与补法，退出 1]
```

- 接入前置检查（OF-52）在写任何东西之前，对每个确定性判断给出 `name`/`ok`/`detail`，`--dry-run` 和真实执行跑同一套：（a）本机工具，复用 `<factory_root>/bin/orca-factory doctor --json` 核对 orca 运行中、gh 已登录、git、jq 存在，并用 `resolveClaude` 核对 claude 可解析；（b）factory 自身，在 `factory_root` 跑 `scripts/agent-gates/install.sh --dry-run` 要求退出 0；（c）目标仓库，`gh api repos/<owner>/<repo>` 的 `permissions.push` 为 true、`git ls-remote origin main` 成功，且 `git -C <仓库> remote get-url origin` 规范化（去协议、凭据、`.git` 后缀，OF-56）后与发现阶段读到的 Orca canonicalKey 一致——不一致时该项失败，`detail` 给出两个规范化后的值与补法（重启 Orca 或在 Orca 中重新登记该仓库），从不回显原始 URL；（d）现场，接入 worktree 路径与 `feat/agent-graph` 分支（本地与远端）都不存在、接入锁空闲，向导续接时本机自己的 worktree 加本地分支例外；（e）账本，由已经成功算出的接入计划直接证明（计算该计划本身就已读过飞书项目表并算出不冲突的编号前缀，账本不可读会在这之前就失败，不会走到这里）；（f）服务环境（OF-131），从 `systemctl --user show -p Environment orca-factory-driver.service` 读出合并 drop-in 后的 `PATH` 与 `AGENT_ORCA_BIN`，要求 go、gh、git 能在 `PATH` 中找到；orca 与 driver 的 `runx.OrcaPath` 一致，服务设置了 `AGENT_ORCA_BIN` 时要求该路径可执行，未设置时才在 `PATH` 中查找。缺失时列出工具名或 `AGENT_ORCA_BIN` 路径并建议在 drop-in 中修正；systemctl 不存在或连不上 systemd user 实例时如实报告原因，并建议在该用户的登录会话中运行或确认 `XDG_RUNTIME_DIR` 与 `loginctl enable-linger`；（g）分支保护（OF-131），同时读 `gh api repos/<owner>/<repo>/branches/main`（经典分支保护的 `required_status_checks.contexts`）与 `gh api repos/<owner>/<repo>/rules/branches/main`（Ruleset 的 `required_status_checks` 规则），任一来源提供非空必需检查即通过（合并通道只在非空检查集全部成功后 squash）；都没有时失败，修复建议同时给出分支保护与 Ruleset 两种做法。两个端点只需读权限，不改仓库设置。`--dry-run` 的 JSON 带全部 7 项结果，任一失败即退出非 0；真实执行（向导接入会话与卡片「接入」按钮）任一失败都不写项目表行、不建 worktree、不启动 Agent。检查输出只给键名、布尔值与命令退出码，不回显凭据或环境变量值；唯一例外是服务环境项会给出 `AGENT_ORCA_BIN` 指向的工具路径。
- 锁文件 `<state root>/onboard/<远端，/ 换成 _>.lock`（state root 默认 `~/.local/state/orca-factory`）跨进程互斥：命令行与网关按钮对同一仓库同时只有一个接入，其余拒绝“已有进行中的接入”。
- worktree 在 `<用户缓存目录>/orca-factory/onboard/<远端键>/worktree`，分支 `feat/agent-graph` 基于 `origin/main`；该路径由 `onboardWorktree` 单一来源给出，接入、启用清理与续接判定读同一公式。现场前置检查已确认该目录与分支都不存在（向导续接阶段例外：本机自己的 worktree 加本地分支算「ours」，可续接）；启用成功后 driver 会清理这次接入自己创建的现场，见下文“自动启用”。向导的 agent 阶段结束但 gh 没有读到打开或已合并的 PR 时，worktree 保留、以退出码 1 结束并提示重跑续接，不自动重开 agent。
- 接入 Agent 的参数与环境只由 `onboardAgentArgs`、`onboardAgentEnv` 构造，两种模式共用：角色 `scripts/agent-gates/roles/onboard.md`（`factory_root` 中的安装副本），档位取 factory 的 `AGENT_ROLE_INTAKE`，未设时取 `AGENT_TIER_STRONG`；主选不是 claude 时取 `AGENT_ROLE_INTAKE_FALLBACK` 中第一个 claude 候选，没有则接入失败。工具限 `Bash,Read,Edit,Write,Grep,Glob`，`--restricted` 把文件工具限在 worktree 内，`--add-dir <factory_root>` 把 factory 根目录也加进文件工具的范围（读写都放开，用于读 factory 的手册），`--settings` 拒绝读凭据目录、`env`/`printenv`、`git stash`、force push、push main 与 `gh pr merge`。进程环境只有 `HOME`、`PATH`，以及存在时的 `XDG_RUNTIME_DIR`、`DBUS_SESSION_BUS_ADDRESS`（gh 从系统 keyring 读已有登录用）；不传飞书应用凭据或其他 token。
- 向导的接入会话是交互式 Claude Code（OF-201）。启动消息含「交互模式」：Agent 先只读调研，再用 AskUserQuestion 请人确认推导出的命令、lane glob 与四个待确认键。工具另加 `AskUserQuestion`，权限模式为 `default`（`dontAsk` 会拒绝 AskUserQuestion）；环境另加 `TERM`、`LANG`，以及存在时的 `LC_ALL`、`COLORTERM`。claude 是 driver 的前台子进程，继承终端，不设超时，driver 持接入锁等它退出。会话期间 driver 不因 SIGINT、SIGQUIT、SIGHUP 退出（终端已把它们送给 claude）；SIGTERM 转发给 claude，10 秒后仍未退出就 kill；claude 死于信号时 driver 执行 `stty sane`。driver 收到过 SIGTERM 或 SIGHUP 时，claude 退出后向导不回读 PR，直接以退出码 1 结束并提示重跑续接。stdin 不是终端时，向导拒绝进入接入会话，以退出码 1 结束并提示无人值守接入用飞书卡片。全新 worktree 首次进入会弹出信任目录对话框，默认选中「No, exit」：按 ↓ 选 Yes 再回车。开出 PR 后输入 `/exit` 回到向导；向导只认 gh 回读的 PR。
- 卡片路径仍是无人值守的 `claude -p --output-format json`，权限模式 `dontAsk`，最长 2h。Agent 最终回复须含 `https://github.com/<AGENT_GH_REPO>/pull/<号>`；没有则判失败，错误信息附 Agent 最终说明。项目表行在启动 Agent 之前由 driver 经 factory 的飞书账本写入（名称=检出目录名、仓库远端、编号前缀、启用=false），Agent 不写飞书。编号前缀取目录名各词首字母（单词取前两字母），与项目表已有前缀冲突时加数字后缀。同远端同前缀的行已存在时视为已写入；远端或前缀被别的行占用时报错。
- 接入 PR 合并后，下一次发现把该仓库判为「项目未启用」（待启用），可在项目表手动勾选「启用」，也可在卡片或下方“已接入”完成回复上点“启用”按钮（OF-54，见“自动启用”），或重跑向导进入启用阶段（与 `enable --repo` 同一套校验，OF-195）。发现读的是本机检出：检出还停在合并前时，该仓库仍显示「可接入」，但向导按 origin/main 与 PR 的事实路由到启用阶段，不受发现原因影响。

需求助手卡片的「接入」按钮走 `onboarder.run`，其中锁、写行、worktree 与 Agent 这一段（`session`）与向导共用：只有 `AGENT_FEISHU_APPROVERS` 中的人点击生效，其他人得到 toast“只有审批人可以接入”；生效后网关在话题回复“开始接入 <仓库>”，完成后回复一张接入完成卡片，带 PR 链接、项目表行与同一个“启用”按钮（OF-54），失败时回复原因。网关路径不设 `Resume`，本机留下的 worktree 照旧判为残留，git 探测失败时该项直接失败。网关只在 `driver.toml` 配置了 `factory_root` 时开启按钮；无人值守接入只保留卡片这一条路径。

### 自动启用

接入 PR 合并后，项目表行仍是 `启用=false`；流水线已安装、本仓库自己的 check 通过（或只是 OF-53 的 core 落后）时，该仓库在下一次发现中被判为「项目未启用」，出现在需求助手卡片的「待启用」段与 OF-50 接入完成卡片上，各带一个「启用」按钮。只有 `AGENT_FEISHU_APPROVERS` 中的人点击生效，其他人得到 toast“只有审批人可以启用”。

```mermaid
flowchart LR
    A[点击“启用”] --> B{审批人？}
    B -- 否 --> X[toast 拒绝]
    B -- 是 --> C[toast 受理，后台校验]
    A2[enable --repo 命令] --> D
    C --> D[git fetch + ls-tree origin/main<br/>agent-graph.env 是否已合并]
    D -- 未合并 --> F1[回复/stderr 失败原因，不写表]
    D -- 已合并 --> D2[快进本机检出到 origin/main<br/>须在 main 且无已跟踪改动]
    D2 -- 失败 --> F3[回复/stderr 未快进原因，不写表]
    D2 -- 成功 --> E[本仓库 check]
    E -- 失败 --> F2[回复/stderr 失败原因，不写表]
    E -- 通过/core 落后 --> G[driver 经 factory 飞书账本把该行 启用 改为 true<br/>并写一条事件记录操作者与时间]
    G --> G2[清理接入 worktree 与可删除的本地<br/>feat/agent-graph 分支，失败不影响启用]
    G2 --> H[话题回复“已启用 前缀 名称，下次项目发现后接管”<br/>清理有残留时附带原因]
```

点击按钮不依赖卡片渲染时的判定：按钮本身携带目标仓库的本机检出路径、远端、编号前缀与名称，生效前总是重新校验“接入 PR 已合并”（目标仓库 `origin/main` 上存在 `scripts/agent-gates/agent-graph.env`，用 `git ls-tree` 读取，不依赖本机检出当前所在分支）与“本仓库 check 通过”；任一条件不满足都只回复具体原因，不写项目表。两项校验之间（OF-195），driver 先把本机检出快进到刚 fetch 的 `origin/main`（要求检出在 `main` 分支且无已跟踪改动，否则报“未快进”并放弃，不写项目表）；随后的 check 读刚 fetch 的 `origin/main`（`check --ref origin/main`），不读本机检出工作区。两项校验都通过时，driver 经 factory 的飞书账本把该行 `启用` 改为 `true`，并在飞书「事件」表写一条记录（不关联任何票据），正文含操作者 open_id 与 RFC3339 时间。已经是 `启用=true` 的行再次点击直接复用现值，不重复写表或事件，保证重复点击幂等。不提供“停用”按钮；停用仍只能在项目表手动取消勾选。

同一套校验也可从命令行驱动（OF-195）：`orca-factory-driver enable --repo <本机检出路径>`。命令先在 Orca 仓库清单中按路径匹配该仓库取其 canonicalKey（不用项目发现：发现读的正是这份尚未快进的检出，会把要启用的仓库本身拒掉），随后与按钮完全相同地复核合并、快进、check、写表与清理；成功把结果 JSON 输出到 stdout，失败原因写 stderr 并以非 0 退出。

启用成功后，driver 清理这次接入自己创建的现场（OF-57）：`git worktree remove` 接入 worktree（`<用户缓存目录>/orca-factory/onboard/<远端键>/worktree`）；本地 `feat/agent-graph` 分支已合入刚 fetch 过的 `origin/main`（`git merge-base --is-ancestor`）时，或其远端分支已不存在时（squash 合并场景，`git ls-remote --exit-code --heads origin feat/agent-graph` 查不到任何引用），用 `git branch -D` 删除该本地分支；分支尚未合入且远端分支仍存在时保留，不强删。清理只认这一个 worktree 路径与 `feat/agent-graph` 这一个分支名，目标仓库里其他 worktree 与分支一律不动，也从不删除远端分支（删除远端分支是人在 GitHub 上合并 PR 时的选择）。清理失败（如 worktree 里有未提交改动）不影响启用结果：回复在“已启用 ...”后面追加一句，注明残留路径与失败原因，由人核对后清理或重试。该清理只在经由「启用」按钮或 `enable` 命令这两条路径触发；直接在飞书项目表手动勾选「启用」不会执行这一步。

## 启动检查

- `~/.local/bin/orca-factory-driver status --json`：读取观察缓存并输出调度器状态快照，不修改任何状态；结果只是观察，不证明服务进程存活。
- `~/.local/bin/orca-factory-driver serve --dry-run`：按真实配置运行一次调度推演，不合并、不写回、不 fetch。
- `~/.local/bin/orca-factory-driver config [--json]`（OF-204）：只读，列出各接管仓库的角色模型与路由、`driver.toml` 调度参数、服务环境与工具路径，每项标来源；`driver.toml` 中不生效的键记在 `problems`。`driver.env` 只列键名，不输出值。JSON 形状见 [CONTRACTS.md](CONTRACTS.md) 的「driver config 快照」。
- `~/.local/bin/orca-factory-driver doctor [--json]`（OF-127）：运行态健康自检；模型探测会写本地可用性登记，不改模型配置或派工选择。doctor 不做 fetch，`origin/main` 只和最后一次 fetch 一样新；`version` 与 `checkouts` 的 details 给出 `origin/main` 的提交时间和 `FETCH_HEAD` 的修改时间，调用方据此判断数据是否新鲜。driver watch（OF-128）每 30 分钟执行相同的检查，也写入实际探测到的模型状态。

  | 状态 | 含义 | 退出码 |
  | --- | --- | --- |
  | `ok` | 检查通过 | 不影响 |
  | `warn` | 有异常，但属于部署中、刚合并、历史遗留等会自行消失或无法清除的情况，暂不需要处理 | 不影响 |
  | `unknown` | 依赖不可达（服务进程、Orca、飞书、gh、git 命令失败），无法判断；同时列入 `errors` | 不影响 |
  | `fail` | 确认存在需要处理的问题 | 任一项为 `fail` 时退出 1 |

  | 检查项 | 数据来源 | 判定 |
  | --- | --- | --- |
  | `service_path` | 运行中服务进程的 `/proc/<MainPID>/environ` 中的 PATH | 缺 go、gh、git、orca 之一，或登记的 agent CLI 一个都找不到：fail |
  | `version` | `scheduler.log`（含轮转）最近一条 serve 启动记录的 version；factory 本地 `origin/main` 及其提交时间 | 不一致：维护状态不是 `running`，或 `origin/main` 最新提交不到 60 分钟时 warn，否则 fail |
  | `maintenance` | `maintenance.json` 的 mode 与 updatedAt | 不是 `running`：updatedAt 在 60 分钟内 warn，否则 fail |
  | `checkouts` | 每个已接管项目检出的分支、未提交改动、落后 `origin/main` 的提交数、`FETCH_HEAD` 修改时间 | 不在 main：warn，不计算落后数；在 main 且落后：warn，最后一次 fetch 早于 30 分钟（或从未 fetch）时 fail；不干净：warn |
  | `sync_prs` | 每个项目 `gh pr list` 中未合并的 core 同步 PR、创建时间、版本落后 factory `origin/main` 的提交数 | 存活超过 24 小时：fail；否则 warn |
  | `ledger` | 在途票（In Progress）的评论数、空正文数、最长正文与 9 万字上限的距离；飞书后端每个 Base 的「事件」表是否已到 18000、19500、20000 行（按 offset 读一行探测，`details` 的 `event_rows_at_least` 为达到的最高档位，未达 18000 为 0，`event_row_limit` 为 20000） | 距离不足上限 10%：fail；有空正文（历史遗留）：warn。「事件」表至少 18000 行：warn；至少 19500 行：fail；满 20000 行：fail，此时新事件全部写入失败。处理办法是归档已关闭票的事件，腾出行数；doctor 不自动归档 |
  | `launches` | 状态根目录下近 30 分钟有写入的 `launch-*.log` 中的 start 与非零 exit 记录；`err` 含 `maintenance refused`、`deferred`、`recovery evidence changed` 的延后类退出不算失败 | 同票失败 3 次以上：fail；启动 3 次以上或有失败：warn |
  | `automation_refusals` | 状态根目录下 `automations-refused/` 中调度器写的拒绝缓存：文件名为仓库路径 sha256 的前 16 位 hex，字段 `Error`、`ExpiresAt`；按已接管项目路径反查仓库，查不到写「未知仓库」，项目发现失败也照常检查 | 有 `ExpiresAt` 未过期的文件：fail，原因列出仓库、错误与到期时间，`details` 给每项的 `cache` 路径；读不了、解析失败或已过期的文件跳过；目录读取失败：unknown。到期后调度器自动重读，Orca 已恢复时移走 `cache` 文件即可立即放行 |
  | `models` | 各仓库角色使用的模型端点，以及 worker 在 correction 上限内可达的档位 | 档位或代理配置无效、缺默认 worker、主 reviewer 或 intake，或某角色全部候选冷却，均为 `fail`。各角色的 `_FALLBACK` 兜底候选也探测并计入可重试判定，主选冷却但兜底可用为 `warn`。各角色仍可重试但有候选冷却时为 `warn`。其余未确认的状态（含 `unsupported_agent`）为 `unknown`。 |
  | `credentials` | 服务环境中 `AGENT_FEISHU_APP_ID`、`AGENT_FEISHU_APP_SECRET` 是否非空；`gh auth status` 的结果；gh 报 token invalid 时对 `api.github.com` 的无认证请求 | 缺变量：fail；gh 报 token invalid 且 GitHub 可达（任何 HTTP 响应，含 403 限流）：fail，原因为凭证不可读（keyring 可能未解锁）；gh 其他失败或 GitHub 不可达：unknown |
  | `profiles` | 每次运行现读的 `~/.config/orca-factory/profiles.toml`，不经进程缓存 | 文件无效或读不了：fail，原因为加载错误原文；有效或不存在：ok |

  `--json` 的形状与 `bin/orca-factory doctor --json` 一致：顶层 `checks` 按检查项名字给出 `{status, reason, details}`，`errors` 是字符串数组，列出无法执行的探针。`status` 取值为 `ok`、`warn`、`unknown`、`fail`，消费方遇到未知取值时应按 `unknown` 处理。飞书接口能否认证由 `ledger` 实际读账本证明。输出包含仓库、角色、模型引用、固定原因码，以及变量名、布尔值、计数、时间和命令退出码，不含凭证值和外部命令的原始输出。driver watch（OF-128）读取这个结构，字段只增不改。
- `orca-factory-driver doctor --bootstrap [--json]`（OF-173）：空机器的前提检查，只读，不安装任何东西。在 orca-factory 仓库根运行，Go 版本要求取自 `driver/go.mod`。不依赖服务已安装或 driver.toml 已存在。每项除 `status`、`reason` 外给出 `fix`：一条可直接执行的修法命令，或需要人做的动作。`status` 在 doctor 的取值外另有 `human`，表示只有人能完成（登录、凭证、桌面端安装）。任一项为 `fail` 或 `human` 时退出 1。

  | 检查项 | 判定 |
  | --- | --- |
  | `go` | PATH 中没有 go，或 `go version` 低于 go.mod 的 `go` 指令：fail，修法下载 go.mod `toolchain` 版本 |
  | `gh`、`git`、`jq`、`claude` | 不在 PATH：fail |
  | `gh_auth` | `gh auth status` 退出 0：ok；未登录或 keyring 未解锁（gh 报 token invalid）：human；其他失败：unknown |
  | `systemd_user` | `systemctl --user show --property=SystemState` 失败（连不上用户实例）：fail |
  | `linger` | `loginctl show-user` 的 Linger 不是 `yes` 或查不到用户：fail，修法 `loginctl enable-linger "$USER"` |
  | `orca` | 没有 orca、`orca status --json` 失败或运行时未就绪：human |
  | `model_proxy` | driver.env（优先）或当前环境配置了 `ANTHROPIC_BASE_URL` 且无 HTTP 响应：fail；未配置：ok |
  | `driver_env` | `~/.config/orca-factory/driver.env` 缺少或空着 `AGENT_FEISHU_APP_ID`、`AGENT_FEISHU_APP_SECRET`：human，只列变量名 |
  | `driver_toml` | 没有 driver.toml、无效或未设置 `factory_root`：fail |
- `~/.local/bin/orca-factory-driver watch [--dry-run]`（OF-128）：无人值守巡检。每次运行在进程内跑一遍 doctor，按检查项更新状态根目录下的 `watch.json`（每项的上次状态、连续 fail 次数、本轮 fail 开始时间、上次告警成功时间），只做告警与记录状态，不修复、不合并、不部署、不重启、不建票。
  - 只有 `fail` 计数：同一检查项连续 2 次运行为 `fail` 才告警，过滤部署时的短暂异常；任何非 `fail` 结果清零连续次数。
  - 不建票，只告警，24 小时重复提醒：同一检查项持续 `fail` 时，距上次告警满 24 小时再提醒一次，正文写明「持续 N 小时」。只告警一次就沉默，持续的问题容易被遗忘。
  - 该项回到 `ok` 才清除告警记录，之后再次连续 2 次 `fail` 立即重新告警。`warn` 与 `unknown` 不证明问题消失，不清除告警记录。
  - 去重键是检查项名，不是原因文本：原因含每轮变化的计数。
  - 告警走机器配置的飞书通知（`AGENT_FEISHU_NOTIFY_CHAT` 与应用凭证，与票据通知相同），正文只含主机名、检查项名、连续次数和 doctor 的 `reason`，不含 `details` 与凭证值。通知频道未配置时退出 1，不消耗告警。
  - 发送成功后才记录告警时间：发送失败时该项保持待告警，退出 1，下次运行重发。`watch.json` 用临时文件加 rename 原子写入。
  - `watch.json` 无法解析时改名为 `watch.json.corrupt-<时间>` 留作证据，写一条 WARN 日志，再以空状态继续，巡检不因坏文件停摆。
  - 运行时对状态根目录下的 `watch.lock` 加 flock。手工运行与 timer 重叠时，后到的一次写一条日志后跳过，退出 0，不重复告警。
  - 不建票的理由：doctor 的 `fail` 是运行态问题（未部署、维护卡住、检出落后、同步 PR 未合并等），写不出在 main 上因断言失败变红的 `CHECK`，也定不出代码 `SCOPE`；派给 worker 会把运维问题变成代码改动。
  - `--dry-run` 跑同一遍 doctor 并打印将要发出的告警，无需配置通知频道。它跳过告警发送、`watch.json` 写入和模型登记写入。
  - `install` 写入 `orca-factory-driver-watch.service`（oneshot）与 `orca-factory-driver-watch.timer`（`OnCalendar=*:0/30`、`RandomizedDelaySec=5min`、`Persistent=true`），并把 `orca-factory-driver-watch.service.d` 软链到 `orca-factory-driver.service.d`，两者共用同一组 drop-in。该路径已存在且不是指向 serve drop-in 的软链时，安装失败，需人工移开。共享目录 `orca-factory-driver.service.d` 只能放 `[Service]` 下的两类指令：环境类 `Environment`、`EnvironmentFile`，资源限制类 `Slice`、`MemoryAccounting`、`MemoryLow`、`OOMScoreAdjust`、`ManagedOOMPreference`。这些指令同时作用到 serve 和 watch；`ExecStart`、`Restart` 这类指令会改变 watch 的行为，所以不允许。`install`（含 `--dry-run`）检查其中每个 `.conf`，发现其他指令（含未知指令）时报错退出并写明文件名和指令名，不改动、不删除任何文件；这类指令应放到不共享的 drop-in。`install` 会 `systemctl --user enable` 这个 timer，但不启动它；需要立即生效时运行 `systemctl --user start orca-factory-driver-watch.timer`。

## Orca 看板

每张票的 worktree 在 Orca workspace 看板上有一张卡片，driver 在阶段变化时更新它：执行器转移、转处置、合并通道的等待/correction/转处置、部署屏障暂停、处置 Agent 派工与结论、合并完成。卡片显示 `<票号> <标题>`，GitHub 模式下链接 Issue 与 PR；评论为 `driver: <阶段>[ · 原因]` 加一行 `issue: <票号>`，prune 依赖这一行把 worktree 对回票。

看板每个 driver 阶段一列，列名即阶段名：

| 列 id | 列名 | 说明 |
| --- | --- | --- |
| `in-progress` | 手动工作区 | Orca 默认列，放非 driver 的 worktree；driver 不写 |
| `driver-unclaimed` | 待领 | 归属释放后仍保留 worktree 的票 |
| `driver-worker` | worker 运行中 | worker 在独立 worktree 中实现；worker 启动回执不带路径，driver 观察到 worktree 后才写卡片 |
| `driver-branch-check` | 分支检查 | |
| `driver-gate` | gate | |
| `driver-review` | 审查 | |
| `driver-correction` | 写 correction | 含合并通道要求的 correction |
| `driver-open-pr` | 开 PR | |
| `driver-merge-queue` | 排队合并 | 含合并通道等待 |
| `driver-resolver` | Agent处置（未读红点） | 含部署屏障暂停、执行器转处置 |
| `driver-await-human` | 等人批 | 历史回执中的“转人”也在此列 |
| `completed` | 已合并 | Orca 默认 Done 列；也放被处置 Agent 接替的旧 worktree |

`bin/orca-factory board-columns` 写入本机 Orca 客户端配置（`ORCA_DATA_FILE` 可指定 profile 文件）：列定义存在各客户端自己的 profile 中，不随服务端同步，因此每台打开该看板的 Orca 客户端（包括连接本机的远程客户端）都要各自执行一次。命令先备份，删除 `todo`、`in-review` 和旧的 `agent-*` 列，并把仍在这些列的卡片移到“手动工作区”。运行中的 Orca 把设置留在内存并写回文件，所以写入前必须停止 Orca 应用与 `orca serve`（终端 daemon 可以保留），命令检测到 Orca 进程时拒绝写入。Orca 以同目录的 `profile-state.db`（SQLite）为权威、JSON 只是副本，直接改 JSON 会让 Orca 拒绝启动；因此存在该数据库时，命令写完会执行 `orca profile state rollback --current-json`（`ORCA_CLI_COMMAND` 可指定 CLI，默认 `orca-ide`），由 Orca 归档旧数据库并在下次启动时导入 JSON。写完再启动 Orca，`--check` 只读核对。旧定时 coordinator 链路会写 `in-review`，不要在运行该链路的机器上执行此命令。Orca 接受未配置的列 id 而不报错；缺列的客户端把这些卡片显示在默认的 in progress 列，服务端记录的阶段仍然正确，可用 `orca-ide worktree list --json` 核对。看板只是镜像：拖动卡片不改变票状态，下一次阶段变化会覆盖它；写入失败只记 warn，不影响票流转。尚未领取的票没有 worktree，只在 GitHub Issues 中可见。

### 核对卡片

用下面的命令查看每个 worktree 的路径、`workspaceStatus` 和评论：

```sh
orca-ide worktree list --json |
  jq -r '.result.worktrees[] | [.path, .workspaceStatus, (.comment // "")] | @tsv'
```

driver 票的评论包含单独一行 `issue: <票号>`，用这行把卡片对应回票据。

### 工作区回收

driver 按目录名识别自己建的工作区：`<票号>-executor` 与 `<票号>-resolver-<轮次>`（Orca 重名时追加 `-<n>`）。serve 每 10 分钟按上一次巡检读到的票状态回收一次：

| 对象 | 回收条件 |
|---|---|
| Done（部署通过、归属已释放）或 Canceled 的票 | 该票全部 executor、resolver 工作区 |
| 其他票 | 被更新一轮取代的旧 resolver 工作区；最新一轮与 executor 保留 |

已结束票只有 `dirty`、`unpushed` 中的一项或两项阻塞时，Driver 先关闭空闲终端，再备份并回收工作区。存在其他阻塞时保留工作区。同一组阻塞原因只记一次 WARN。

| 原因 | 判定 |
|---|---|
| `dirty` | `git status --porcelain` 非空 |
| `unpushed` | `git rev-list --count HEAD --not --remotes` 非 0；HEAD 等于该票合并交接的冻结 head 时视为已推送 |
| `terminal-running` | 已结束票的工作区有任一终端不满足空闲条件；未结束票的旧 resolver 有任何终端 |
| `terminal-unknown` | 终端列表读取失败 |
| `backup-failed` | 工作区含已初始化的子模块，备份目录等于或位于任一受管仓库的 driver 工作区内，本轮任一仓库的工作区列表读取失败，或写备份失败。Driver 保留工作区，此时终端已关闭 |
| `terminal-close-failed` | 关闭空闲终端失败，本轮保留工作区，下轮重试 |
| `pinned` | Orca 置顶（Orca 没有锁定标记，置顶是用户唯一的标记） |
| `git-status-failed` / `git-rev-list-failed` | 对应的 Git 检查失败 |
| `remove-failed` | 备份后的工作区清理失败，或 Orca 删除工作区失败 |

Done/Canceled 票的工作区没有上述其他阻塞、且其中全部终端都空闲时，先关闭终端再删除工作区。空闲须同时满足 `agentIdentity` 为空、`lastOutputAt > 0`，且距上次输出至少 1 小时；输出时间为 null 时不算空闲。exec 终端的 `agentIdentity` 也为 null，但可能仍在运行 `driver exec`，因此必须同时检查静默时间。只要有一个终端不空闲，一个都不关闭。未结束票被取代的旧 resolver 有终端就保留。

Driver 用 `orca terminal close --terminal <handle>` 关闭终端。`terminal_handle_stale` 视为已关闭，其他错误会阻止本轮备份和删除。每关闭一个终端记一条 INFO，包含工作区路径与终端 handle。无需备份的工作区在关闭终端后直接调用 `orca worktree rm --worktree path:<路径>`。Orca 同时删除能证明已合并的本地分支。关闭或删除失败记 WARN，不影响票流转。

备份写入 `<状态根>/branch-backups/<UTC 时间戳>-<工作区目录名>/`，时间戳格式为 `20060102T150405Z`，状态根取 `AGENT_DRIVER_STATE_ROOT`，默认 `~/.local/state/orca-factory`。Driver 解析符号链接后，按设备号与 inode 逐级比较备份目录及其上级目录与各工作区目录，大小写不同的拼写也算同一目录。Driver 还读取 `/proc/self/mountinfo`，把备份目录与各工作区换算成所在设备上的源路径。状态根是某个工作区子目录的绑定挂载时，备份实际落在该工作区内，本轮记 `backup-failed`，源工作区保留。未初始化 gitlink 目录中的文件整体写入 `worktree.tar`。成功日志 `workspace backed up` 的 `backup` 字段给出完整目录。每次尝试使用新目录，同名目录已存在时本轮记 `backup-failed`，写入失败可能留下不完整文件。Driver 不清理备份。

备份包含三份文件。

- `workspace.bundle` 保存 HEAD 及其提交历史。
- `tracked.patch` 保存相对 HEAD 的修改和删除，支持二进制。Driver 用 `git diff --no-color --unified=3` 生成无颜色、带三行上下文的补丁。
- `worktree.tar` 保存工作区中仍存在的已跟踪文件、未跟踪且未忽略的文件，以及未初始化 gitlink 目录中的全部文件，均保留原始字节。恢复时最后解开归档，保留工作区里的换行符。gitlink 目录以外的未跟踪文件遵循 Git 的忽略规则，例如工作区根目录的 `.omc/`。备份不记录哪些修改已暂存。

三份文件写完后，Driver 在工作区依次执行 `git reset --hard --quiet HEAD` 和 `git clean -ffd --quiet`。清理成功后才调用不带 `--force` 的 `orca worktree rm`。清理失败时保留工作区和备份。如果进程在删除前退出，下轮回收可能再写一份备份。

在新的克隆里恢复，先把 `backup` 设置为成功日志中的绝对目录，把 `repo_url` 设置为原仓库地址：

```sh
git clone "$repo_url" restored
cd restored
git fetch "$backup/workspace.bundle" HEAD
git checkout --detach FETCH_HEAD
if [ -s "$backup/tracked.patch" ]; then
    git apply --binary "$backup/tracked.patch"
fi
tar -xf "$backup/worktree.tar"
```

任一命令非零退出表示还原未完成，应停止后续步骤并检查输出。

存量回收用同一规则，先只读核对再执行。`--dry-run` 对待备份的工作区输出 `would-backup-and-remove`，不创建备份、不关闭终端、不删除工作区：

```sh
orca-factory-driver prune-workspaces --dry-run
orca-factory-driver prune-workspaces
```

`--dry-run` 使用同一套空闲与保留判定，每行输出 `would-remove`、`would-backup-and-remove` 或 `keep … blocks=<原因>`，不写备份、不关闭终端或删除工作区；执行时输出 `removed` 或 `keep`。命令只处理 `projects` 判为可接管的项目，不需要停止 serve。旧的 `prune-worktrees` 只处理已退役的定时 coordinator 前缀，不覆盖这些工作区。

## 隔离 CI runner 检测

本机存在 `~/.local/state/orca-go-isolated-runner` 且配置了 `vmxmy/orca-factory` 的 GitHub 主账本时，调度器每轮巡检读取 4 个 `orca-go-isolated-runner@N` 槽位：服务 failed、NRestarts 自上轮增加、租约停在 registering 超过 10 分钟，都算异常。调度器还读取 `~/.local/lib/orca-go-isolated-runner/image-id.txt`，用 `docker image inspect` 将该镜像的 `orca.go-toolchain` 标签与仓库 `driver/go.mod` 的 `toolchain` 行比较。版本不一致、标签为空、镜像 ID 文件不可读或为空、Docker 无法读取镜像时，记录 `toolchain-stale`，写明镜像 Go 版本、所需版本，以及 CI 每次重新下载约耗时 3 分钟，并指向 [Manual image updates](../scripts/local-runner/README.md#manual-image-updates)。任一异常持续 10 分钟，调度器按 intake 模板开一张带 `ready-for-agent` 的纳管票，写明证据和 `scripts/local-runner/README.md` 的维护步骤；成功开票后同一故障不再重复开票，全部异常恢复后在该票记录一次恢复评论。恢复评论写入后，若票仍为 Todo、带 `ready-for-agent` 且没有 `auto-impl` 或归属行，检测会移除 `ready-for-agent`、置为 Canceled，并追加「故障已自行恢复，无需施工」评论；已认领的票只评论，状态和标签交给在途流程处理。恢复流程每一步成功后记入 `runner-health.json`，写评论或撤票失败时下一轮只重试未完成的步骤，不重复评论；撤票结果未确认时先读回票据。撤票说明未写成时，即使故障复发也先补写。撤票前故障复发，本次恢复作废；再次恢复是新的恢复事件，重新写恢复评论。开票因 SCOPE 与未完成票重叠被拒时，告警票会将冲突票列为 related，同步描述中的 DEPENDENCIES，并在同轮巡检中重试一次；再次失败或其他开票失败后记录失败时间，异常持续时每隔 6 小时重试一次；旧记录若没有失败时间，下次到期巡检直接重试。开票请求可能已在服务端成功而响应丢失，因此每次重试都可能多出一张重复票；重复票最多每 6 小时增加一张，直到某次开票得到确认或全部异常恢复。检测只读 systemd、租约、镜像标签和版本文件，不改 runner，也不自动重建镜像；状态记在 `~/.local/state/orca-factory/runner-health.json`。检测失败只记 warn，不影响票流转；`serve --dry-run` 不检测。

## 部署屏障与 Agent 处置

处置 Agent 的 merge 提案须使用 driver 从当前票面解析的 gate_spec；Agent 不能自行替换 CHECK、SCOPE 或新测试断言字段，不一致时调度器拒绝提案并说明原因。交接回到合并通道后，driver 在固定 PR head 与当前 main 的合并结果上重跑 gate，即使分支未落后 main 也一样。只有 driver gate 为 green，且既有 head、CI 与合并策略检查通过，才执行 squash。

合并预检：`AGENT_MERGE_PRECHECK_CMD` 非空时，队首 PR 在每次合并尝试前运行这条命令，工作目录是仓库检出，`AGENT_MERGE_HEAD` 是冻结的 PR head（已 fetch，用 `git show "$AGENT_MERGE_HEAD:<路径>"` 读该提交的文件）。退出 0 继续合并。退出 1 表示这张票现在不能合：写 `转人`，移出队列，后面的票继续合。其他退出码或超时（1 分钟）只说明命令坏了，票留在队首等待。人处理完后推新 head，处置 Agent 用新 queue ID 重新排队。

部署自动重跑：`AGENT_DEPLOY_AUTO_RERUN=1` 且配置了 `AGENT_DEPLOY_WORKFLOW` 时，部署 workflow 失败后自动重跑一次失败的 job，再失败才转处置 Agent。开关随队列冻结。`reruns` 在发出请求前写入账本，所以崩溃后不会重跑第二次。main 已前进时不重跑，因为旧 SHA 重新部署会回滚生产。

`AGENT_DEPLOY_WORKFLOW` 接受现有 workflow 显示名（含空格），也接受 workflow ID 或文件名。显示名必须唯一；GitHub 读取失败、截断或未知状态都等待。该 squash SHA 的 workflow 查询返回 `total_count=0` 时观察状态为 `absent`，已有运行但未完成时为 `pending`。部署屏障首次写入 pending 回执时记录 `started_at`；旧回执缺少该字段时，下一轮补写当前时钟，从补写时刻起计时。仅观察到 `absent` 且从 `started_at` 起已等待超过默认 30 分钟才暂停并转处置 Agent，原因是 `no deployment run for <sha> after <N> minutes`，N 为已等待的整分钟数。仓库环境变量 `AGENT_DEPLOY_ABSENT_MINUTES` 可覆盖时限，`0` 表示不限时；`pending` 不受此时限影响。没有运行可能来自路径过滤、workflow 禁用或 GitHub 延迟，不能自动判为通过。只观察既有 workflow，不触发部署或发布。`AGENT_SMOKE_CMD` 由 `bash -c` 在仓库目录执行，超时 30 秒；环境提供真实 `AGENT_MERGE_SHA` 与 `AGENT_GH_REPO`。只有 workflow 时仅等待 workflow；只有 smoke 时在确认 squash 后执行；两者都有时 workflow 成功才执行 smoke。无效配置不放行。

因没有运行而暂停后，处置 Agent 核对该 SHA 相对上一次已部署 SHA 的改动是否全在部署 workflow 的路径过滤之外，是则 `confirm-passed`；否则 `retry-workflow` 并通知人手动触发。`retry-workflow` 恢复 pending 并重置 `started_at`，让 driver 重新等待。

部署或 smoke 失败通过票据主账本评论把归属转为处置 Agent、暂停该仓库合并通道，其他仓库继续。暂停时写一条 INFO `merge lane paused: deployment awaits agent recovery`；之后每轮（含重启后）队首票归处置 Agent 或人时，写 INFO `merge lane paused: head ticket awaits recovery`，字段为 ticket、repo、owner、reason 与排在其后的票数 queued。配置在合并 intent 中冻结，移除配置、标记 Done/auto-failed、重启或恢复凭据均不解除已有屏障。smoke 执行前先写 `smoke-intent`；如果结果写回不能确认，后续 tick 调用 resolver 对账，不自动重放。

先用 `driver status --json` 或 `driver serve --dry-run` 查看票号、queue ID、squash SHA、状态及原因。前者是可过期的观察缓存，后者读取当前票据主账本的持久证据。两者均不写状态、不运行 smoke；dry-run 也不创建日志。配置错误或证据冲突在巡检错误中报告。

lane 2 只在 `AGENT_LANE2_AUTOMERGE=1` 时自动合并；未设置与 `0` 同义。未自动合并且未经处置 Agent 批准的 lane 2 交接到达合并通道队首时，调度器写一条 `Agent处置: lane 2 复核` 事件与 `waiting` 的 merge-progress，把票转给处置 Agent（`阶段: Agent处置`、`归属: 处置Agent`），并移出合并队列，同仓库后续票继续合并。处置 Agent 复核通过后原样提交该 handoff 的 `merge` 提案，票回到合并通道按批准路径合并；head 改变须重新验证并使用新 queue_id。

交接后 PR 的 head SHA、head 仓库、base 分支或 base 仓库变化，调度器写 `Agent处置: PR identity changed`；PR 未合并但已关闭，写 `Agent处置: PR closed without merge`。两种情况都转处置 Agent 并移出合并队列，下一轮继续处理同仓库后一张票。处置 Agent 核对变化或关闭原因后决定后续处理；继续合并须重新验证有效 open PR 的 gate/review，提交新 handoff 与 queue_id，不能直接批准旧交接。调度器不自动重开或重建 PR。GitHub 读取失败或 `Mergeable` 为空时仍保留队首等待，不允许后续票超车。

PR 改动命中 `AGENT_LANE2_MANUAL_GLOBS` 时走同一条复核路径（视作未经批准，同样写 `Agent处置: lane 2 复核` 并转处置 Agent），而不是无限等待；处置 Agent 权限内无法放行时按 OF-93 的 `escalateResolution` 转人工。交接 lane 非 2 而 PR 改动命中 `AGENT_LANE2_GLOBS`（改动命中 lane 2 路径但票未按 lane 2 验证）同样走这条复核路径，不再无限等待（OF-104）。PR 改动命中 `AGENT_LANE3_GLOBS`（密钥、部署文件等）不经处置 Agent，调度器直接写一条 `转人: ` 事件（`阶段: 转人`、`归属: 人`）并移出合并队列，因为 lane 3 排除在处置 Agent 和自动合并授权之外（OF-103）。三条路径都不阻塞同仓库后续票；至此合并策略不再有导致合并队列 Waiting 的分支。

尚无 PR 时，处置 Agent 返回 `open-pr`，调度器核对远端 head、按分支复用或创建 PR。提案附同一 head 的 `handoff`（`pr` 填 0）时，调度器填入 PR 号、按 `merge` 提案的同一套校验直接进合并通道；未附时再开启下一次处置等待 CI 并提交 `merge`。GitHub 返回瞬时错误（无响应、429、5xx）时不写事件，处置结果留到下一轮巡检重新应用，不设上限；其他分支或 PR 操作失败写证据并转人（auto 模式搁置），不自动重试。

默认由 `driver resolve` 派发处置 Agent，提交绑定 queue/SHA 的结果后，常驻调度器在单实例锁内应用，无需人工重启。处置档位按 `AGENT_ROLE_RESOLVER`、`AGENT_TIER_STRONG`、`AGENT_TIER_DEFAULT` 的顺序取第一个非空值，三者都空时拒绝派工；角色规范见 `scripts/agent-gates/roles/resolver.md`。

监管循环遇到 `internal/infra.Transient` 瞬时错误时，保留当前派工并按 2、4、8、16 秒退避，之后每次最多等待 30 秒；连续失败的重试窗口为 5 分钟，成功推进一次后重置窗口。其他错误直接返回。窗口耗尽时，只清理最新处置回执仍处于 `pending`、`running`、`settled` 阶段的 dispatch；`result`、`applied`、`waiting` 回执的派工已释放或属于上一轮，不再停止或释放。监管进程尽力停止并释放已派出的 Agent，清理最多等待 30 秒；读取回执、停止或释放失败都会记录日志，随后带原瞬时错误退出。正常轮询仍为 15 秒，心跳间隔、调度器死亡判定和 Orca 客户端超时保持原值。

处置 Agent 在权限内无法解决时提交 `escalate`，调度器把票转人工（`阶段: 转人`、`归属: 人`），写一条 `转人:` 事件并通知一次，不再派处置 Agent。可重试的失败（outcome=failed、无效或被拒提案）退避 5 分钟后重派；同一票连续 3 次失败同样转人工。

已开始但没有报告的处置轮，监管进程按派工的 agent 终端 `lastOutputAt` 观察进展。首次取得有效输出时间后，连续 15 分钟没有新输出，就停止该派工；回读确认派工已结束且仍无报告后，把本轮记为失败并交给调度器。新输出重开窗口，窗口起点写入 `resolver-state`，监管进程重启后沿用。输出时间未知时不计静默时长，读取失败或停止未确认时不结束本轮。外部已停止的派工在下一次观察时同样结束本轮；停止前后到达的报告优先。终审无报告时记录“终审模型未获响应，不更换模型”，后续按下述 manual/auto 规则处理。

#### 手动与自动模式（OF-479）

仓库 env 键 `AGENT_MODE` 取 `manual` 或 `auto`，缺省 `manual`，行为与原流程相同；其他值（含空值）使仓库配置加载失败。从 `manual` 切到 `auto` 不补处理已转人的历史票。

本机可用 `gear` 覆盖仓库档位，无需修改 env 文件：

```sh
orca-factory-driver gear status --json
orca-factory-driver gear set OF manual --operator laoxu --reason '暂停自动处置'
orca-factory-driver gear set /path/to/repo auto --operator laoxu --reason '恢复自动处置'
orca-factory-driver gear clear OF
```

`status` 列出接管仓库的生效档位及来源；被拒但可能仍有在途票的仓库只在有本机覆盖时列出（没有覆盖时调度器沿用跟踪时的档位），本仓库的覆盖条目损坏时报错退出。`status` 读取的是本机配置；被拒仓库的账本身份键在跟踪后变化时，调度器在重启前不刷新其档位，此时 `status` 显示的覆盖尚未作用于在途票。来源为 `agent-graph.env`、`override` 或 `default`，省略 `--json` 输出文本。`set` 要求操作者和理由。`clear` 恢复仓库值，未配置时恢复 `manual`。

本机覆盖保存在状态目录的 `gear.json`。状态目录默认是 `~/.local/state/orca-factory`，可用 `AGENT_DRIVER_STATE_ROOT` 指定。

- 每条覆盖以 Orca 登记的 `canonicalKey` 为键，对应飞书项目表的“仓库远端”。只有该检出仓库配置 `AGENT_ISSUE_BACKEND=feishu` 且登记键等于其 `AGENT_FEISHU_PROJECT` 时覆盖才生效；`gear set` 遇到其他后端或不相等时拒绝写入。条目另记仓库根路径 `path`、操作者、理由和时间，`path` 只用于审计。
- 项目发现（`serve` 调度、被拒项目的在途票恢复、`resume-deployment`、`gear status`、`config`）和 `resolve` 按 Orca 登记的 `canonicalKey` 读取对应条目，不比较路径，也不读取 Git origin。`resolve` 只对飞书后端仓库读取 `gear.json`，且只在其中有本仓库 `AGENT_FEISHU_PROJECT` 键的条目时查询 Orca：用当前目录（解析符号链接后）匹配登记取得键；未登记时不叠加覆盖，匹配多于一个或 Orca 查询失败时退出。被拒仓库再次探测在途票时沿用首次探测的配置（账本身份）。被拒但仍有在途票的仓库每轮发现时只随本机覆盖的设置或清除刷新 `AGENT_MODE`，不热加载仓库 env 自身的 `AGENT_MODE`，其余配置保持跟踪时的值；账本身份键变化，或该路径的登记键不再等于跟踪中的 `AGENT_FEISHU_PROJECT` 时不刷新。没有远端身份（`canonicalKey` 为空）的登记不叠加覆盖。仓库搬到新路径并以同一 `canonicalKey` 重新登记后，覆盖继续生效。同一路径改登记为别的 `canonicalKey`、而仓库配置仍指向原账本项目时，两个键的覆盖都不生效。Orca 缓存的 `canonicalKey` 与本机 origin 漂移时，以登记键为准。只读展示的 `status --fresh` 按路径读取仓库配置，不叠加覆盖。
- `gear set` 和 `gear clear` 先按文件系统解析参数（`.`、`..` 和含 `/` 的参数）中的符号链接与 `..`，结果仍为相对路径时再拼接解析符号链接后的物理当前目录，与同样解析后的 Orca 登记仓库根路径比较。其余参数是编号前缀。driver 用仓库自身配置建立飞书客户端，用前缀查询项目表，忽略大小写，再按“仓库远端”匹配 Orca 登记。不含 `/` 的参数同时是当前目录下的已登记仓库目录时，也按路径匹配；路径与前缀命中不同仓库时视为有歧义，拒绝写入。两种方式合计要求恰好命中一个仓库。

其他键的坏条目不影响本仓库。本仓库键的条目不是对象，或 `mode` 不是 `manual`、`auto`，该仓库加载失败，不静默回到仓库值。每次写入都原子替换文件，其他键的条目原样保留，并记录 remote、路径、操作者与理由，下次加载即生效。`clear` 使用本机用户名和固定理由 `restore repository configuration`。

手动用 `gear set` 切到 `auto` 同样不补处理已转人的历史票，也不提供按票切换。`config [--json]` 的 `routing` 显示生效的 `AGENT_MODE` 与来源，`roles` 的 `resolver_top` 显示 `AGENT_ROLE_RESOLVER_TOP` 终审档位，未配置终审档位时省略该角色。

执行器在启动时读取仓库 `AGENT_MODE`，以飞书项目键 `AGENT_FEISHU_PROJECT` 读取本机 gear 覆盖。模式读取失败或值不是 `auto` 时，执行器按 `manual` 运行。手工运行 `driver exec` 也使用此生效模式，启动后不热加载配置或 gear。

worker 报告有效的 `SCOPE-BLOCKED` 时，`auto` 模式或仓库 `AGENT_AUTO_REVIEW` 显式包含 `scope`、`top` 中任一项，执行器就按确定性规则判断能否扩 SCOPE。每次最多 10 个路径，不命中 lane 3 或控制文件，且没有冻结合并 spec，沿用处置阶段的票面与合并证据校验。批准后写审计并进入 correction，拒绝则转处置 Agent。worker 的 `扩SCOPE：worker-auto ` 与处置的 `扩SCOPE：auto `、`扩SCOPE：top-resolver ` 合计每票最多 4 次。

`auto` 隐含 `AGENT_AUTO_REVIEW` 的 `scope`、`release`、`top`，与显式开关取并集。`auto` 下票的归属不会变成 `人`，也不发转人卡片：

1. 普通处置 escalate 未命中必须由人决定的情形时，不论是否进入过终审，非空扩 SCOPE 申请先按现有确定性规则审批。批准后写 `扩SCOPE：auto` 与 waiting 回执，交普通处置继续，保留既有终审使用记录，不消耗终审机会；拒绝后，未用过终审则进入一次终审，已用过则搁置。读写失败返回错误，由下一轮巡检重试。其他 escalate 沿用终审流程，终审已用过则搁置。
2. 终审失败或 escalate 按 `resolverFailureLimit`（3 次）重试；配置未变时保持同一档位，运维修改终审配置后下一轮跟随新配置。
3. 终审重试用尽，或命中必须由人决定的情形，票进入搁置。必须由人决定的情形不进终审，直接搁置：escalate 的 `class` 属于六类禁止阻塞（`intake.TopMustHuman`，与终审共用），或票带 lane 3 handoff、票面 `## LANE 预判` 为 3、部署 `paused`、证据冲突。lane 3 的合并通道转人同样改为搁置。

切换前已转人的历史票保持手动流程：飞书通知前的自动扩 SCOPE 与放行只认 `AGENT_AUTO_REVIEW` 的显式开关。

搁置时调度器先把票状态改为 `Todo`、加标签 `parked`、移除 `ready-for-agent`、`auto-impl`、`auto-failed`，再写 `搁置：<原因>\n已完成：<证据>\n阶段: 待领\n归属: 无` 加原回执，释放处置归属。带 `parked` 的票不被领取或派工；`driver status` 的票行带 `blockedReason: parked: <原因>`；飞书每票只发一条不带按钮的文字通知，即使票同时有证据冲突或部署暂停。搁置票若在合并队首，该仓库的合并通道暂停，不重试部署。人要接手时重新加 `ready-for-agent` 并去掉 `parked`，模型搁置还须先写恢复评论，见[运行中的模型错误](#运行中的模型错误of-594)：没有合并证据的票，仅在处置记录不存在或已为 `applied` 时按普通候选重新领取；带冻结 handoff 或证据冲突的票回到 Agent处置，从既有证据继续。最近的处置记录未落定（不是 `applied`）的票恢复后直接回到 Agent处置。lane 3 仍须人合并。搁置不是批准，不放宽 gate、审查、CI、lane 3、生产 DDL 与数据的约束。

执行器首轮派工前，若当前档主选与兜底候选全部处于模型登记的冷却期，票直接按模型搁置，不启动 worker；未配置兜底时只检查主选。执行器先写 `搁置：模型不可用：<agent:model:effort> 至 <RFC3339>；…`，再把票改为 `Todo`、加 `parked` 并移除 `ready-for-agent`、`auto-impl`、`auto-failed`，最后写完整搁置评论，证据行为 `已完成：首轮派工前当前档候选均在冷却，未派工`，阶段为 `待领`、归属为 `无`。完成基线查询和领票后，执行器在启动 worker 前再读一次登记，用这次读取决定选哪个候选或搁置，若全部冷却，已建的 Orca Run 会保持空闲，执行器按上述顺序写两条评论、将票退回 `Todo` 并加上 `parked`。任一候选可用、未登记或冷却已过期时照常派工；主选冷却而兜底可用时使用兜底。此检查不覆盖 correction 派工与恢复补派。同一秒并发派工的票可能都看不到彼此刚写的冷却记录；登记冷却时间长于实际恢复时间时，票会等到冷却到期或 doctor 等探针刷新登记后再恢复。

本仓库配置为 `AGENT_MODE=auto`（用户 2026-11-11 要求）；切回 `manual` 即恢复现状。

#### 按规则自动批准扩 SCOPE 与放行（OF-467、OF-468）

仓库 `scripts/agent-gates/agent-graph.env` 的 `AGENT_AUTO_REVIEW` 是逗号分隔的开关列表，缺省为空，保持原人工卡片流程；未知项不启用任何行为。

`top` 在新的处置转人请求上先派一轮终审，使用 `AGENT_ROLE_RESOLVER_TOP=agent:model:effort`，不改变普通处置档位。两项缺省均为空；开启 top 后须显式配置完整档位。本仓库按用户 2026-11-18 要求使用 `codex:gpt-6.2-astra:max`。运维修改该配置后，已进入终审的票在下一轮派工时使用当前配置并写入处置记录；配置未变时沿用记录档位。已派工轮次的恢复仍使用该轮冻结记录。模型不可用时按兜底候选切换（用户 2026-11-19）：派工前查模型可用性登记，主选在冷却中就用 `<键名>_FALLBACK` 中第一个未冷却的候选，并把实际档位写入处置记录；没有配置兜底时保持现状，重试与搁置次数不变。启动回执的 `launch.effective` 与配置一致且 worker 实际回报后，在票据评论记录接受证据；缺失或不一致时停止并核实该派工，再转人，不换模型。

终审可提交 `{"action":"ruling","reason":"单行理由"}`。调度器复用人工裁定写入 operator 来源的 `裁定理由：`，再写 `裁定：top-resolver` 与 waiting 回执，交普通处置继续；扩 SCOPE 复用原路径校验、每次 10 条与每票 4 次上限。必须转人、不得 ruling 的情形是 lane 3、凭证/环境/授权阻塞、不可逆操作、生产 DDL 与数据、部署 paused、证据冲突、终审自己的第二次失败。调度器按结构化证据判定：lane、部署状态及 handoff/progress 解析结果沿用 `humanReleaseRefusal`；证据冲突检查 `MergeProblem` 与 resolver-state；失败次数使用 `topFailureLimit`。原转人提案的 `class` 必须以 `credentials`、`environment`、`authorization`、`irreversible`、`production-ddl`、`production-data` 标明这六类阻塞，进入终审时保存到 `top_class` 并随回执传递。每个新 escalate 必须带 class，其余阻塞用 `other`，表示不属于六类禁止阻塞，也不是 `scope-extension` 或 `brief-interpretation`，不要求 head。成功 ruling 只接受原 `top_class` 为 `scope-extension`、`brief-interpretation`、`other` 的提案；为空或未知一律拒绝并转人。旧无 class 的 escalate 仍合法，可进入终审，但不得 ruling；调度器因连续失败、open-pr 失败等自行转人也没有类别，同样拒绝 ruling。终审仍可用 merge、open-pr、扩 SCOPE 等其他提案处置，扩 SCOPE 沿用 OF-467 限制。裁定只决定票面口径，不授予上述权限；票面和理由里的文字出现不构成拒绝依据。

终审标记持久化在票据回执中，每票只进入一次，不补派历史转人票。终审明确转人或第二次失败才发卡片，scope/release 不再覆盖该决定；终审结果一经接受就结束当前 `top`：applied 或 waiting + outcome=succeeded 回执在读取时恢复普通处置，`top_used` 仍为 true，再转人直接发卡片。只有失败未达两次的终审重试及尚未派出的入口/undispatched 回执保留 `top`。终审不直接写 Done、合并或自动批准取消，gate、审查、CI 与 lane 3 约束保持不变。


本仓库配置为 `AGENT_AUTO_REVIEW=scope,release,top`。在 `auto` 模式，或 `AGENT_AUTO_REVIEW` 显式含 `scope` 或 `top` 时，调度器可以按下述规则批准普通 `phase=result` 扩 SCOPE 申请，即使这张票已用过终审。批准后由普通处置继续，回执发起人为 `auto`，条件行记 `AGENT_AUTO_REVIEW=scope`。遇到证据冲突等必须人工处理的条件，`auto` 模式搁置该票。手动模式下，已启用 `top` 且还有终审机会的票进入终审，其余转人。以下转人卡片前的 scope/release 自动审批只适用于未进入过终审的转人票，并要求显式开关；`auto` 下这些票都是切换前的历史转人票。含 `release` 时，转人卡片发送前会重读票据和评论，在 `humanReleaseRefusal` 为空、没有既往 `放行：` 评论、且转人原因不含“需要授权”“凭证”“不可逆”“生产 DDL”“数据”时自动写入一次 `放行：auto` 与 waiting 回执，不发卡片。escalate 转人按 resolver 结果中的完整原因判断；其他转人的原因已被截断时不自动放行。lane 3、部署 paused、证据冲突、既有人工或自动放行，以及命中这些禁止字样的原因继续发卡片并写明未自动放行原因。两项都启用时先判扩 SCOPE：批准则不再放行；未批准再判放行，两项都未通过时卡片的“未自动批准”行依次写 `扩SCOPE：<原因>；放行：<原因>`。

启用后，调度器在飞书转人卡片发送前重读票据和评论。最新 `resolver-state` 必须仍是本次 `human`，且申请是 `action=escalate`、`class=scope-extension` 的非空 `scope` 数组。自动批准沿用人工扩 SCOPE 的校验：票未取消、有 SCOPE 和 LANE 预判、不属 lane 3、合并证据有效且部署屏障未暂停。另须同时满足：

- 所有路径通过现有 `scopeAddition` 的仓库内字面路径校验，不命中 `AGENT_LANE3_GLOBS`。
- 每次不超过 10 个路径，每张票累计自动批准不超过 4 次。次数从账本中以 `扩SCOPE：auto `、`扩SCOPE：top-resolver ` 或 `扩SCOPE：worker-auto ` 开头的评论合计恢复，重启不重置。
- 不触及 `.github/`、`core/gate.sh`、`scripts/agent-gates/gate*.sh`、`scripts/agent-gates/agent-graph.env`、`driver/deploy/`、根 `Makefile`、任意层级的 `.env*` 或 `*secrets*`。

批准与人工批复共用 `intake.applyScopeReview`：先扩票面 SCOPE，再写一条评论，不发卡片。评论格式为 `扩SCOPE：auto <RFC3339 时间>\n条件：<满足的条件和本次计数>\n路径：<路径...>\nresolver-state {"version":1,"attempt":<本次 attempt>,"phase":"waiting"}`。未满足条件时仍发人工卡片，注明“未自动批准”及原因。读写失败返回错误，后续巡检重读账本后重试；若票面已改而评论未写成，重试不会重复添加路径。无需配置通知群也可自动批准。

该开关只恢复处置等待，不批准裁定，不改变 gate、审查、CI、lane 3 或处置 Agent 的权限。

#### 交叉复审（只记录，OF-342）

处置 Agent 的 `escalate` 带 `class`（`scope-extension` 或 `brief-interpretation`）和已推送的 `head`，且仓库配置了第二审查员时，调度器在转人后后台运行 reviewer 和第二 reviewer。审查角色优先取 `AGENT_ROLE_REVIEWER` / `AGENT_ROLE_SECOND_REVIEWER`（`agent:model:effort`，只支持 `codex` 与 `claude`），再取对应 `_CMD`，最后取方案里的结构化键；driver 统一生成 codex 的现网前缀与只读沙箱参数、claude 的现网只读参数。每个仓库同时只跑一个，提示词内嵌在 driver，两条命令默认只拿到 `HOME` 和 `PATH`；配置模型中转站地址与凭证后，可解析为 Claude 的命令另带 `ANTHROPIC_BASE_URL` 和 `ANTHROPIC_AUTH_TOKEN`。结果写成一条 `cross-review-v1:` 事件，`would_release` 记录本来是否放行。这一步**不放行**：票仍归人，不改标签，也不进合并队列，gate 也不运行。

`would_release` 为 true 要同时满足：两个 reviewer 都判 green，都没有判定新增权限或资金能力，改动路径都不在禁改范围。禁改范围是 `crossReviewForbidden`（`driver/internal/scheduler/crossreview.go`）、`AGENT_LANE3_GLOBS`、`AGENT_LANE2_MANUAL_GLOBS` 和 `AGENT_CROSS_REVIEW_FORBIDDEN_GLOBS`。reviewer 输出不合格、失败或超时都算不放行。serve 退出时取消进行中的复审，重启后按账本重跑。

reviewer 在被审分支的检出里运行，分支自带的 `CLAUDE.md`、`AGENTS.md` 仍可能影响它。所以路径规则由 driver 判定，不依赖 reviewer。

执行器的 lane 2 reviewer 也在被审分支的检出里运行，但它的角色 `reviewer.md` 与 `constitution/` 下的文件由 driver 从 diff 基线读出，内联进 stdin。被审分支修改这些文件，不改变本次审查的规则（OF-557）。

人工处理完转人工的票后，`AGENT_FEISHU_APPROVERS` 中的审批人可在飞书群发送
`@机器人 放行 OF-N`，让网关重读票据与评论。只有最新 `resolver-state` 的 phase 为
`human` 才会生效，网关追加同一条评论，包含 `放行：<审批人 open_id> <时间>` 与
下面的恢复记录，attempt 使用最新值。也可在票据主账本手动追加恢复记录：

```text
resolver-state {"version":1,"attempt":7,"phase":"waiting"}
```

调度器下一轮派新的处置 Agent，连续失败计数从 0 开始。飞书放行不会合并或改标签，
gate、审查与 CI 仍按原流程执行。票面缺少 `LANE 预判`、票面或最新
`merge-handoff-v1` 的 lane 为 3、最新 `resolver-state`、`merge-handoff-v1` 或
`merge-progress-v1` 解析失败时，网关只回复原因，不写账本。部署屏障处于 paused 时
必须走 `resume-deployment`；没有 resolver-state 或 phase 不是 human 时回复当前状态。
这些拒绝条件也应在人工恢复前核对。

放弃实施时，审批人可发送 `@机器人 取消 OF-N <理由>`。只有最新 resolver-state
的 phase 为 human 才能取消，先写 `取消：<审批人 open_id> <时间>` 与 `理由：<理由>`
事件，再把状态改为 Canceled。事件已存在则只补状态，已是 Canceled 时只回复现状。
理由写入事件前折叠为单行，这条事件为 operator 来源，理由内容不会成为状态记录。

需要操作员主动恢复时，保留原命令：先停止 `driver serve` 服务/进程；真实恢复命令使用同一单实例锁，若服务仍在运行则拒绝写入。核对生产 workflow 的 SHA 和 smoke 的实际执行结果后，先只读验证（替换示例值）：

```sh
driver resume-deployment --issue ENG-1 --queue 'QUEUE_ID' \
  --sha SQUASH_SHA --action confirm-passed \
  --operator 'Alice' --reason '已核对 workflow run 及 smoke 记录，均通过' --dry-run
```

去掉 `--dry-run` 写入人工决定，然后重启 `driver serve`。命令只追加带操作者、理由、时间、动作的主账本 Progress 证据，不直接运行 smoke、合并或标记 Done；调度器在后续 tick 对账并推进。

- `confirm-passed`：人工确认该 squash 的所有部署与 smoke 验证都已通过；适用于 smoke 已执行但结果未持久确认。不会重跑 smoke。自部署先核对当前 driver 版本覆盖部署 SHA，批部署核对 `batch.sha`；dry-run 同样核对，失败时不写恢复回执。
- `retry-workflow`：人工处理部署失败后，重新查询同一 squash 的 workflow；自部署没有 workflow，此动作表示重新安装，上次恢复是 `retry-smoke` 时拒绝。若 smoke 可能执行过则拒绝此动作。
- `retry-smoke`：完成副作用对账、确认可安全重新执行后，明确授权再执行一次 smoke；配置了 workflow 时仍先检查它。

自部署 `confirm-passed` 与涉及 `driver/` 的 resolver `landed-done` 共用版本覆盖判定：当前 driver 进程的 `main.version` 等于目标完整 SHA，或仓库检出中的 `git merge-base --is-ancestor <目标 SHA> <main.version>` 成功，或两者之间 `git diff --name-only --no-renames` 不含 driver 二进制输入（以 `driver/` 开头且不以 `.md` 或 `_test.go` 结尾的路径）。短 SHA 解析为目标提交、后代或无二进制输入差异的版本也算覆盖；空版本、无法解析的版本、祖先关系或差异查询失败均拒绝放行。`resume-deployment` 使用命令进程自身的版本，因此应运行已安装的 driver。原 queue 与 squash SHA 的身份核对仍精确匹配。

缺少操作者/理由、错误 queue/SHA、非待人工恢复状态或冲突证据均拒绝。响应丢失时先用 dry-run/票评论核对已保存的决定，不将命令退出失败当成尚未写入。原始矛盾/损坏证据需要人工核对，恢复命令不会覆写历史。

## 模型方案（profiles.toml）

在 `~/.config/orca-factory/profiles.toml` 维护机器级模型方案。下面只有两个示例方案，模型名需换成你要使用的模型；driver 不会创建或修改这个文件。

```toml
default = "daily"

[profile.daily]
AGENT_TIER_DEFAULT = "codex:your-default-model:low"
AGENT_TIER_STRONG = "claude:your-strong-model:high"
AGENT_ROLE_INTAKE = "claude:your-intake-model:medium"
AGENT_TIER_ESCALATE = "1"

[profile.focused]
AGENT_TIER_DEFAULT = "codex:your-focused-model:high"
AGENT_ROLE_RESOLVER = "codex:your-resolver-model:high"
AGENT_TIER_ESCALATE = "0"
```

仓库在 `scripts/agent-gates/agent-graph.env` 中设置 `AGENT_PROFILE=focused` 选择方案；未设置时取文件的 `default`。每个键分别取值：仓库显式赋值优先，其次是所选方案，再走原有角色回退链。仓库显式空值也阻止方案补值，但不取消原有角色回退。没有文件或找不到所选方案时，保持原有仓库配置行为。

方案允许 `AGENT_TIER_DEFAULT`、`AGENT_TIER_STRONG`、`AGENT_ROLE_RESOLVER`、`AGENT_ROLE_RESOLVER_TOP`、`AGENT_ROLE_INTAKE`、`AGENT_ROLE_REVIEWER`、`AGENT_ROLE_REVIEWER_SMALL`、`AGENT_ROLE_SECOND_REVIEWER`、`AGENT_TIER_ESCALATE`、`AGENT_TIER_CHAIN`、其他 `AGENT_TIER_<大写档名>`、`AGENT_FEISHU_BASE`，以及这些角色键和档键的 `_FALLBACK` 兜底键。角色值与档值为 `agent:model:effort`，审查角色的 agent 只支持 `codex` 与 `claude`，model 可空；`AGENT_TIER_ESCALATE` 沿用仓库格式，为字符串 `"0"` 或 `"1"`。`AGENT_FEISHU_BASE` 是机器共用键，规则与仓库值相同（`config.FeishuBase`）；它属于账本身份键（`config.LedgerIdentityKeys`），运行中改动不替换已绑定的账本客户端，改后需重启 serve 才生效（其他方案键仍热加载）。未知键会使整份文件报错，包括未选中的方案；语法、类型或值格式错误也报错。审查命令的优先级仍先看仓库结构化键，再看仓库 `_CMD` 键，最后才使用方案结构化键。

升档链 `AGENT_TIER_CHAIN` 是空格分隔的小写档名，默认 `default strong`；每个档名由 `AGENT_TIER_<大写名>` 配置，例如链 `default strong max` 需要 `AGENT_TIER_MAX`。仓库 env 与方案都可提供这些键。`AGENT_TIER_ESCALATE=1` 时，第 n 次 correction 从入口档（默认 default）升 n 级，到链尾保持；链里有未配置的档或缺少 default 时，`driver exec` 启动即报错。`AGENT_TIER_ESCALATE=0` 时不升档，也不检查链中各档是否已配置；链本身的格式错误仍在启动时报错。升档评论写成 `correction <n> → 升至 <档>（<旧 agent:model:effort> → <新 agent:model:effort>）`。

修改方案文件不用重启。同一进程内文件内容变更后，下一次读取自动使用新内容（serve 最迟在 10 分钟的项目发现周期内生效，网关在下一次刷新或查询时生效，新起的 `driver exec` 在启动时生效）。进程已有一份有效内容时，若文件被改成无效内容（TOML 语法错、未知键、值格式错或读不了），继续沿用上一份有效内容而不中断运行，同一份无效内容只记一行日志，修好后下一次读取自动切换；首次读取就无效时仍启动失败（doctor 与 watch 例外，照常出报告并由 `profiles` 项报 fail）；文件被删视为空方案且算有效内容，此后写入无效内容沿用空方案。读取不加文件锁：若编辑器写到一半恰好被读到，无效内容按沿用上一份处理，恰好有效（如截断在行尾或空文件）则暂按新内容生效并在下一次读取更新；建议用「写临时文件再 rename」的方式修改 `profiles.toml`。调度器、处置 Agent、需求助手经 `LoadRepository` 读取生效值；`driver exec` 仍用 bash source 解析仓库 env，内容与 `LoadRepository` 读到的相同（有 origin/main 时取 origin/main 上的文件，经 0600 临时副本 source，返回前删除）；执行器不 fetch，方案叠加与 `LoadRepository` 共用同一函数。票面和评论不能选择方案，也没有按票或成本的自动路由。

运行 `orca-factory-driver config --json` 查看本次读取的配置。`repos[].profile` 是所选方案名，未选择时为空串；找不到该方案时仍显示所选名字。`roles[].source` 为 `repository` 或 `profile:<名>`；角色回退到 `AGENT_TIER_STRONG` 或 `AGENT_TIER_DEFAULT` 时沿用该键的来源，`key` 标出回退后实际使用的键。resolver 的 `AGENT_ROLE_RESOLVER`、`AGENT_TIER_STRONG`、`AGENT_TIER_DEFAULT` 都空时，不输出 resolver 行。`routing` 中来自方案的升档开关与升档链也标为 `profile:<名>`。服务在下一次项目发现时应用修改；文件无效时服务沿用上一份有效内容，此时看 doctor 的 `profiles` 项。

## 模型可用性（OF-592）

`orca-factory-driver doctor --json` 的 `checks.models.details` 按仓库和角色列出模型引用、状态、原因、冷却截止时间和检查时间。文本报告也逐行显示结果。工作各档、`reviewer`、`reviewer_small`、`second_reviewer`、`resolver`、`resolver_top`、`intake` 配置了 `<键名>_FALLBACK` 时，每个兜底候选另列一行同名角色，沿用主选的端点与中转判定，与主选同属一个可重试分组。`reviewer`、`reviewer_small` 的模型代理按候选自身的 agent 判定。使用 Pi 的 intake 不探测 `AGENT_ROLE_INTAKE_FALLBACK`。主选冷却但兜底可用为 `warn`。`cross_reviewer` 与调度器交叉审查一致，沿用 `AGENT_ROLE_REVIEWER_FALLBACK`。兜底解析失败时该角色另列一行 `unknown/config_invalid`。旧式 `*_CMD` 命令没有兜底。缺少默认 worker、主 reviewer 或 intake 时，对应行显示 `unknown/not_configured`。角色档位配置无效时，该行显示 `unknown/config_invalid`，其他角色和仓库继续检查。pipeline 检查或仓库配置加载失败而未被接管的仓库（账本项目表可读时仅限按最后一行启用的仓库），以远端列一行 `profile`：check 失败仍显示 `unknown/config_invalid`，core 副本被本地修改显示 `unknown/core_modified: <文件>`（`TestDiscoverCoreModifiedReason`），配置无效显示 `unknown/<拒绝原因原文>`（`TestDoctorModelsNamesInvalidProfileKey`）。这些情况都使整项为 `fail`。

worker 首轮使用 `default`。无论是否升档，`AGENT_TIER_CHAIN` 都须合法，空值使用 `default strong`。启用 `AGENT_TIER_ESCALATE=1` 时，链必须含 `default`，每个档位都须配置合法的模型引用。候选包括 `default` 和最多 3 次 correction 能到达的后续档位。窗口外格式错误的档位单独报错，合法的档位省略。关闭升档时只有 `default` 是候选。

每个已接管仓库都有 intake 行。doctor 先校验 intake 档位，取 `AGENT_ROLE_INTAKE`，为空时取 `AGENT_TIER_STRONG`；主选与 `AGENT_ROLE_INTAKE_FALLBACK` 的候选只能是 `claude` 或 `antigravity`，其他 agent 显示 `unknown/config_invalid`。两者都为空时，即使配置了 Pi，intake 仍显示 `unknown/not_configured`。主选是 `antigravity` 时，intake 行用该候选和 `driver.toml` 中 `[agents.antigravity]` 的 `probe_args` 探测，只传 `HOME` 和 `PATH`，状态取探测结果；未配置该 agent 时显示 `unknown/unsupported_agent`。校验通过后再看 `AGENT_INTAKE_PI`，依次取仓库、进程环境、机器 `driver.env` 的值。启用 Pi 时，intake 行显示 `pi:<provider>/<model>:<thinking>` 和 `unknown/unsupported_agent`。这类候选仍可重试，计入 `unknown` 汇总。

Claude 的 `reviewer` 和 `reviewer_small` 探测使用执行器启动 reviewer 时的端点。配置有效的 `AGENT_MODEL_PROXY_URL` 时，两类 reviewer 使用该代理。intake 与飞书网关一致：总是解析机器 `driver.env`（解析失败时 intake 行为 `unknown/config_invalid`），`AGENT_INTAKE_CLAUDE`、`AGENT_INTAKE_PI` 的非空进程环境值再覆盖文件值并去空白；`AGENT_INTAKE_CLAUDE` 须为绝对路径（为空时取 PATH 上的 `claude`），否则 intake 行显示 `unknown/config_invalid`；探测默认只传 `HOME` 和 `PATH`。配置模型中转站地址与凭证后，Claude intake 探针另带 `ANTHROPIC_BASE_URL` 和 `ANTHROPIC_AUTH_TOKEN`。配置 `second_reviewer` 时，doctor 另列 `cross_reviewer` 行探测交叉审查的主 reviewer。两行都按交叉审查的规则选择凭证。命令须与生成的 Claude 命令逐字相同，模型名和 effort 都只能含允许的 shell 字面字符。使用默认模型的结构化角色（如 `claude::high`）也带中转站地址与凭证。旧式 `*_CMD` 命令必须写明模型名才带。旧式 reviewer 命令（`*_CMD`）是任意 shell：只含空白时按未配置处理；与结构化值生成的命令逐字相同、且模型名等不含 shell 引号或变量时按该值探测；其余不解析也不探测，该行报 `unknown/legacy_command`；PATH 上的 agent 与其绝对路径只探测一次。非隔离探针从继承的环境中剔除 `AGENT_MODEL_PROXY_TOKEN`。未配置代理的 reviewer、worker 和 resolver 探针仍可继承已有的 `ANTHROPIC_BASE_URL`。代理配置无效时，执行器无法启动，整项为 `fail`，受影响的 reviewer 行显示 `unknown/model_proxy_invalid`。

doctor 跨仓库按 `agent:model` 和端点（二进制、代理、凭证、环境隔离）去重。在首个需要该组合的项目中发送一次 `Reply with exactly: ok`，因此同一模型的继承端点、reviewer 代理和 intake 各探测一次。冷却期内也照常探测，各角色显示本轮对应端点的结果；本轮未能确认（`unknown`）而该模型仍在冷却时，显示登记的不可用状态。各行按本轮开始时的登记判定，之后才写入登记，`watch --dry-run` 与实际巡检判定一致。整批探测并发执行，共用本批 agent 中最大的 `probe_timeout`（默认 120 秒，上限 240 秒），并受 doctor 的 5 分钟总期限约束。Codex 使用 `exec`、`model_reasoning_effort=low`、`--sandbox read-only` 和 `--ephemeral`，不留会话文件。Claude 使用 `-p` 和 `--restricted`，忽略用户、项目和本地 settings 及其 hooks，并禁用工具、斜杠命令、MCP 配置自动加载和会话持久化。空模型名使用 CLI 默认模型。

成功退出且回复恰为 `ok` 时记为 `ok`。以 `You've hit your … limit` 开头、在 `limit` 后结束或接 `·` 的 Claude 额度耗尽提示行（探测超时时须带 `· resets`；Codex 短句先于超时判定）、行首只允许空白且以 `ERROR:` 开头后接 `You’ve hit your usage limit.` 的 Codex 额度耗尽提示行、Codex 录制样本中的 ChatGPT 账号不支持短句，以及 Claude 登录失效（行首只有符号或空白，接 `Failed to authenticate:` 或 `Failed to authenticate.` 再接 `OAuth`、`API Error: 401`，或整行为 `Login expired · Please run /login`；探测超时也算）记为 `unavailable`（登录失效的原因码为 `login_required`）。Claude 的重置提示按指定时区与观察年份解析，十二月收到的一月重置提示使用下一年；Codex 的 `try again at …` 恢复提示使用写明的年份并按本机时区 `time.Local` 解析。缺少有效的未来重置时间时冷却 30 分钟。超时、其他命令失败或无法识别的回复记为 `unknown`。

`doctor` 和 `watch` 按 `agent:model` 合并本轮端点结果，同一模型的不同 effort 共用记录。任一端点不可用就记为 `unavailable`（多个端点不可用时取最晚的冷却截止时间），否则有端点未确认就记为 `unknown`，全部成功才记为 `ok`。`unknown` 不覆盖未到期的 `unavailable`，新的 `unavailable` 不缩短未到期的冷却，`ok` 会结束冷却。报告和登记都省略代理地址与凭证。冷却期供派工选择使用。

登记默认写入 `~/.local/state/orca-factory/model-health.json`，可用 `AGENT_DRIVER_STATE_ROOT` 指定根目录。写入时在文件锁内重读登记，同键保留较新的 `checkedAt`，再用临时文件原子替换。登记读取失败时，检查报告 `unknown` 并加入 `errors`。写入失败时保留本轮各行与判定（`ok` 降为 `unknown`），原因追加写入失败并加入 `errors`。`watch --dry-run` 不写该登记，探测结果只用于本轮报告。


### 模型兜底（OF-593）

每个角色键与档键都可配 `<键名>_FALLBACK`，值为空格分隔的有序 `agent:model:effort` 列表，仓库 env 与方案文件都可以写。适用的键：`AGENT_TIER_<档名>`、`AGENT_ROLE_RESOLVER`、`AGENT_ROLE_RESOLVER_TOP`、`AGENT_ROLE_INTAKE`、`AGENT_ROLE_REVIEWER`、`AGENT_ROLE_REVIEWER_SMALL`、`AGENT_ROLE_SECOND_REVIEWER`。需求助手的候选必须是 claude 或 antigravity，会话固定规则见「需求助手会话固定」；审查角色的候选只支持 `codex` 与 `claude`，且只在角色由结构化键配置时生效，`_CMD` 命令不参与兜底。

启动点在派工前读一次模型可用性登记：主选可用、缺记录或冷却已到期时用主选；主选仍在冷却时用第一个未冷却的候选；候选全部冷却时仍用主选，派工照常进行，与没有配置兜底时相同；driver 不新增等待模型恢复的状态，也不因此挂起派工；全部不可用时的搁置与自动解除见下文「运行中的模型错误」。没有配置兜底时不读登记，行为与原来相同。各启动点的记录位置：

| 角色 | 选择位置 | 实际模型记录 |
| --- | --- | --- |
| worker 各档 | `Executor.tierModel`：首轮按执行器自身档，打回与恢复按所在档；旧终端只在 checkpoint `Launch` 等于本轮选中模型时复用。worker-start 被 Orca 以 `invalid_argument` 拒绝时，同一次执行内按兜底顺序换下一个未冷却的候选，每个候选只试一次，各用独立请求作用域；其他错误仍报 `worker start uncertain` | executor 日志 `worker model falls back`、`worker start rejected; trying next candidate`，以及 `worker-start` 回执 |
| 处置 Agent、终审 | `scheduler.ResolveTicket` | 处置记录 `resolver-state` 的 agent/model/effort 与 resolver 日志 |
| 主审查、小票审查 | `executor.Commands.Review` | executor 日志 `reviewer model falls back` |
| 交叉复审 | `scheduler.startCrossReview` | scheduler 日志 `cross review model falls back` |
| 需求助手 | `intake.Runner.Turn`（每轮；续轮只在会话所在 agent 的候选中选择，见「需求助手会话固定」） | 网关 stderr `intake model falls back: configured=… selected=…` |
| 接入 Agent | `onboardAgentArgs`（启动接入 Agent 时） | stderr `onboard model falls back: configured=… selected=…` |

每轮写 correction 前，执行器先查模型可用性登记。主选取 `AGENT_CORRECTION`、`AGENT_TIER_STRONG`、`AGENT_TIER_DEFAULT` 中第一个非空键，兜底取同一键的 `_FALLBACK`，是空格分隔的有序列表；driver 不内置 correction 模型。这些键在仓库 `agent-graph.env` 或 `profiles.toml` 配置，选中键的值无法解析时执行器加载失败。主选在冷却时按顺序取第一个未冷却的兜底。登记读取失败或全部候选都在冷却时，执行器跳过会话，把失败原因和本轮已有的失败摘要写进子任务简报。

终审的处置记录固定档位后，新一轮派工仍先按 OF-583 跟随当前配置，再按兜底候选挑选可用模型。已派工轮次的恢复沿用冻结记录，不换模型。`orca-factory-driver config` 在每个仓库下的「兜底候选」中按键列出角色与档的全部 `_FALLBACK`，包括终审与 max 等升档档。施工与处置选中 model 为空的候选时不传 effort；终审候选必须写出 model 与 effort。

### 运行中的模型错误（OF-594）

模型额度用尽、模型不存在或 Claude 登录失效是模型的问题，不是票的问题，不消耗票的预算。driver 按下表在运行中识别这三类错误（分类同 `modelhealth.Classify`：Claude 额度提示行、Codex `ERROR: You’ve hit your usage limit.` 额度提示行、codex `not supported when using Codex with a ChatGPT account`、Claude 登录失效行），把该模型登记为不可用，再换候选：

| 角色 | 识别时机 | 处理 |
| --- | --- | --- |
| 处置 Agent、终审 | 终端安静满 1 分钟后，或派工结束却没有报告时，读屏幕底部 20 行 | 停止并释放派工，本轮记为 `model-unavailable`（不计入 `resolverFailureLimit`，不按「终审模型未获响应」处理），调度器立即用下一个候选重派 |
| worker | 终端安静满 1 分钟后，或 worker 退出却没有 `worker_done` 时，读屏幕底部 20 行 | 停止派工；该档还有可用候选时直接用下一个候选重做原简报（不起 correction 会话），不计 correction 与 infra 预算；没有可用候选时直接搁置 |
| correction 会话 | 命令非零退出后检查输出 | 遇到周限额等模型错误就登记冷却，下一轮再选模型。本轮照常处理已写出的修复步骤或 `STALLED:` 判定 |
| 主审查、小票审查、交叉复审、需求助手 | 命令非零退出后看输出 | 同一步内换下一个候选重试一次；每个因模型错误失败的候选都登记。主审查与小票审查在超时且无输出时，也在同一步内换下一个可用候选重跑一次，超时不登记；交叉复审与需求助手不变 |

屏幕底部仍显示运行中回合的页脚 `esc to interrupt` 时不判模型错误。屏幕识别到错误后，driver 先向该模型发一次探测请求，探测也确认不可用才停止派工并登记，Agent 输出里引用的报错不会让它被停掉。屏幕读取失败或登记写入失败时，驱动器沿用原无进展窗口或停滞规则。

处置或 worker 的候选全部不可用时，票的搁置原因写成 `模型不可用：<候选> 至 <冷却结束时间>；…`。调度器每轮检查带 `parked` 的票，只自动解除模型原因的搁置。任一候选冷却到期或恢复可用时，调度器回读账本，确认最新搁置仍是这条且模型标记仍生效。它先写以「恢复：」开头的评论，再去掉 `parked`、加回 `ready-for-agent`。恢复评论写入报错时，调度器回读评论：恢复评论已落账就继续改标签；没有落账就报错，标签和模型标记保持原状，下一轮重试；回读也失败时要求人工恢复。

每次尝试更新恢复标签后，调度器都再读一次评论。它按 ID 查找首次回读时没有的「搁置：」协议评论。标签更新报错时，调度器保留该错误。

| 恢复标签更新 | 评论回读 | 处理 |
| --- | --- | --- |
| 成功 | 没有新搁置 | 恢复完成。期间人工也写了「恢复：」评论时，票仍保持 `ready-for-agent`。 |
| 报错 | 没有新搁置 | 补写原模型搁置标记。票仍带 `parked` 时，下一轮可重试。补写失败时要求人工恢复。 |
| 成功或报错 | 有新搁置 | 保留新原因，加回 `parked`、去掉 `ready-for-agent`。这次标签写入失败时要求人工恢复。 |
| 成功或报错 | 回读失败 | 无法排除新搁置，加回 `parked`、去掉 `ready-for-agent`，报告错误并要求人工恢复。 |

恢复执行器前，调度器通过新鲜回读检查 `parked` 标签。即使标签在本轮快照之后才写入，也会跳过本轮恢复并记录决策日志，不启动执行器、不增加 `ExecFailures`。

「恢复：」评论之后、票被重新领取（协议评论出现 `归属:` 且不是 `归属: 无`）之前，只要出现带完整回执的协议「搁置：」，此后只有一行的模型标记都不生效：搁置原因仍显示那条搁置，调度器也不会把它当成模型搁置自动解除。人工写的「搁置：」评论不影响模型标记。

已知边界：账本没有条件写入，解除只覆盖单一写入失败（恢复评论写失败、标签改失败、回执丢失）。标签改失败后补写模型标记时，下面两种多重故障交错不排除：第二次回读与补写之间，另一写入方先写了别的候选的单行模型标记，又在写完整回执前中断；lane 3 等搁置落账之后、补写之前，又有人写了「恢复：」评论。调度器单实例运行，同一张票不会并发解除。出现时先读最新的完整搁置原因：仍是模型不可用时，按下一段的人工恢复步骤处理；是 lane 3、部署暂停等其他原因时，保留 `parked`，按该原因由人处理。

人工恢复模型搁置的票时，要写一条以「恢复：」开头的评论，再去掉 `parked`、加回 `ready-for-agent`，使旧的模型搁置标记失效。通过 `issues comment` 写入的人工恢复评论也生效；人工评论不能创建模型搁置标记。

## 模型代理与中转站（AGENT_MODEL_PROXY_URL、AGENT_MODEL_PROXY_TOKEN）

reviewer 经本机模型代理访问模型时，在机器 `~/.config/orca-factory/driver.env` 设置 `AGENT_MODEL_PROXY_URL=http://<主机>:<端口>`，不要把地址写进仓库 `agent-graph.env` 的审查命令。

- 进程环境中的值优先；为空时读 `driver.env`。`driver exec` 运行在 Orca 终端中，不继承服务的 `EnvironmentFile`，所以必须能从文件读到。
- 设置后，执行器和 `driver selftest` 启动 reviewer 子进程时注入 `ANTHROPIC_BASE_URL=<该值>`。无论是否设置 URL，`reviewer` 和 `reviewer_small` 的子进程都剔除非空的 `AGENT_MODEL_PROXY_TOKEN`，其余变量照常继承。
- 值必须是 http(s) URL，否则 `driver exec` 启动失败。
- worker 由 Orca `worker-start` 启动，driver 不向它传环境。worker 的 claude 从该机 `~/.claude/settings.json` 的 `env.ANTHROPIC_BASE_URL` 取代理地址。

隔离角色使用第三方中转站时，只把凭证 `AGENT_MODEL_PROXY_TOKEN` 写入机器 `driver.env`，并配置有效的 `AGENT_MODEL_PROXY_URL`。执行器终端不支持手动导出凭证。两个键各自优先取非空进程环境值，否则读取 `driver.env`，与 `ModelProxyURL` 的读取规则相同，不执行 shell 展开。仅配置 URL 或两项都不配时，隔离角色环境仍逐字保持原来的 `HOME`、`PATH`，使用现有 Claude 登录。只配置凭证、URL 不是 http(s) 或配置文件无法读取、解析时，网关启动失败，调度器拒绝启动交叉审查，doctor 的 `models` 报 `fail`，即使项目发现失败或模型可用性登记无法读取。

两项都配置时，`config.ModelRelay` 返回 `ANTHROPIC_BASE_URL` 和 `ANTHROPIC_AUTH_TOKEN`，只用于以下隔离入口：

- 飞书网关创建的 Claude intake 子进程。antigravity intake 子进程不带中转站凭证。
- 交叉审查的首跑和回退重跑都按当次命令决定。命令须与生成的 Claude 命令逐字相同，且模型名与 effort 只能含 ASCII 字母、数字或 `._/@+-`。
- doctor 的 Claude `intake` 探针。其 `second_reviewer` 和 `cross_reviewer` 探针与调度器共用上述命令判定。使用默认模型的 Claude 结构化审查角色（如 `claude::high`）也带中转站地址与凭证。旧式 `*_CMD` 命令必须写明模型名才带；即使与 `claude::high` 生成的命令逐字相同，也不带（`TestModelRelayCrossReview`）。

非隔离探针会从子进程环境中剔除 `AGENT_MODEL_PROXY_TOKEN`。执行器和 `driver selftest --live` 启动 `reviewer` 或 `reviewer_small`（含 Codex 命令）时沿用原有代理 URL 配置，只从子进程环境中剔除非空的 `AGENT_MODEL_PROXY_TOKEN`。worker、resolver 和 pi intake 路径不变，不支持 `ANTHROPIC_API_KEY` 等别名。凭证不写入日志、错误信息或 doctor 的 JSON、文本输出。网关与 doctor 启动时各读取一次中转站配置，修改后需重启相应进程；调度器在 `startCrossReview` 读取。

intake 的拒读 settings 增加 `Read(/proc/**)`。测试只断言该字符串，沙箱中的假 Claude 不执行 settings，没有验证真实 Claude 是否阻止读取。pi intake 的 `piEnv` 仍透传 `ANTHROPIC_` 前缀变量。中转站拒绝凭证或额度耗尽时沿用模型不可用登记与回退，测试不验证中转站本身的可用性。

## 配置参考（环境变量）

本节是 driver 环境变量的唯一参考，每个键一行。“写在哪”的四个位置是：仓库 `scripts/agent-gates/agent-graph.env`、方案 `~/.config/orca-factory/profiles.toml`、机器 `~/.config/orca-factory/driver.env`（同时是 serve 服务的 `EnvironmentFile`）、进程环境。默认值是键未设置时代码实际使用的值。“谁读它”列出读取该字面量的非测试文件，路径相对 `driver/`。`driver/internal/config/envdoc_test.go` 检查 driver 源码读取的每个键都在本节出现。

| 键 | 写在哪 | 默认值 | 含义 | 谁读它 |
| --- | --- | --- | --- | --- |
| `AGENT_ISSUE_BACKEND` | 仓库 `agent-graph.env`；`prune-worktrees`、`ledger` 读进程环境 | 必填。只接受 `github` 或 `feishu`，否则报 `AGENT_ISSUE_BACKEND must be github or feishu`（`internal/issues/issues.go:53-57`）；`ledger` 与 `prune-worktrees` 退出 2（`internal/ledger/shell.go:23-25`、`internal/worktree/prune.go:81-83`） | 票据主账本后端，见[GitHub Issues 主账本](#github-issues-主账本)与[飞书账本后端](#飞书账本后端)。 | cmd/driver/onboard.go、cmd/driver/projects.go、cmd/driver/driver_config.go、cmd/driver/gear.go、cmd/driver/issues.go、cmd/driver/feishu_gateway_query.go、internal/projects/discover.go、internal/issues/issues.go、internal/worktree/prune.go、internal/executor/entry.go、internal/scheduler/notify.go、internal/ledger/shell.go、internal/config/identity.go、internal/config/config.go |
| `AGENT_GH_REPO` | 仓库 `agent-graph.env`；`prune-worktrees` 读进程环境 | 必填。`driver exec` 缺失或不是 `owner/repo` 时报 `repository profile requires GitHub repository and reviewer`（`internal/executor/entry.go:117-119`）；`prune-worktrees` 缺失时输出 `prune: AGENT_GH_REPO required` 并退出 1（`internal/worktree/prune.go:86-89`） | GitHub 仓库 `owner/repo`，用于代码托管、PR 与合并；github 后端也在这里建票。 | cmd/driver/onboard.go、cmd/driver/selftest.go、cmd/driver/feishu_gateway_query.go、cmd/driver/issues.go、cmd/driver/release.go、internal/issues/issues.go、internal/worktree/prune.go、internal/executor/entry.go、internal/scheduler/merge.go、internal/scheduler/heartbeat.go、internal/scheduler/resolver_open_pr.go、internal/scheduler/observations.go、internal/config/identity.go、internal/scheduler/resolver.go、internal/scheduler/runtime.go |
| `AGENT_GH_API_URL` | 仓库 `agent-graph.env` 或进程环境 | `https://api.github.com`（`internal/github/github.go:60-61`） | GitHub REST API 根地址。须为 http(s)、有主机、不带用户信息/查询/片段，否则报 `invalid GitHub base URL`（`internal/github/github.go:64-65`）。读取方：github 账本后端 `internal/issues/issues.go:92`、`cmd/driver/issues.go:25`、`cmd/driver/release.go:60`、`internal/worktree/prune.go:234`、`internal/executor/entry.go:109,132`。执行器的 PR 客户端（`internal/executor/entry.go:79`）与 `cmd/driver/selftest.go:170` 不读它，固定用默认地址。 | cmd/driver/issues.go、cmd/driver/release.go、internal/issues/issues.go、internal/executor/entry.go、internal/worktree/prune.go |
| `AGENT_FEISHU_BASE` | 仓库 `agent-graph.env`、方案或进程环境（`issues`、`ledger`、`release`、`prune-worktrees`） | 飞书后端必填，空时报 `AGENT_FEISHU_BASE required`（`internal/config/identity.go:16`） | 飞书多维表格 Base URL（含 `/base/<token>`）或 base token。仓库未写时取所选方案的值，校验规则相同；仓库写了（含空值）以仓库为准。`issues`、`ledger`、`release`、`prune-worktrees` 读进程环境；进程环境未设置时取方案（方案名取进程环境的 `AGENT_PROFILE`，未设置取文件 `default`）；显式空值不补（`TestIssuesCLIUsesProfileFeishuBase`）；见[飞书账本后端](#飞书账本后端)与[模型方案（profiles.toml）](#模型方案profilestoml)。 | cmd/driver/onboard.go、cmd/driver/projects.go、internal/projects/discover.go、cmd/driver/gear.go、internal/executor/entry.go、internal/issues/feishu.go、internal/config/identity.go、internal/config/profiles.go |
| `AGENT_FEISHU_PROJECT` | 仓库 `agent-graph.env` | 飞书后端必填，空时报 `feishu backend requires client, base and AGENT_FEISHU_PROJECT`（`internal/issues/feishu.go:260-262`） | 本仓库在 `项目` 表的 `仓库远端`，也是 gear 覆盖与项目发现的键。 | cmd/driver/onboard.go、cmd/driver/issues.go、internal/executor/entry.go、internal/issues/feishu.go、internal/issues/issues.go、internal/config/identity.go、internal/scheduler/discover.go、internal/config/config.go、internal/worktree/prune.go |
| `AGENT_FEISHU_APP_ID` | 机器 `driver.env` 或进程环境 | 必填（飞书后端、通知、网关）。账本后端在进程环境两项凭据都非空时用进程环境，否则读 `driver.env`（`internal/issues/feishu.go:287-300`）；缺失时报 `feishu app credentials missing`（`internal/feishu/feishu.go:87-88`）；网关缺失时报 `missing configuration: AGENT_FEISHU_APP_ID`（`cmd/driver/feishu_gateway.go:62-67`） | 飞书应用 ID，见[飞书账本后端](#飞书账本后端)。 | cmd/driver/doctor.go、cmd/driver/feishu_gateway.go、cmd/driver/watch.go、internal/issues/feishu.go、internal/scheduler/notify.go、internal/config/notify.go |
| `AGENT_FEISHU_APP_SECRET` | 机器 `driver.env` 或进程环境 | 必填（飞书后端、通知、网关）。账本后端在进程环境两项凭据都非空时用进程环境，否则读 `driver.env`（`internal/issues/feishu.go:287-300`）；缺失时报 `feishu app credentials missing`（`internal/feishu/feishu.go:87-88`）；网关缺失时报 `missing configuration: AGENT_FEISHU_APP_SECRET`（`cmd/driver/feishu_gateway.go:62-67`） | 飞书应用密钥，不进仓库，不写日志。 | cmd/driver/doctor.go、cmd/driver/feishu_gateway.go、cmd/driver/watch.go、internal/scheduler/notify.go、internal/issues/feishu.go、internal/config/notify.go |
| `AGENT_FEISHU_ENDPOINT` | 机器 `driver.env` 或进程环境 | `https://open.feishu.cn`（`internal/feishu/feishu.go:80-81`） | 飞书开放平台地址；Lark 或私有化部署时改，网关的长连接发现也用它。 | cmd/driver/watch.go、cmd/driver/feishu_gateway.go、internal/issues/feishu.go、internal/scheduler/notify.go、internal/config/notify.go |
| `AGENT_FEISHU_NOTIFY_CHAT` | 机器 `driver.env`、进程环境、仓库 `agent-graph.env`；`driver watch` 不读仓库值 | 调度器通知：空时不发群通知，直接返回（`internal/scheduler/notify.go:82-88,210-216`）。`driver watch`：必填；它调用 `FeishuNotifySettings(nil)`，只读进程环境和 `driver.env`，空时报 `AGENT_FEISHU_NOTIFY_CHAT 未配置，watch 无处告警`（`cmd/driver/watch.go:76-82`）。需求网关：只读仓库值，用作项目专属需求群（`cmd/driver/feishu_gateway.go:207,627`）。取值优先级：仓库 env 有这个键就用仓库值，空值也算；否则用进程环境，设为空也算；最后用 `driver.env`（`internal/config/notify.go:30-37`） | 异常通知群 chat_id，仓库值同时是项目专属需求群，见[可选群通知](#可选群通知)。 | cmd/driver/onboard.go、cmd/driver/feishu_gateway.go、internal/projects/discover.go、cmd/driver/watch.go、internal/scheduler/notify.go、internal/config/notify.go |
| `AGENT_FEISHU_BOT_OPEN_ID` | 机器 `driver.env` 或进程环境 | 网关必填，缺失时报 `missing configuration: AGENT_FEISHU_BOT_OPEN_ID`（`cmd/driver/feishu_gateway.go:62-67`） | 本机器人的 open_id，见[飞书需求入口网关](#飞书需求入口网关)。 | cmd/driver/feishu_gateway.go |
| `AGENT_FEISHU_INTAKE_CHAT` | 机器 `driver.env` 或进程环境 | 网关必填，缺失时报 `missing configuration: AGENT_FEISHU_INTAKE_CHAT`；多个键缺失时用 `, ` 连接后一起报出（`cmd/driver/feishu_gateway.go:56-67`） | 共用需求群 chat_id。 | cmd/driver/feishu_gateway.go |
| `AGENT_FEISHU_INTAKE_USERS` | 机器 `driver.env` 或进程环境 | 网关必填。未设置或去空白后为空时报 `missing configuration: AGENT_FEISHU_INTAKE_USERS`（`cmd/driver/feishu_gateway.go:62-67`）；非空但解析不出 open_id（例如值只有一个逗号）时报 `AGENT_FEISHU_INTAKE_USERS must contain open_ids`（`cmd/driver/feishu_gateway.go:69-70`） | 可对话成员 open_id，逗号分隔。 | cmd/driver/feishu_gateway.go |
| `AGENT_FEISHU_APPROVERS` | 机器 `driver.env` 或进程环境 | 空（可选键，`cmd/driver/feishu_gateway.go:37`） | 审批人 open_id，逗号分隔；建票后在话题里 @ 他们。 | cmd/driver/feishu_gateway.go |
| `AGENT_FEISHU_INTAKE_PROJECT` | 机器 `driver.env` 或进程环境 | 空：项目选择卡片不预选（可选键，`cmd/driver/feishu_gateway.go:37`） | 群默认项目的仓库远端，只作预选值。 | cmd/driver/feishu_gateway.go |
| `AGENT_INTAKE_CLAUDE` | 机器 `driver.env` 或进程环境（网关、doctor）；`onboard` 只读进程环境 | 空时取 `PATH` 上的 `claude`；不是绝对路径时报 `AGENT_INTAKE_CLAUDE must be an absolute path to claude`（`cmd/driver/onboard.go:764-768`） | 需求助手与接入向导使用的 claude 可执行文件。 | cmd/driver/onboard.go、cmd/driver/doctor.go、cmd/driver/feishu_gateway.go、cmd/driver/onboard_wizard.go |
| `AGENT_INTAKE_PI` | 仓库 `agent-graph.env`、机器 `driver.env`、进程环境 | 空：需求助手走 claude/antigravity。仓库值优先，空时用网关级值（`cmd/driver/feishu_gateway.go:219-222`）；格式 `pi:<provider>/<model>:<thinking>`（`internal/intake/agent_pi.go:40-43`） | 让需求助手走 pi RPC 路径，见[模型可用性（OF-592）](#模型可用性of-592)。 | cmd/driver/doctor.go、cmd/driver/feishu_gateway.go |
| `AGENT_INTAKE_CONCURRENCY` | 进程环境（网关） | `2`，须为正整数（`cmd/driver/feishu_gateway.go:103-109,711`） | 网关同时运行的需求助手上限。 | cmd/driver/feishu_gateway.go |
| `AGENT_INTAKE_MAX_TURNS` | 进程环境（网关） | `30`，须为正整数（`internal/intake/gateway.go:25,154-158`） | 话题轮数达到上限时请求摘要并轮换会话。 | internal/intake/gateway.go |
| `AGENT_PROFILE` | 仓库 `agent-graph.env` | 取 `profiles.toml` 的 `default`（`internal/config/profiles.go:79-81`） | 选择机器模型方案，见[模型方案（profiles.toml）](#模型方案profilestoml)。 | internal/executor/entry.go、internal/config/profiles.go |
| `AGENT_TIER_DEFAULT` | 仓库 `agent-graph.env` 或方案 | 必填：`driver exec` 缺失或不是 `agent:model:effort` 时报 `repository profile requires default worker tier`（`internal/executor/entry.go:160-162`） | worker 首轮档位。 | cmd/driver/onboard.go、cmd/driver/driver_config.go、internal/executor/correction.go、internal/executor/entry.go、internal/scheduler/resolver_decide.go、internal/config/profiles.go |
| `AGENT_TIER_STRONG` | 仓库 `agent-graph.env` 或方案 | 空（`internal/executor/entry.go:109`） | 默认升档链的第二档；处置 Agent、correction、需求助手未配置专用档时回退到它。 | cmd/driver/onboard.go、cmd/driver/driver_config.go、cmd/driver/feishu_gateway.go、internal/executor/correction.go、internal/executor/entry.go、internal/scheduler/resolver_decide.go、internal/config/profiles.go |
| `AGENT_TIER_ESCALATE` | 仓库 `agent-graph.env` 或方案 | `0`（`internal/executor/entry.go:109` 的 `${AGENT_TIER_ESCALATE:-0}`）；只有 `1` 升档（`internal/executor/correction.go:395-400`） | correction 是否沿升档链升档，见[模型方案（profiles.toml）](#模型方案profilestoml)。 | cmd/driver/onboard.go、cmd/driver/doctor.go、cmd/driver/driver_config.go、internal/executor/correction.go、internal/executor/entry.go、internal/config/profiles.go、cmd/driver/feishu_gateway_query.go |
| `AGENT_TIER_CHAIN` | 仓库 `agent-graph.env` 或方案 | `default strong`（`internal/config/profiles.go:24,34-37`） | 升档链，空格分隔的小写档名。 | cmd/driver/driver_config.go、cmd/driver/doctor.go、internal/executor/entry.go、internal/config/profiles.go |
| `AGENT_TIER_<档名>` | 仓库 `agent-graph.env` 或方案 | 空；`AGENT_TIER_ESCALATE=1` 时链中每档都须配置（`internal/executor/entry.go:170-178`） | 升档链中 `<档名>` 的 `agent:model:effort`，档名取大写。读取处见上文与 `cmd/driver/doctor.go:1002`、`internal/executor/correction.go:379`。 | cmd/driver/doctor.go、internal/executor/correction.go、internal/executor/entry.go、internal/executor/executor.go、internal/executor/log.go |
| `<角色键或档键>_FALLBACK` | 仓库 `agent-graph.env` 或方案 | 空：不换候选（`internal/config/fallback.go:15`、`internal/config/profiles.go:177`） | 有序的兜底候选，见[模型兜底（OF-593）](#模型兜底of-593)。 | internal/config/fallback.go、internal/config/profiles.go |
| `AGENT_CORRECTION` | 仓库 `agent-graph.env` 或方案 | 空：依次取 `AGENT_TIER_STRONG`、`AGENT_TIER_DEFAULT`（`internal/executor/correction.go:49-52`） | correction 会话的档位。 | cmd/driver/driver_config.go、internal/executor/correction.go、internal/config/profiles.go |
| `AGENT_ROLE_RESOLVER` | 仓库 `agent-graph.env` 或方案 | 空：依次取 `AGENT_TIER_STRONG`、`AGENT_TIER_DEFAULT`（`internal/scheduler/resolver_decide.go:113-121`） | 处置 Agent 的档位。 | cmd/driver/driver_config.go、internal/scheduler/resolver_decide.go、internal/config/profiles.go |
| `AGENT_ROLE_RESOLVER_TOP` | 仓库 `agent-graph.env` 或方案 | 空；开启 `top` 终审时须显式配置（`internal/scheduler/resolver_decide.go:129-131`） | 终审档位，见[按规则自动批准扩 SCOPE 与放行](#按规则自动批准扩-scope-与放行of-467of-468)。 | cmd/driver/driver_config.go、cmd/driver/doctor.go、internal/scheduler/resolver_decide.go、internal/config/profiles.go |
| `AGENT_ROLE_INTAKE` | 仓库 `agent-graph.env` 或方案 | 空：取 `AGENT_TIER_STRONG`（`cmd/driver/feishu_gateway.go:79-82`） | 需求助手档位，候选只能是 claude 或 antigravity。 | cmd/driver/onboard.go、cmd/driver/doctor.go、cmd/driver/driver_config.go、cmd/driver/feishu_gateway.go、internal/config/profiles.go |
| `AGENT_ROLE_REVIEWER` | 仓库 `agent-graph.env` 或方案 | 空，空时不做 lane 2 异构审查。取值顺序：仓库结构化键，其次仓库 `_CMD`，最后方案结构化键（`internal/config/reviewer.go:39-68,74`） | 主审查的 `agent:model:effort`，只支持 codex 与 claude。 | cmd/driver/driver_config.go、cmd/driver/selftest.go、internal/executor/entry.go、internal/scheduler/crossreview.go、internal/config/profiles.go、internal/config/reviewer.go |
| `AGENT_ROLE_REVIEWER_CMD` | 仓库 `agent-graph.env` | 空，空时不做 lane 2 异构审查。取值顺序同 `AGENT_ROLE_REVIEWER`（`internal/config/reviewer.go:74`） | 旧式主审查命令，不参与兜底。 | cmd/driver/driver_config.go、cmd/driver/selftest.go、internal/executor/entry.go、internal/scheduler/crossreview.go、internal/config/reviewer.go |
| `AGENT_ROLE_REVIEWER_SMALL` | 仓库 `agent-graph.env` 或方案 | 空。取值顺序同上（`internal/config/reviewer.go:78`） | 小票审查的 `agent:model:effort`。 | cmd/driver/driver_config.go、cmd/driver/selftest.go、internal/executor/entry.go、internal/config/profiles.go、internal/config/reviewer.go |
| `AGENT_ROLE_REVIEWER_CMD_SMALL` | 仓库 `agent-graph.env` | 空。取值顺序同上（`internal/config/reviewer.go:78`） | 旧式小票审查命令。estimate 不大于 `AGENT_REVIEWER_SMALL_MAX_ESTIMATE` 且小票命令非空时用它，否则用主审查命令（`internal/executor/commands.go:156-157`）。 | cmd/driver/driver_config.go、cmd/driver/selftest.go、internal/executor/entry.go、internal/config/reviewer.go |
| `AGENT_REVIEWER_SMALL_MAX_ESTIMATE` | 仓库 `agent-graph.env` | `2`（`internal/executor/entry.go:109` 的 `${AGENT_REVIEWER_SMALL_MAX_ESTIMATE:-2}`） | 小票审查的 estimate 上限（含）。 | cmd/driver/driver_config.go、internal/executor/entry.go、cmd/driver/feishu_gateway_query.go |
| `AGENT_ROLE_SECOND_REVIEWER` | 仓库 `agent-graph.env` 或方案 | 空，空时不运行交叉复审。取值顺序同上（`internal/config/reviewer.go:39-68,82`） | 交叉复审的第二审查员，见[交叉复审（只记录，OF-342）](#交叉复审只记录of-342)。 | cmd/driver/driver_config.go、internal/executor/entry.go、internal/scheduler/crossreview.go、internal/config/profiles.go、internal/config/reviewer.go |
| `AGENT_ROLE_SECOND_REVIEWER_CMD` | 仓库 `agent-graph.env` | 空，空时不运行交叉复审。取值顺序：仓库 `AGENT_ROLE_SECOND_REVIEWER`，其次仓库 `AGENT_ROLE_SECOND_REVIEWER_CMD`，最后方案的 `AGENT_ROLE_SECOND_REVIEWER`（`internal/config/reviewer.go:39-68,82`） | 转人后与主审查交叉复审的第二个模型命令，经 stdin 读提示词，只记录不放行；`_CMD` 命令不参与兜底。见[交叉复审（只记录，OF-342）](#交叉复审只记录of-342)。 | cmd/driver/driver_config.go、internal/scheduler/crossreview.go、internal/executor/entry.go、internal/config/reviewer.go |
| `AGENT_MODE` | 仓库 `agent-graph.env`（本机 gear 可覆盖） | `manual`（`internal/executor/entry.go:199`；`internal/scheduler/top_resolver.go:17-18` 只认 `auto`）；其他值报 `AGENT_MODE must be manual or auto`（`internal/config/config.go:151-152`） | 手动或自动处置模式，见[手动与自动模式（OF-479）](#手动与自动模式of-479)。 | cmd/driver/driver_config.go、cmd/driver/gear.go、internal/executor/entry.go、internal/scheduler/top_resolver.go、internal/scheduler/discover.go、internal/config/config.go |
| `AGENT_AUTO_REVIEW` | 仓库 `agent-graph.env` | 空；`auto` 模式隐含 `scope`、`release`、`top`（`internal/scheduler/top_resolver.go:59-61`） | 逗号分隔的自动审批开关，见[按规则自动批准扩 SCOPE 与放行](#按规则自动批准扩-scope-与放行of-467of-468)。 | internal/executor/executor.go、internal/scheduler/top_resolver.go |
| `AGENT_MAX_IN_FLIGHT` | 仓库 `agent-graph.env` | `4`，须为正整数（`internal/config/config.go:154`）；模板 `templates/agent-graph.env.example` 填的是 `2` | 单仓库在途票上限，与 `driver.toml` 的 `max_in_flight` 全局上限同时生效（`internal/scheduler/scheduler.go:475`）。 | cmd/driver/driver_config.go、cmd/driver/feishu_gateway_query.go、internal/config/config.go |
| `AGENT_STALE_HOURS` | 仓库 `agent-graph.env` | `8`，须为正整数（`internal/config/config.go:158`） | 在途票超过这么多小时没有账本更新时，调度器交给处置 Agent（`internal/scheduler/scheduler.go:545`，原因 `in-flight ticket exceeded stale limit`）。 | cmd/driver/driver_config.go、cmd/driver/feishu_gateway_query.go、internal/config/config.go |
| `AGENT_SCOPE_AVOID` | 仓库 `agent-graph.env` | 开启：只有 `0` 关闭（`internal/scheduler/scope.go:34`） | 认领时按 SCOPE 避让在途票，见本文开头的“SCOPE 避让”。 | internal/scheduler/scheduler.go、internal/scheduler/scope.go、internal/scheduler/runtime.go |
| `AGENT_SCOPE_SHARED` | 仓库 `agent-graph.env` | 空（`internal/scheduler/scope.go:98`） | 不参与 SCOPE 避让的共享文件，空格分隔的路径或 glob。 | internal/scheduler/scope.go |
| `AGENT_LANE2_GLOBS` | 仓库 `agent-graph.env` | 空（`internal/mergechannel/channel.go:24`）；需求网关预判 lane 时另加 `scripts/agent-gates/*`（`cmd/driver/feishu_gateway.go:239`） | 命中即 lane 2；合并通道见 lane 不是 2 且未批准时要求复核。 | cmd/driver/feishu_gateway.go、internal/mergechannel/channel.go |
| `AGENT_LANE2_MANUAL_GLOBS` | 仓库 `agent-graph.env` | 空（`internal/mergechannel/channel.go:24,36-40`） | 命中时须处置 Agent 复核批准才合并；也在交叉复审禁改范围内。 | internal/mergechannel/channel.go、internal/scheduler/crossreview.go |
| `AGENT_LANE3_GLOBS` | 仓库 `agent-graph.env` | 空（`internal/mergechannel/channel.go:24,34-35`） | 命中即 lane 3，必须由人合并；自动扩 SCOPE 与放行也拒绝命中的路径。 | cmd/driver/driver_config.go、cmd/driver/feishu_gateway.go、cmd/driver/feishu_gateway_query.go、cmd/driver/release.go、internal/executor/entry.go、internal/mergechannel/channel.go、internal/scheduler/crossreview.go、internal/scheduler/notify.go、internal/scheduler/top_resolver.go、internal/scheduler/resolver.go |
| `AGENT_LANE2_AUTOMERGE` | 仓库 `agent-graph.env` | 空：lane 2 须复核批准；只有 `1` 自动合并（`internal/mergechannel/channel.go:21-22`） | lane 2 PR 是否自动合并。 | cmd/driver/driver_config.go、cmd/driver/feishu_gateway_query.go、internal/mergechannel/channel.go |
| `AGENT_CROSS_REVIEW_FORBIDDEN_GLOBS` | 仓库 `agent-graph.env` | 空（`internal/scheduler/crossreview.go:378`） | 交叉复审额外的禁改范围，见[交叉复审（只记录，OF-342）](#交叉复审只记录of-342)。 | internal/scheduler/crossreview.go |
| `AGENT_INSTALL_CMD` | 仓库 `agent-graph.env` | 执行器：`true`（`internal/executor/entry.go:109` 的 `${AGENT_INSTALL_CMD:-true}`）；合并结果 gate：空，空时不运行安装（`internal/mergechannel/gate.go:61,86`）；`selftest`：空串 `""`，直接取 `repo.Env["AGENT_INSTALL_CMD"]`（`cmd/driver/selftest.go:153`） | 在新检出里装依赖的命令。 | internal/mergechannel/gate.go、cmd/driver/selftest.go、internal/executor/entry.go |
| `AGENT_MERGE_PRECHECK_CMD` | 仓库 `agent-graph.env` | 空：不预检（`internal/scheduler/merge.go:303-305`） | 每次合并尝试前运行的预检命令，见[部署屏障与 Agent 处置](#部署屏障与-agent-处置)。 | cmd/driver/driver_config.go、internal/scheduler/merge.go |
| `AGENT_DEPLOY_WORKFLOW` | 仓库 `agent-graph.env` | 空；与 `AGENT_SMOKE_CMD` 都空且未自部署时没有部署屏障（`internal/scheduler/deployment.go:41-44`） | 合并后等待成功的部署 workflow，见[部署屏障与 Agent 处置](#部署屏障与-agent-处置)。 | cmd/driver/onboard.go、cmd/driver/driver_config.go、internal/scheduler/deployment.go |
| `AGENT_SMOKE_CMD` | 仓库 `agent-graph.env` | 空（`internal/scheduler/deployment.go:41-44`） | 部署后冒烟命令，退出 0 即通过。 | cmd/driver/onboard.go、cmd/driver/driver_config.go、internal/scheduler/deployment.go |
| `AGENT_SELF_DEPLOY` | 仓库 `agent-graph.env` | 空；只接受 `1`，且要求没有 workflow、有 smoke（`internal/scheduler/deployment.go:31,35`） | 合并后由 driver 自部署，见[自部署（OF-152）](#自部署of-152)。 | cmd/driver/driver_config.go、internal/scheduler/deployment.go |
| `AGENT_DEPLOY_AUTO_RERUN` | 仓库 `agent-graph.env` | 空：不重跑；只接受 `1` 且须配置 workflow（`internal/scheduler/deployment.go:32-33`） | 部署 workflow 失败后自动重跑一次。 | cmd/driver/driver_config.go、internal/scheduler/deployment.go |
| `AGENT_DEPLOY_ABSENT_MINUTES` | 仓库 `agent-graph.env` | `30`；`0` 不限时（`internal/scheduler/deployment.go:103-106`） | 一直没有部署运行时，等多少分钟后转处置 Agent。 | internal/scheduler/deployment.go |
| `AGENT_WORKER_SKILLS` | 仓库 `agent-graph.env` | 空：不插入加载指令（`internal/executor/entry.go:109,191-197`） | worker 开工前加载的技能，逗号分隔。 | internal/executor/entry.go |
| `AGENT_WORKER_IDLE_MINUTES` | 进程环境（`driver exec`） | `15` 分钟（`internal/executor/entry.go:90`） | worker 终端空闲看守周期，见[内置定时协调与恢复](#内置定时协调与恢复)。 | internal/executor/entry.go |
| `AGENT_WORKER_MAX_MINUTES` | 进程环境（`driver exec`） | `120` 分钟（`internal/executor/entry.go:91`） | 单次派工的最长运行时间。 | internal/executor/entry.go |
| `AGENT_WORKER_AUTO_SCOPE` | 进程环境 | 关闭：只有 `1` 启用（`internal/executor/executor.go:550`） | 手动模式下按白名单自动扩 SCOPE；写进 `agent-graph.env` 不生效。 | internal/executor/executor.go |
| `AGENT_HEARTBEAT_TIMEOUT_MINUTES` | 进程环境（`driver serve`） | `5` 分钟（`internal/orca/heartbeat.go:19,49-52`） | 执行器与处置心跳的过期阈值。 | internal/orca/heartbeat.go |
| `AGENT_DRIVER_STATE_ROOT` | 进程环境 | `~/.local/state/orca-factory`（`internal/config/config.go:178-184`、`cmd/driver/main.go:115-122`、`internal/executor/entry.go:261-268`、`internal/scheduler/runtime.go:139-146`、`internal/maintenance/maintenance.go:20-27`） | driver 状态根目录（心跳、gear、模型登记、日志等）。 | cmd/driver/main.go、internal/executor/entry.go、internal/scheduler/runtime.go、internal/maintenance/maintenance.go、internal/config/config.go |
| `AGENT_ORCA_BIN` | 机器 `driver.env` 或进程环境 | `~/.local/bin/orca`；须为绝对路径（`internal/runx/runx.go:105-114`） | Orca CLI 路径，不查 `PATH`。 | cmd/driver/driver_config.go、internal/runx/runx.go |
| `AGENT_MODEL_PROXY_URL` | 进程环境优先，其次机器 `driver.env` | 空：不走代理；须为 http(s) URL（`internal/config/config.go:348-369`） | 本机模型代理地址，见[模型代理与中转站](#模型代理与中转站agent_model_proxy_urlagent_model_proxy_token)。 | cmd/driver/doctor_bootstrap.go、internal/config/config.go |
| `AGENT_MODEL_PROXY_TOKEN` | 进程环境优先，其次机器 `driver.env` | 空：隔离角色使用现有 Claude 登录（`internal/config/config.go:377-393`） | 中转站凭证，只给隔离角色；其他子进程剔除它（`internal/agentcli/registry.go:160`）。 | internal/executor/commands.go、internal/agentcli/registry.go、internal/config/config.go |
| `AGENT_REPO_PATH` | 进程环境 | `driver prune-worktrees` 必填，为空时输出 `prune: AGENT_REPO_PATH required` 并退出 1（`internal/worktree/prune.go:85-89`）；`core/agent-graph.sh:10` 把它默认设为主检出路径 | 主检出路径，见 [prune-worktrees 契约](../docs/specs/prune-worktrees-contract.md)。 | internal/worktree/prune.go |
| `AGENT_RUN_WORKTREE_PREFIX` | 进程环境（取仓库 env） | `driver prune-worktrees` 必填，为空时输出 `prune: AGENT_RUN_WORKTREE_PREFIX required` 并退出 1（`internal/worktree/prune.go:85-89`）；模板值 `auto-agent-linear-scan-` | 运行 worktree 名前缀，见 [prune-worktrees 契约](../docs/specs/prune-worktrees-contract.md)。 | internal/worktree/prune.go |
| `AGENT_RUN_MAX_AGE_HOURS` | 进程环境 | `24`（`internal/worktree/prune.go:96`）；非十进制整数时输出 `prune: invalid integer …` 并退出 1（`internal/worktree/prune.go:102-105`） | 运行 worktree 的最大保留时长（小时）。 | internal/worktree/prune.go |
| `AGENT_PRUNE_BUDGET_SECONDS` | 进程环境 | `60`（`internal/worktree/prune.go:96`）；非十进制整数时输出 `prune: invalid integer AGENT_PRUNE_BUDGET_SECONDS: <值>` 并退出 1（`internal/worktree/prune.go:102-105`） | 单次清理的时间预算（秒）。 | internal/worktree/prune.go |
| `AGENT_PRUNE_MAX_PER_RUN` | 进程环境 | `5`（`internal/worktree/prune.go:96`）；非十进制整数时输出 `prune: invalid integer AGENT_PRUNE_MAX_PER_RUN: <值>` 并退出 1（`internal/worktree/prune.go:102-105`） | 单次最多清理的 worktree 数。 | internal/worktree/prune.go |
| `DRIVER_STATUS_FILE` | 进程环境 | `<os.TempDir()>/orca-factory-driver-status.json`（`internal/status/status.go:122-126`） | 状态缓存路径。设置后状态缓存读写这个路径，读取时也不再读推送视图（`internal/status/status.go:199`）。 | internal/status/status.go |

## 可调参数（driver.toml）

`~/.config/orca-factory/driver.toml` 除了 `max_in_flight`、`factory_root`、`[token_bucket]` 之外，还可以在 `[scheduler]`、`[github]`、`[orca]`、`[ledger]` 各节里覆盖驱动器的硬参数。每节只写要改的字典，其余保留内置默认值。时长用 TOML 字符串（如 `"5m"`、`"30s"`），比例用 0 到 1 的小数。已部署 driver.toml 中残留的 `[linear]` 节不再被读取，加载时忽略，可以删除。

`factory_root`（支持 `~/` 展开）是本机 orca-factory 生产检出路径，
调度器与飞书需求网关的项目发现（OF-42、OF-43）用它运行 `<factory_root>/bin/orca-factory check --ref origin/main <仓库路径>`
核对候选仓库的流水线；缺省时发现结果把全部仓库判为不接管，调度器不领任何票。
`repositories` 已删除（OF-43）。旧文件中残留的该键被忽略，不影响加载；部署后从 `driver.toml` 删去即可。

`[agents.<名称>]` 节登记模型角色可用的 agent CLI（`binary`、`probe_args`、`review_args`、`correction_args`、`relay`）。`probe_timeout` 设定该 agent 单次模型探测的期限，取 TOML 时长字符串，须大于 0 且不超过 `"240s"`，不写时为 120 秒；取值无效时 driver.toml 加载失败。`review_timeout` 设定该 agent 单次 reviewer 会话的期限，格式相同，须大于 0 且不超过 `"60m"`，不写时为 10 分钟；reviewer 取实际选中的候选 agent 的值，主选冷却选中兜底、或模型不可用后重试下一个候选时，都换成该候选的值。Gate、correction 与 cross review 的期限不受影响。`unquoted_review_args` 取布尔值，不写时为 `false`；为 `true` 时 reviewer 命令按 `review_args` 展开后用空格直接拼接，不加 shell 引号（内置 `claude`、`codex` 取 `true`），并且只在模型与 effort 可按字面读回时才从该命令恢复 reviewer 的 model 与 effort。`review_prefix` 取字符串，不写时为空，原样加在 reviewer 命令最前面，不做转义或校验（内置 `codex` 取 `"env -u ORCA_PANE_KEY -u ORCA_AGENT_HOOK_PORT -u ORCA_AGENT_HOOK_TOKEN "`）。`extended_context` 取布尔值，不写时为 `false`；与 `unquoted_review_args = true` 同用时，带 `[1m]` 后缀的模型（如 `opus[1m]`）也可从 reviewer 命令按字面读回（内置 `claude` 取 `true`）。声明与内置相同参数和这三个键的自定义 agent，生成的命令与内置一致。`[agents.claude]` 或 `[agents.codex]` 整节替换同名内置 profile，未写的键不继承内置值。

```toml
max_in_flight = 20
factory_root = "~/github/orca-factory"

[scheduler]
unregistered_grace = "3m"   # 认领后等执行器登记的宽限

[github]
http_timeout = "30s"

[orca]
worker_start_wait = "5m"    # worker-start 的 agent 就绪窗口
call_timeout = "30s"        # 其他 orca 调用的默认超时

[ledger]
flush_interval = "10m"
```

不写 `[tuning]` 各节时，所有值取上表默认值，行为与改动前一致。

## 飞书需求入口网关

`orca-factory-driver feishu-gateway` 独立运行官方 Go SDK 长连接，订阅
`im.message.receive_v1`，断线自动重连，SIGTERM/SIGINT 取消连接并退出。
它只处理共用需求群和各项目专属群内 @ 本机器人发起的新话题。名单外回复“无权限”；白名单内的消息交给
需求整理 Agent（角色 `scripts/agent-gates/roles/intake-chat.md`），Agent 的回复原文
作为话题回复。

需求整理 Agent 每轮在 bwrap 沙箱里运行（OF-325），机器要装 `bubblewrap`；找不到或启动
失败时这一轮报错，不退回无沙箱运行。沙箱根目录只读，里面只有只读的系统目录（`/usr`、`/bin`、`/sbin`、
`/lib`、`/lib64`、`/etc`）和检出，`/tmp` 为空，家目录只有 `~/.claude` 与 `~/.claude.json`，
看不到 `driver.env`、`~/.ssh`、其他仓库和沙箱外进程。
网络没有隔离，模型调用需要它。Agent 仍共用本机的 Claude 登录和 `~/.claude`，这两项在
沙箱内可读写。检出的 git 目录不可见，所以 Agent 拿不到 git 状态；`.intake/` 和检出更新
由网关在沙箱外完成。

Agent 回复带 `intake-draft-v1` 草稿时（OF-15），网关先校验：必填字段、SCOPE 每个
glob 在检出中有匹配、依赖票号在账本中存在且已纳管、多张票之间不成环（OF-555）。
正文的现状、断言、依赖说明和每条要做是用户自由文本，其中任何一行不能是 `#` 标题、
`CHECK` / `SCOPE` / `要做` / `CHECK_*` 字段行、`阶段` / `归属` 协议行，也不能以
`intake-chat-v1`、`merge-handoff-v1`、`merge-progress-v1` 开头；夹带这类行的草稿被拒绝，
原因写明哪个字段。不通过时把原因
作为 `[网关]` 前缀的下一轮输入交还 Agent（每条消息最多 2 次），需求人看不到。通过后
网关按该项目 `AGENT_LANE2_GLOBS` / `AGENT_LANE3_GLOBS` 计算 lane（不采信草稿），发票面
摘要，会话进入“待确认”。摘要之后网关在同一话题再发一张蓝色“待确认 · N 张票”卡片
（OF-723）：每张票一段纯文本（标题；`LANE n · SCOPE k 个文件 · 依赖：票号或无`），按钮
「确认提交」，末行“仅需求人可确认；也可回复“确认提交””。按钮 callback 值带 `action`=
`intake_confirm`、`thread`=话题根消息 ID、`draft`=草稿指纹（会话 `Draft` 的 JSON 做
SHA-256 取前 12 个十六进制字符）。只有需求人按下生效：按下时依次核对需求人 → 话题是否
关闭 → 按下人是否仍在需求白名单 → 指纹（草稿已被新草稿替换则不符），任一不过只回 toast、
不建票；非需求人一律得到“仅需求人可以确认提交”。回调不读磁盘：网关每次写会话时（及启动
时）把需求人、状态、草稿指纹、最后消息时间记在内存，回调只查这份记录；返回后在话题锁内
重读会话再核一次。
按下与发“确认提交”走同一段逻辑，回复发到卡片所在话题，随后卡片换成无按钮的“已提交”卡片，
列出票号；文字回复失败也换卡片。卡片是否写“已提交并放行”按账本判定：每张票都带
`ready-for-agent` 标签才写（含其他审批人已放行的情况）。已提交的话题再按不重建票。只有需求人发“确认提交”或按确认卡片才建票：已纳管、Todo、不打
`ready-for-agent`，正文带提出人与 `intake-chat-v1: <话题ID>` 标记；多张票按依赖顺序
创建。建票前按标记查账本，已存在的票不重建，所以重复确认或重启不会重复建票。建票后
回复票号与记录链接，并 @ `AGENT_FEISHU_APPROVERS` 中的审批人，末行提示可点卡片或发
`批准 <票号>`。随后逐票读账本，对仍可批准的票（未放行、Todo、`review.check` 不拒绝，
lane 按当时检出重算，不是 3）在话题里发一张“待审批 OF-N”卡片：票标题、LANE 与 SCOPE
文件数（检出中被 SCOPE 匹配的文件数，不是 glob 条数）、@ 审批人，按钮「批准放行」
「驳回」（驳回须在输入框填理由）与「打开票据」（OF-721）。只有
`AGENT_FEISHU_APPROVERS` 中的人按下生效，其他人只得到“无审批权限”提示；按下后的核对
与写入和下面的文字命令相同，写入后卡片换成无按钮的已处理卡片，已处理过的票再按只换
卡片、不写第二条事件。卡片发送失败只在 stderr 记录，文字命令仍可用。已提交的话题里
需求人重发“确认提交”，会给仍待放行的票补发卡片。需求人也在
`AGENT_FEISHU_APPROVERS` 中时，确认提交即按下面的审批规则逐票放行（事件同人工批准），
lane 3 与缺 SCOPE 仍不放行，回复列出未放行的票与原因并照常 @ 审批人；仍待放行的
lane 1/2 票（如加标签失败）同样收到卡片。已提交的话题里该需求人再发“确认提交”只补
放行，不重建票、不写第二条事件（OF-720）。
会话为“已提交”时，`[网关] 本话题已提交：<票号 标题；…>。` 作为交给 Agent 的每轮输入的
首行（在滚动摘要之前），并说明放行以审批人与账本为准。已提交的话题里审批人（有无 @ 都
可）只发口语放行词——去掉消息里所有真实 @（按飞书事件 `mentions` 中每个提及的 key 各删一
次，机器人与真人都删）、首尾空白与末尾 `。！!~～` 后恰为 `放行`、`批准`、`同意`、`通过`、`同意放行`、
`批准放行`、`可以放行` 之一——时不转 Agent，网关逐票读账本：已带 `ready-for-agent` 的票
先回复“OF-N 已放行”，`review.check` 拒绝时回复原因，其余重发待审批卡片并提示点卡片或发
`批准 OF-N`。不在 `mentions` 里的手写 `@` 文字（包括与被提及人同名的手写 `@名字`，以及删一次后仍剩下的手写 key 文字如 `@_user_1`）保留，
整句因此不在词表内，照常交给需求助手。口语本身不放行、不写账本；非审批人、未提交的会话或
其他文本照常交给 Agent（OF-722）。

审批人放行或驳回（OF-16）：消息去掉 @ 机器人与首尾空白后恰为 `批准 OF-N` 或
`驳回 OF-N <理由>` 时按审批命令处理。群里顶层须 @ 机器人；网关开过会话的话题内
无需 @。只有 `AGENT_FEISHU_APPROVERS` 中的发送者生效，其他人只得到“无审批权限”。
网关按票号前缀找到项目账本，读取票后核对：正文带 `intake-chat-v1` 标记、状态 Todo、
未打 `ready-for-agent`；批准时按票面 SCOPE 与项目 lane glob 在检出上重新计算 lane，
不读票面“LANE 预判”文本，结果为 3 时回复“lane 3 需人工实现，不放行”，票面没有 SCOPE
也不放行。通过后先写一条事件（`批准：<审批人 open_id> <时间>`，驳回另带压成一行的
`理由：`），再加 `ready-for-agent` 或把状态改为 Canceled，回复审批人，并在票的
原话题里 @ 需求人告知结果。已放行的票再批准、已取消的票再驳回只回复现状，不再写账本；
事件已存在时不重复写，所以两次写之间崩溃后重发命令也只补上标签或状态。

转人票使用 `放行 OF-N` 或 `取消 OF-N <理由>`，仍要求发送者在
`AGENT_FEISHU_APPROVERS` 中；顶层消息须 @ 机器人，网关开过会话的话题内无需 @，
与已有审批命令相同。`放行` 不接尾随文本，`取消` 必须带非空理由，其他写法按普通
消息处理。这两条命令不要求票据带需求入口标记或处于 Todo，执行前按票号重读账本与
评论，核对最新 `resolver-state` 的 phase 为 human。放行追加同一条包含操作者、
时间和保留最新 attempt 的 waiting 记录的评论，由调度器下一轮重新派处置 Agent；
不合并、不改标签、不跳过 gate、审查或 CI。票面缺 `LANE 预判`、票面任一 `LANE 预判`
或最新 `merge-handoff-v1` 的 lane 为 3、最新 resolver-state、merge-handoff-v1 或
merge-progress-v1 解析失败均拒绝；部署屏障 paused 时回复走 `resume-deployment`。
没有 resolver-state 或 phase 不是 human 时回复当前状态。取消先写操作者、时间、
理由事件，再改为 Canceled；事件已存在时不重复写，崩溃后重发只补状态，已是
Canceled 则只回复现状。“转人”类别通知列出这两条可用命令，“证据冲突”和“部署失败”
通知不列出。人工恢复的记录格式见前面的转人恢复小节。

转人票还可以用 `裁定 OF-N <理由>` 和 `扩SCOPE OF-N <路径...>`（OF-354），授权和拒绝条件与
`放行` 相同。裁定追加两条事件：先写 operator 来源的 `裁定理由：<折叠成单行的理由>`，再写 driver 来源的 `裁定：<操作者> <时间>` 与 waiting 回执。
扩SCOPE 只接受仓库内的字面路径（不含 glob 和 `..`），命中项目 `AGENT_LANE3_GLOBS` 时拒绝。
它先把路径并入票面 SCOPE，再写操作者、路径和 waiting 回执。两者都由下一个处置 Agent 接着做。

最新 `resolver-state` 为 human 时，转人通知是交互卡片，按钮为放行、同意扩 SCOPE（处置 Agent
声明了 `scope` 才显示）、裁定和取消票，理由写在卡片输入框。回调在 3 秒内只回 toast，账本读写在
回调之后，与文字命令走同一判定。同意扩 SCOPE 的路径从账本最新回执读取，不从卡片取。卡片带
`attempt`，票已进入下一次处置时回复卡片已过期；同一原因再次转人时 attempt 变化，会发新卡片。
按卡片作出的决定写入账本后，这张卡片更新为已处理状态；更新失败时以账本为准。文字命令不更新卡片，
之后再按这张卡片会被拒绝。没有 `resolver-state` 的转人票（比如合并通道直接转人）仍发文本通知。
理由写入事件前折叠为单行，理由内容不会成为状态记录。

已开通 `im:message.group_msg` 后，话题内无需 @ 也能继续对话：该话题已有网关自己开的
会话、会话未关闭、发送者在名单内，三者同时成立才续接；否则静默丢弃，不回复、不写
任何状态。开新话题仍须 @ 机器人；只按 `root_id` 是否存在判断话题是不正确的，
事件中的 `thread_id` 才是既有话题身份。对收到的 message_id 使用 `reply_in_thread=true`
即可创建或延续该话题。

每个话题是一次会话，以话题根消息 ID 为键：不带 `thread_id` 的消息自己成为根，
带 `thread_id` 的消息的 `root_id` 指向根。会话状态保存在状态目录的
`intake/<根消息ID>.json`（claude 会话 ID、需求人 open_id、状态、最后消息时间、
发言人映射）。
同一话题串行处理；全局同时运行的 Agent 不超过 `AGENT_INTAKE_CONCURRENCY`，
其余排队并先回复“排队中”。7 天无消息的话题关闭，再 @ 时提示重新发起。
Agent 失败或超过 5 分钟时回复“处理失败，请重试”并在 stderr 记录，会话保留。

消息通过白名单、会话与去重判断、即将交给 Agent 时（含排队中的消息，也含
“结束/取消”命令），网关先给这条消息加 👍（THUMBSUP）再处理，让需求人分辨
“已收到”和“从未送达”；被静默丢弃的消息、名单外的“无权限”回复、非文本消息
不加。加表情失败只记 warn，不阻断处理，也不重试到下一次投递。

网关在每轮输入前加发言人标签：需求人为“[需求人]”，其他白名单成员按会话内首次
发言顺序标“[成员2]”“[成员3]”…，编号持久于会话文件。Agent 回复（去首尾空白后）
恰为 `<无需回复>` 时网关不发消息，但仍更新会话最后消息时间。话题内消息文字
（去首尾空白后）恰为“结束”或“取消”时，网关不调用 Agent，把会话置为已关闭并
回复“已结束本话题的需求整理”；此后该话题内消息按已关闭会话处理。

会话轮数达到网关进程环境变量 `AGENT_INTAKE_MAX_TURNS`（正整数，默认 30）时，网关在同一 claude 会话内
追加一轮 `[网关]` 前缀的摘要请求，要求 Agent 只输出 `intake-summary-v1` 代码块
（需求摘要、已定决策、未决问题、当前草稿四项）。回复带合格代码块时，网关轮换到
一个新的 claude 会话 ID 并把摘要作为新会话首轮输入的前缀，此后该话题继续用新 ID；
回复不合格时保留原会话，轮数退回到上限的一半（向下取整），仅在 stderr 记录告警，
下一轮消息仍用原 ID 续聊；再次请求摘要要等轮数重新达到上限，不是每轮都重试。

每轮执行一次 `claude -p --output-format json`：首轮 `--session-id <新ID>`，之后
`--resume <ID>`；消息正文经 stdin 传入。Agent 的安全边界：

- 工作目录是只读检出 `~/.cache/orca-factory/intake/<编号前缀>/checkout`（每个项目独立，
  不互相共享 `origin/main` 状态），为来源仓库的分离 HEAD worktree；每个新会话开始前
  fetch 并切到 `origin/main`。
- `--tools Read,Grep,Glob,Skill`，`--restricted`（文件工具限于工作目录，忽略用户、
  项目和本地 settings 及其 hooks），`--permission-mode dontAsk`（需授权的调用直接拒绝），
  `--strict-mcp-config`（不加载 MCP），`--settings` 再拒绝读取 `~/.claude`、`~/.config`、
  `~/.local/state`、`~/.ssh`、`/proc`。
- 环境默认只含 `PATH` 与 `HOME`；配置中转站地址与凭证时另带 `ANTHROPIC_BASE_URL` 和
  `ANTHROPIC_AUTH_TOKEN`。模型与 effort 通过 `--model`、`--effort` 传入。
  飞书、GitHub 凭据不进入 Agent 进程。
- `--restricted` 不加载用户技能目录，grilling 技能因此不可用；角色说明自带追问规则。

### 需求助手的 antigravity 候选（OF-686）

`AGENT_ROLE_INTAKE` 与 `AGENT_ROLE_INTAKE_FALLBACK` 的候选可以是 `claude` 或
`antigravity`，不支持 `codex`。antigravity 回合运行 `driver.toml` 中
`[agents.antigravity]` 的 `binary`（PATH 上查找），参数取两个模板：

```toml
[agents.antigravity]
binary = "agy"
intake_args = ["--print={prompt}", "--model", "{model}", "--effort", "{effort}", "--output-format", "json", "--mode", "plan", "--settings", "{\"allowNonWorkspaceAccess\":false,\"permissions\":{\"deny\":[\"command(*)\",\"mcp(*)\",\"write_file(*)\"]}}"]
intake_resume_args = ["--print={prompt}", "--conversation", "{conversation}", "--model", "{model}", "--effort", "{effort}", "--output-format", "json", "--mode", "plan", "--settings", "{\"allowNonWorkspaceAccess\":false,\"permissions\":{\"deny\":[\"command(*)\",\"mcp(*)\",\"write_file(*)\"]}}"]
```

- `intake_args` 开始新会话，`intake_resume_args` 续接 `{conversation}` 指定的 agy 会话。
  两项缺一时 antigravity 回合失败。driver 不追加任何 agy 参数，模板须自带
  `--output-format json`、`--mode plan` 与 `--settings` 拒绝规则。消息经 `{prompt}` 传入，
  须用 `--print=` 连写形式，以免以 `-` 开头的消息被当成参数。模型和 effort 为空时去掉对应参数。
- agy 没有系统提示参数：新会话的首条消息前附上检出中的 `scripts/agent-gates/roles/intake-chat.md`
  全文。提示词内容不变。
- 凭证保护由 agy 强制执行（agy 1.5.18 实测，2026-11-28）：`read_file` 读
  `~/.gemini/antigravity-cli/antigravity-oauth-token` 报 `Matches hardcoded system protection boundary rule`；
  上面的拒绝规则让 `wc -c`、`ls` 等命令报 `Matches user-configured deny rule`；`allowNonWorkspaceAccess=false`
  下读工作区外的文件需要批准，`--print` 无法批准，按拒绝处理。工具被拒时 agy 的 `response` 常为空，该轮按失败处理。
- 沙箱与 Claude 回合相同，只是 HOME 下的内容不同：`~/.gemini/antigravity-cli` 换成
  `<state root>/intake-antigravity`（0700），其中只绑定真实目录里的 `antigravity-oauth-token`。
  agy 的 `brain/`、`conversations/`、历史与设置因此只含需求助手自己的会话，其他 agy 会话、`~/.gemini` 其他文件、
  `~/.claude` 与 `~/.codex` 都不在沙箱里。环境只含 `HOME` 与 `PATH`。
  超时、取消与进程组处理与 Claude 回合共用。
- 回复取 agy JSON 的 `response`（去掉首尾空白），`status` 须为 `SUCCESS`，`conversation_id` 须为 UUID；
  录制样本见 `testdata/recorded/agy-print-json-result.json`。

#### 需求助手会话固定

会话固定在首轮实际运行的 agent 上。首轮可以在 claude 与 antigravity 候选之间回退；
antigravity 首轮成功后，网关写 `~/.local/state/orca-factory/intake-agents/<会话ID>.json`
（随 `AGENT_DRIVER_STATE_ROOT` 改根目录），内容为
`{"agent":"antigravity","conversation":"<agy 会话ID>"}`。claude 首轮成功时删除同名记录。
没有记录的会话（含本功能上线前的全部会话）属于 claude，行为与原来相同。

续轮只在会话所在 agent 的候选中选择与回退，不换到另一个 agent。antigravity 会话的候选
全部冷却时，该轮直接失败，不启动 claude；claude 会话的候选全部冷却时仍用第一个候选，
与原来相同。配置中已没有会话所在 agent 的候选时，该轮失败。滚动摘要换新会话ID 后重新选择 agent。
接入 Agent 只运行 claude：主选不是 claude 时取兜底中第一个 claude 候选，没有 claude 候选时接入失败。

每轮调用 Agent 前，网关把该项目票据主账本的在途票（不含已关闭的
Done/Canceled/Duplicate）写入检出根目录 `.intake/tickets.md`：每行票号、状态、标题、
依赖票号（OF-33），以及标签、归属与阶段（OF-427）。归属与阶段只取 120 秒内的本项目
调度快照，快照过期或缺失时写“未知”，不猜测。该文件只读给 Agent，经检出的 `.git/info/exclude`（worktree 取
`git rev-parse --git-path info/exclude` 的路径）忽略，不进 git。账本读取失败时文件
保留上一份、首行注明“账本读取失败，内容可能过期（时间）”，不阻断对话。

### 运行证据查询（OF-427）

Agent 可在回复中输出 `intake-query-v1` 结构块，请求只读运行证据。网关在沙箱外执行查询，
把结果作为 `[网关]` 前缀的下一轮输入交回同一会话（claude `--resume` 或 pi RPC 续接），
直到 Agent 给出不带查询块的最终回答。查询块和证据不在话题中显示。

```intake-query-v1
{"queries": [{"op": "status"}, {"op": "ticket", "ticket": "OF-12"}, {"op": "logs", "ticket": "OF-12", "since": "2h"}]}
```

| op | 来源 | 返回 |
| --- | --- | --- |
| `status` | `driver status` 推送快照 | 本项目各票的归属、阶段、stage、blockedReason、队列与部署状态 |
| `config` | 查询时读取的项目 `origin/main` 上 `agent-graph.env`（无 `origin/main` 时为工作区文件）与维护状态 | 各角色模型档位、候选与 lane 相关限制、维护模式；`sourceGeneratedAt` 是该文件在 `origin/main` 上最后一次提交的时间（无 `origin/main` 时为文件修改时间），不证明调度器已采用该配置 |
| `maintenance` | `driver maintenance status` | 维护模式、`writersActive`、`sessionsActive` |
| `ticket` | 本项目账本实时读取 | 状态、标签、依赖、纳管、held、链接，以及账本归属事件推出的归属与阶段 |
| `logs` | 本项目 executor/resolver 日志，以及 `repo` 为本项目检出路径或 `repository` 为本项目 `AGENT_GH_REPO` 的 scheduler 记录 | 必要事件字段，凭据形态文本已脱敏；executor/resolver 日志只带仓库名，账本项目行（含停用）或本机仓库中另有同名仓库时，只读 scheduler 记录并注明 |

边界：

1. 项目取自会话绑定。请求只接受 `op`、`ticket`、`since`；带命令、路径、仓库等其他字段时整块拒绝。`ticket` 的前缀必须是本项目前缀；不同仓库的同名票号不会混读。
2. 每条证据带 `collectedAt`、`source`、`sourceGeneratedAt`、`outcome`（ok、empty、partial、failed、rejected）、`complete` 和 `stale`。状态快照超过 120 秒标为过期，`sourceGeneratedAt` 保留快照自身的生成时间。
3. 日志默认最近 30 分钟，允许 1 分钟至 24 小时，按时间稳定排序，最多 200 条，超出时省略较早记录并给出 `omittedOlder`。单条证据数据最多 64 KiB，按 UTF-8 边界截断并标 `truncated`。
4. 每次查询限时 10 秒；每条用户消息最多执行 4 次查询，合计不超过 45 秒。计时从本条消息第一次请求查询开始，按实际经过时间计算，包含 Agent 续答和草稿修正轮次。本条消息开始查询后，续答和草稿修正轮次都在该时限截止；超时时网关回复未能在时限内答复。草稿校验失败后的修正轮次共用同一额度。某次查询超时后，本条消息不再执行查询。额度用尽后 Agent 再答一轮；仍带查询块时网关删去该块，并在回复末尾注明未继续查询。
5. 查询不写账本、不打标签、不派工、不控制服务；失败只作为证据返回。快照中的归属和阶段不证明 worker 存活。建票仍走 `intake-draft-v1` 确认提交或 `draft_ticket` 代建，放行仍由审批人批准。

在飞书开发者后台启用应用机器人，将事件订阅方式设为“使用长连接接收事件”，添加
`im.message.receive_v1`，申请 `im:message.group_at_msg:readonly` 和
`im:message:send_as_bot` 权限，发布应用版本并完成管理员审批，再把机器人加入需求群。
无需配置公网回调地址，也无需申请读取全部群消息权限。参考
[官方 SDK](https://github.com/larksuite/oapi-sdk-go) 的长连接接口。

在 `~/.config/orca-factory/driver.env` 配置以下变量，文件权限设为 `0600`。
进程环境中的非空值优先于该文件；缺失必填项时仅打印变量名并退出。

| 变量 | 含义 |
| --- | --- |
| `AGENT_FEISHU_APP_ID` | 应用 ID，沿用 driver 凭据 |
| `AGENT_FEISHU_APP_SECRET` | 应用密钥，沿用 driver 凭据 |
| `AGENT_FEISHU_BOT_OPEN_ID` | 本机器人的 open_id，必须与事件 mentions 中的机器人身份一致，不是 app_id |
| `AGENT_FEISHU_INTAKE_CHAT` | 共用需求群 chat_id，话题用项目选择卡片选项目。项目专属群另由该仓库的 `AGENT_FEISHU_NOTIFY_CHAT` 决定 |
| `AGENT_FEISHU_INTAKE_USERS` | 可对话成员 open_id，逗号分隔 |
| `AGENT_FEISHU_APPROVERS` | 可选，审批人 open_id，逗号分隔；建票后在话题里 @ 他们 |
| `AGENT_FEISHU_ENDPOINT` | 可选，默认 `https://open.feishu.cn`，同时用于 HTTP 与长连接发现 |
| `AGENT_INTAKE_CLAUDE` | 可选，claude 可执行文件的绝对路径；默认在网关 `PATH` 中查找 `claude`。服务 `PATH` 不含 npm 全局目录时必须设置（取 bash 中 `command -v claude` 的结果，不要用 shell 别名） |
| `AGENT_FEISHU_INTAKE_PROJECT` | 可选，群默认项目的仓库远端（项目表“仓库远端”列的值，如 `github.com/vmxmy/orca-factory`）。只作为项目选择卡片的预选值，不替需求人选定；未设置或该项目不可接管时卡片不预选 |

网关与调度器使用同一项目来源：每个新话题（不带 `thread_id` 的根消息）
开始前，网关重新跑一次项目发现（`driver/internal/projects` 的 `Discover`，OF-42），
联立本机 Orca 的仓库清单（`orca repo list`）、飞书多维表格项目表（`项目` 表）与各仓库
自己的流水线 check（`<factory_root>/bin/orca-factory check --ref origin/main <仓库路径>`），得到可接管
与不接管（附原因）两个列表，并把结果按编号前缀合并进路由集合——已经选定某项目的
话题不因另一个话题触发的重新发现而失去绑定。这样新增/新启用的项目或新接入的本机
Orca 仓库无需改配置或重启网关即可路由；人工核对用 `orca-factory-driver projects --json`。

`driver.toml` 必须设置 `factory_root`（见上一节），否则发现结果把所有仓库都判为
“factory_root 未配置”，网关没有任何可路由项目。可接管项目除执行 Agent 档位（本机
`agent-graph.env` 的 `AGENT_ROLE_INTAKE`，为空时用 `AGENT_TIER_STRONG`）外，还按各自
`AGENT_LANE2_GLOBS` / `AGENT_LANE3_GLOBS` 预判 lane（OF-15）。网关总并发由单一机器级
环境变量 `AGENT_INTAKE_CONCURRENCY` 决定（默认 2），因为可路由项目是按话题动态发现
的，没有“全部项目并发之和”可在启动时求出。每个项目的 Ledger Store 与 Runner 在网关
生命周期内只在第一次真正被话题用到时建一次（懒建），同一项目的后续话题复用。

### 项目选择

一个话题只属于一个项目，选定后话题内不可更改；换项目须另开话题。

仓库 `agent-graph.env` 设了 `AGENT_FEISHU_NOTIFY_CHAT` 时，该群是这个项目的专属群
（OF-304）：群内新话题直接绑定该项目，不出选择卡片；首条消息带本项目标记时去掉标记，
带其他项目标记时回复“本群只接项目…”，不调用 Agent。项目暂时不可用时，群内回复不可用原因。同一个群被项目表里的两个项目同时设置时（含不可用的项目），
网关忽略这个群。网关启动时和每个新话题开始前读取这项配置，改配置不用重启网关。

共用需求群的话题首条消息（@ 机器人新开会话时）按顺序确定项目：

1. 消息中出现 `#<编号前缀>`（如 `#OF`）或 `项目:<名称>`：命中该项目，网关把该标记从
   消息中去掉后再交给 Agent。
2. 未显式指定：网关在话题里回复一张项目选择卡片（OF-47），不调用 Agent，首条消息
   原文暂存为会话的 `pending_prompt`。卡片下拉框列出本轮发现中可接管的项目（`编号前缀
   名称`），预选 `AGENT_FEISHU_INTAKE_PROJECT` 对应项目（若可接管）；卡片正文列出暂不
   可用的项目及原因，再列出“待启用”仓库（OF-54：已接入、check 通过但项目表仍
   `启用=false` 的仓库，按项目表的编号前缀、名称与远端展示，各带一个只对审批人生效
   的“启用”按钮，见“自动启用”），再列出“可接入”仓库（OF-49：本机 Orca 已登记但从未接入流水线
   的仓库，按检出目录名与远端展示，固定文案“需审批人接入后可用”，各带一个只对审批人
   生效的“接入”按钮，OF-50，见“自动接入”）。需求人
   点“开始”后，网关把卡片更新为“已选择 <前缀> <名称>”（不可再操作），再用首条消息
   原文作为第一轮输入调用 Agent。
3. 文字兜底：待选期间需求人在话题里回复序号或编号前缀同样生效；无法识别时网关回复
   “未识别该项目。”并附可选清单。

卡片回调（`card.action.trigger`）与消息事件走同一条长连接，应用需订阅该回调并有
`im:message:update` 权限。只有该话题的需求人能提交：其他成员点击只得到提示“只有需求人
可以选择项目”，会话不变；所选项目已不可接管时提示原因并保持待选。回调响应只带 toast，
卡片经消息更新接口改写（长连接回调响应里带 JSON 2.0 卡片会被拒绝，错误码 200673）。
会话已选定后的点击与重复点击只把卡片再改写为已选状态，不重复开启对话。

项目表中存在该行但本轮发现判定其不可接管时（如“check 失败”“项目未启用”），网关在
话题里回复该项目表行的编号前缀与具体原因，不调用 Agent；项目表里完全没有对应行、
或本机 Orca 未登记该仓库时，回复“本机未配置仓库，无法使用”。

机器人 open_id 可从已确认 @ 本应用的消息事件 `mentions` 中取得，核对
`mentioned_type=bot`；不要从任意用户提交的字符串配置该身份。
状态默认保存在 `~/.local/state/orca-factory/intake/`，设置
`AGENT_DRIVER_STATE_ROOT` 可改状态根目录。网关独占 `gateway.lock`，保留最近
10,000 个 message_id 到 `recent.json`，并在发回复前原子保存。重启不重发这些消息；
发送前崩溃或结果不确定时可能漏回一条，网关不会自动重发。保留状态文件，不要为重试清空状态。
SDK 日志不输出连接 URL、凭据或消息正文。

安装及启停：

```sh
orca-factory-driver install --dry-run
orca-factory-driver install
systemctl --user enable --now orca-factory-feishu-gateway.service
systemctl --user status orca-factory-feishu-gateway.service
journalctl --user -u orca-factory-feishu-gateway.service -f
systemctl --user stop orca-factory-feishu-gateway.service
```

`install` 安装二进制和运维资产、daemon-reload，不启动网关。网关通过
`EnvironmentFile` 读取上述机器配置。代理与 serve 一样使用 systemd drop-in：
`~/.config/systemd/user/orca-factory-feishu-gateway.service.d/proxy.conf`。
首次安装时，若已有 `orca-factory-driver.service.d/proxy.conf`，安装器复制其内容；
网关已有的代理文件不会被覆盖。后续代理变更分别维护两个服务的 drop-in，执行
`systemctl --user daemon-reload`，再重启需要应用变更的服务。网关服务不依赖 serve 启停。


### 新测试门禁升级

执行器把完整正文的 `CHECK_ASSERTION` 原文写入简报和 gate spec，并冻结到 handoff。字段格式、probe 约束与升级步骤见 [角色与 gate spec](../core/roles/README.md#新测试的确定性证据)。
旧 `CHECK_IS_NEW_TEST: no` 行为不变。旧 `yes` 缺字段时，执行器日志与 gate stderr 明示 `CHECK_ASSERTION` 迁移原因，不作为有效红证据继续运行。
未交接工作补字段后走 `gate-spec-refresh`；冻结工作由 resolver 提交新的完整验证交接，不改旧 queue ID 所指的证据。
冻结 handoff 校验失败从合并推进返回明确错误，保留原有合并归属与队列；查看 Driver 巡检错误中的迁移原因，不能将它解释为待领取。
checkpoint 格式、累计预算、attempt 与请求 UUID 继续沿用现有契约；正常 correction 的计数和派工身份仍按原流程推进。
