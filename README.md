# orca-factory

把 Orca 自驱动开发流水线装进任意仓库：以 GitHub Issues 或飞书多维表格为统一主账本，完成实现、检查、FIFO 合并与部署验收。异常由 resolver 处置，lane 3 不自动放行。

每个仓库的主账本由它的 `AGENT_ISSUE_BACKEND` 决定。代码部署不等于账本切换：切换已有仓库的账本要单独授权，做法见 [票据主账本](docs/agents/issue-tracker.md)。本仓库从 2026-10-15 起用飞书。

## 怎么用

在 Orca 里开一个 agent（Claude 或 Codex），对它说一句话：

```
读 https://github.com/vmxmy/orca-factory 的 ONBOARD.md，把 ~/github/<repo> 接入流水线
```

agent 会调研目标仓库、确认无法推导的决定、生成三份项目配置到 `<repo>/scripts/agent-gates/`，在隔离环境验收后开 PR。由 driver 单实例调度；定时 coordinator 已退役。合并后先用一张小票演练，再明确启用。

建票推荐用 intake：在 Orca 里对该仓库按该仓库 `agent-graph.env` 的 `AGENT_ROLE_INTAKE` 档位（`agent:model:effort`，为空时用 `AGENT_TIER_STRONG`）启动；模板值 `claude:claude-opus-5-6:high` 对应 `claude --model claude-opus-5-6 --effort high '按 scripts/agent-gates/roles/intake.md 工作'`。它是你与流水线之间唯一的对话面：只读仓库、通过统一 `issues` 入口写票据主账本，把需求变成带 SCOPE / CHECK / lane 预判 / estimate 的合格票，处理 `auto-failed` 票，给你看 `ledger stats`。

手动安装也可以：`bin/orca-factory init <repo-path>`，然后按 [ONBOARD.md](ONBOARD.md) 填三份项目文件。

看板：票的流转显示在 Orca 自带的 Workspace Board（Settings → Shortcuts 里给「Toggle Workspace Board」绑快捷键后打开）。停止 Orca（应用与 `orca serve`）后运行 `bin/orca-factory board-columns`，把看板改成每个 driver 阶段一列，再启动 Orca 并用 `--check` 确认；列与阶段的对应见 `driver/README.md` 的“Orca 看板”。看板只显示现存 worktree，尚未领取的票和完成历史看票据主账本。

本仓库自己也接入了流水线（自接入），`core/` 是源、`scripts/agent-gates/` 是安装副本，改 `core/` 后要跑 `bin/orca-factory update .`，详见 `ONBOARD.md` 的「附：自接入」。

## 目录

| 路径 | 内容 |
| --- | --- |
| `ONBOARD.md` | 给 agent 读的接入手册（核心交付） |
| `core/` | 通用脚本与手册，原样复制到目标仓库：`gate.sh`（确定性检查门）、`gate.test.sh`、`prune-run-worktrees.sh`、`ledger.sh`、`agent-graph.sh`（入口）、`install.sh`（校验工具、配置与账本）、`COORDINATOR.md`（coordinator 流程，只引用条款） |
| `core/constitution/` | 宪法：`constitution.md`（入口与优先级）+ 共享条款 `engineering.md` / `workflow.md` / `handoffs.md`（项目不得覆盖，只能加 `local-*.md`） |
| `core/roles/` | 角色 prompt，固定 Owns / Does Not Own / Verification / Handoff 四段：`intake.md`（用户手动开的建票会话）、`coordinator.md`、`worker.md`、`reviewer.md`；`README.md` 写 task spec 拼装与简报模板 |
| `templates/` | 三份项目文件的模板（`agent-graph.env`、`gate.project.sh`、`COORDINATOR.project.md`）和两份可选覆盖层（`local-worker.md`、`local-engineering.md`），带 `{{占位}}` |
| `examples/zhiyun-ai-dashboard/` | 一个真实项目的配置（三份项目文件 + `roles/local-worker.md` + `constitution/local-engineering.md`），照着填 |
| `bin/orca-factory` | `init`（装 core + 项目模板）/ `update`（只刷新 core，含 constitution/ roles/；两者都会移除已退役的 swarm-board 登记）/ `check`（core 是否漂移、共享条款是否被覆盖）/ `board-columns`（安装 Orca 看板列）/ `selftest` |

