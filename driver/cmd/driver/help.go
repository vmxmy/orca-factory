package main

// topLevelHelp is written for agents as well as people: one command per entry,
// its side effect in brackets, then one line of purpose.
const topLevelHelp = `orca-factory-driver: orca-factory 流水线驱动器。常驻调度器从票据主账本领票，
派 worker 实现，经 gate 与审查后由合并通道 squash，部署与 smoke 通过后写回 Done。

Usage:
  orca-factory-driver <command> [args]
  orca-factory-driver --help | -h | help

Effects:
  [只读]  不写票据、GitHub、Orca 或本地状态
  [写入]  可能写票据评论、GitHub、Orca 或本地状态
  [常驻]  长期运行，直到被停止

Commands:
  serve [--dry-run]
      [常驻][写入] 唯一调度器：发现、认领、恢复执行器、推进合并与发布；持有单实例锁。
      生产由 systemd 服务 orca-factory-driver.service 运行，不要再启动第二个。
      --dry-run 只读推演一次：不合并、不写回、不 fetch。
  status [--json] | status --fresh --repo <path> [--json]
      [只读] 输出调度器观察快照：在途票、候选票、阻塞原因、配额。快照可能过期，不授权任何动作。
  doctor [--json]
      [只读] 运行态健康自检：服务 PATH、运行版本、维护状态、项目检出、core 同步 PR、
      在途票账本、近 30 分钟重复启动、凭证变量名。任一 fail 时退出 1。不输出凭证值。
  doctor --bootstrap [--json]
      [只读] 在仓库根检查空机器前提：Go、gh/git/jq/claude、gh 登录与 keyring、systemd 用户实例与 linger、
      Orca、模型代理、driver.env 变量名、driver.toml。每项附修法；需要人做的项标 human。任一 fail 或 human 时退出 1。
  config [--json]
      [只读] 输出生效配置及来源：各仓库角色模型与路由、driver.toml 调度参数、服务环境与工具路径。
      driver.env 只列键名，不输出任何凭证值。读失败的来源记在 problems，仍以 0 退出。
  gear status [--json]
      [只读] 列出各接管仓库生效的 manual/auto 档位与来源。
  gear set <仓库前缀或路径> <auto|manual> --operator <名字> --reason <理由>
      [写入] 在本机 gear.json 按仓库 remote 覆盖 AGENT_MODE，记录操作者与理由。
  gear clear <仓库前缀或路径>
      [写入] 清除本机覆盖，恢复仓库档位；未配置时为 manual。记录本机用户与清除理由。
  watch [--dry-run]
      [写入] 跑一次 doctor，同一检查项连续 2 次 fail 时向飞书告警一次，恢复 ok 后可再告警。
      只写本机 watch.json 与发告警，不修复、不建票。由 orca-factory-driver-watch.timer 每 30 分钟运行。
      --dry-run 只读：不发送、不写状态。
  pressure
      [写入] 采样一次主机与 ≥256 MiB 的 cgroup 的内存和压力，追加到 <状态根>/pressure/<日期>.jsonl，
      删除 8 天前的采样文件。由 orca-factory-pressure.timer 每分钟运行。
  logs <票号> [--follow] [--since 时长] [--json]
      [只读] 查看单票的执行器与处置日志。
  usage <票号> --json [--reviewer-worktree <path>] [--run-worktree <path> ...]
      [只读] 汇总单票的模型用量。
  maintenance status|freeze|drain [--wait 2m]|resume [--wait 2m]
      [写入] 查看或切换本机维护状态。drain 停止新派工；freeze 停止全部外部写入；
      resume 恢复 running。drain/resume 等待已准入的认领与派工结束（默认 2 分钟），
      等待期间拒绝新认领与派工，超时不切换状态。freeze 仍需先 drain 且无活动会话。
      status 只读。
  issues <subcommand> [--id <ID>] [--input <file|->] [--body-file <file|->] [--state <状态>]
         [--add-label <名>] [--remove-label <名>] [--apply] [--json]
      [写入] 票据主账本 CLI，需要先加载 scripts/agent-gates/agent-graph.env。
      只读：snapshot、read、validate、backend、preview。
      写入：create、adopt、update、comment；迁移专用：import、release-hold。
      purge-empty --id <票号>：只读列出只关联本票的空正文事件数量与时间范围；
      加 --apply 先写审计事件再删除并回读确认，失败后重跑只删剩余空记录（仅飞书）。
  exec [--merging] <票号>
      [写入] 单票执行器。由 serve 派发，通常不手动运行。
  resolve <票号>
      [写入] 处置 Agent 入口。由 serve 派发，通常不手动运行。
  resume-deployment --issue <票号> --queue <ID> --sha <SHA> --action <动作>
                    --operator <名字> --reason <依据> [--dry-run]
      [写入] 部署屏障的人工恢复，动作为 confirm-passed、retry-workflow 或 retry-smoke。
      需先停止 serve；先带 --dry-run 核对。
  ledger append '<json>' | ledger stats [--all]
      [写入] 用量账本。stats 只读。
  ledger-shell append '<json>' | ledger-shell stats
      [写入] core/ledger.sh 的兼容入口。stats 只读。
  prune-worktrees [--contract-version]
      [写入] 清理已结束的定时任务 worktree，需要 AGENT_REPO_PATH 与 AGENT_RUN_WORKTREE_PREFIX。
  prune-workspaces [--dry-run]
      [写入] 按 serve 的回收规则一次性删除可接管项目中已结束票的 Orca 工作区：
      Done/Canceled 票的全部 executor、resolver 工作区，及其他票被新一轮取代的旧 resolver。
      已结束票的工作区无其他阻塞且全部终端均无 agent 身份、输出时间已知且静默至少 1 小时，先关终端再删除。
      未结束票的旧 resolver 有终端就保留；有未提交改动、未推送提交、Orca 置顶或检查失败也保留。
      --dry-run 只列出判定，不关闭终端或删除工作区。
  feishu-gateway
      [写入] 飞书长连接需求入口，按群与白名单过滤并回复话题。
  projects --json
      [只读] 发现本机可接管项目：联立 Orca 仓库清单、飞书项目表与流水线 check，
      输出可接管与不接管（附原因）两个列表，不读 driver.toml 的 repositories。
  onboard [--repo <path>] [--dry-run]
      [写入] 接入终端向导（OF-197）：阶段由外部事实推导，中断后重跑从第一个未完成阶段续接。
      无参数从选单开始；--repo 跳过选单。阶段依次为 接入会话（交互式 Claude Code，需要终端；
      首次按 ↓ 选 Yes 信任目录，开出 PR 后 /exit 回到向导）→ 等待合并 → 启用（与 enable
      同一套校验）。--repo --dry-run 只打印 JSON 计划与预检。无人值守接入用飞书卡片。
  enable --repo <path>
      [写入] 启用一个已接入仓库：复核 origin/main 已有 agent-graph.env 后快进本机检出，
      跑本仓库 check，通过后把项目表该行置 启用=true 并清理接入现场；与飞书「启用」按钮
      同一套校验，路径须在 Orca 仓库清单中。
  install [--dry-run]
      [写入] 把当前二进制装到 ~/.local/bin，写 systemd user unit 并 daemon-reload。
      --dry-run 只打印步骤。
  selftest --live
      [只读] 对真实系统复核 driver/CONTRACTS.md 中的外部契约，含一次审查员调用。
  version
      [只读] 输出构建版本。

Environment:
  AGENT_ISSUE_BACKEND       票据后端；本仓库为 github
  AGENT_GH_REPO             GitHub 仓库，形如 owner/repo
  AGENT_DRIVER_STATE_ROOT   状态根目录，默认 ~/.local/state/orca-factory
  配置文件                  ~/.config/orca-factory/driver.toml

Exit codes:
  0  成功
  2  用法错误或未知命令
  其他非零值  命令执行失败，原因见 stderr

Examples:
  orca-factory-driver status --json | jq '.tickets'
  orca-factory-driver serve --dry-run
  (set -a; . scripts/agent-gates/agent-graph.env; set +a; orca-factory-driver issues read --id <票号> --json)

Docs:
  driver/README.md            服务排查、部署屏障、driver.toml 参数
  driver/CONTRACTS.md         交接、合并进度等持久格式
  docs/agents/issue-tracker.md  票据入口、迁移与切换
`