## 前置条件

- 一台常开的 Linux 主机（driver 是 systemd 用户服务），Orca 在运行（`orca status`），目标仓库已在 Orca 注册（`orca repo list`）。
- `gh`、`jq`、`codex`、`claude` 已安装并登录。
- Orca 仓库设置里的 setup 脚本能在新 worktree 装依赖。
- 角色模型在 `agent-graph.env` 里管：worker 分两档 `AGENT_TIER_DEFAULT/STRONG`（`agent:model:effort`），施工首轮用 default，`AGENT_TIER_ESCALATE=1` 时被打回后升到 strong；reviewer 在 `AGENT_ROLE_REVIEWER_CMD`。correction 会话用 `AGENT_CORRECTION`，没设时用 strong 档。都随仓库进 git。不要把角色模型写进 Orca Settings → Agents 的默认参数，那是全局设置，会影响本机所有仓库。
- 配置 `AGENT_GH_REPO` 和 `AGENT_ISSUE_BACKEND`。用 `github` 时，仓库要启用 Issues，并有 `ready-for-agent` / `auto-impl` / `auto-failed` 标签。用 `feishu` 时，要有 `AGENT_FEISHU_BASE` 和 `AGENT_FEISHU_PROJECT`，配置见 `driver/README.md` 的“飞书账本后端”。票须有完整正文与依赖并显式纳管；没有纳管的票不自动领取。

## 安全须知

driver 无人值守地领票、派工人和处置 Agent，它们继承你本机的全部凭证（gh、wrangler、kubectl、云账号……）。lane 3（密钥文件、部署脚本、执行迁移等）靠 glob 和流程禁止，但没有系统级隔离：工人仍然**能**碰到生产凭证。接入后先只放小票（几十行、可写断言、lane 1），观察几轮再扩大范围；敏感仓库考虑用独立账号或只在隔离机器上跑。

## 核心机制

1. driver 持有单实例锁，完整发现当前主账本。只有已纳管、open、非 held、带 `ready-for-agent`、无未完成依赖的 Todo 票才可领取；关键动作前完整 fresh 回读。
2. 调度器领票，为每张票启动一个执行器。执行器按票面写简报与 gate spec，派工人在独立 worktree 实现，工人的模型按档位选定。拆票在建票时由 intake 完成。
3. 工人改到绿后自跑 `gate.sh`；执行器不信自报，从 origin/main 取 `gate.project.sh` 独立复跑：范围、lane、抑制标记、新测试用冻结 JSON manifest 证明 base 断言失败、head 断言通过、项目检查（类型/lint/守卫/定向测试）、CHECK。
4. 红了打回工人修，最多 3 次；3 次不过由 resolver 接管排障与修复。
5. lane 1 绿 → 开 PR、等 CI、squash 自合、等部署、冒烟、票置 Done；lane 2 → 检查通过后合并，需额外审批的交给 resolver 复核；lane 3 → gate 判红，由 resolver 查明范围与权限，仍不得绕过限制。
6. 每轮记账到 `.omc/agent-graph/runs.jsonl`（含 lane 与 tier），首跑通过率低就先改拆分与 spec，再谈加守卫；某档通过率低就调该档的 `agent:model:effort`。

新测试的 manifest 格式与旧票升级见 [角色与 gate spec](core/roles/README.md#新测试的确定性证据)。旧 `CHECK_IS_NEW_TEST: yes` 需要补充 `CHECK_ASSERTION`；已冻结记录保持原样，缺证据时交 resolver 生成新的已审查交接。
