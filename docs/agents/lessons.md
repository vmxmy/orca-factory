# 项目教训

本文件记录按任务执行的规则，按任务查对应小节，每条只写规则和原因。背景和事实见 [共享项目记忆](MEMORY.md)，命令用法见 [Driver 开发检查](../../driver/DEVELOPMENT.md)，外部输出格式见 [外部契约](../../driver/CONTRACTS.md)；那里已写明的不在这里重复。

## 部署与常驻服务

完整步骤见 [driver/README.md](../../driver/README.md) 的“部署顺序”和“自部署”。

- 人工部署前，用 `gh run list --branch main --commit <SHA>` 确认该提交的 CI 已通过，因为 `deploy.sh` 不检查 CI。
- 人工部署前，先单独查看构建用检出的分支、未提交改动和占用会话，因为 `deploy.sh` 会在那里把当前分支快进到 `origin/main`。
- 人工部署前，用 `orca-factory-driver status --json` 确认没有票的 `deployment.state` 是 `deploy-intent`，因为此时装入别的版本会让那次自部署暂停。
- 用 SIGKILL 强杀 `deploy.sh` 后，查 `orca-factory-driver maintenance status`，仍是 `draining` 就先核对已安装的二进制，再执行 `maintenance resume`，因为 SIGKILL 无法捕获，脚本来不及恢复派工。
- 清理 driver 的状态文件时，先 `systemctl --user stop` 并确认进程已退出，再挪文件，最后 `start`，因为退出中的旧进程可能把文件写回去。

## 合并与收尾

- 用 `gh pr checks --watch` 等 CI 前，先确认检查已经登记，因为它可能在新检查出现前就返回。
- `gh pr merge` 报错或返回 EOF 时，先用 `gh pr view --json state` 回读，不是 `MERGED` 就不删 head 分支，因为删除 head 会关闭 PR。
- 合并叠放 PR 时，先把子 PR 的 base 改到 `main`，再删已合并的 base 分支，因为经 API 删除 base 会关闭子 PR，之后不能重开或改 base。
- 人工收尾时，等 `agent-graph.sh issues comment add <ID> --body-file <文件>` 退出 0 后再单独标 Done，不用 `;` 串接，因为评论失败时后一条命令照样执行。
- 合并 `core/` 或 `bin/` 的改动后，在最新 `main` 上重跑 `bin/orca-factory selftest`，因为 CI 和 project gate 都不跑它。
- `orca worktree rm` 返回 `removing: true` 时，等目录和 `git worktree list` 中的登记都消失再记为已删，因为这只表示已受理，后续失败只写进 Orca 日志。

## 外部输出与账本

- 升级 Orca 或 Agent CLI 后，把 driver 解析的 `--json` 输出与 `driver/testdata/recorded/` 的样本逐字段比对，因为字段变少时命令仍会成功退出。
- 新增 `orca orchestration` 调用时带上 `--full`，因为默认的精简视图缺少 driver 要解析的字段。
- 写或评审用假 CLI 的测试时，核对它复现了真实退出码，因为 `gh pr checks` 在检查未完成时退出 8、失败时退出 1，只返回 0 会漏测分支。
- 断言账本里没有某类事件前，逐张运行 `issues read --id <票号> --json`，因为 `issues snapshot` 和 `list-issues` 不含评论。
- 在票面写耗时等阈值前，先量出真实数值，因为凭估计写的 `CHECK` 可能一直红或一直绿。

## gate 与测试

- `omc-ratchet` 判红时，先对比 `origin/main` 的 `OMC_BASELINE` 和 `core/` 中 `.omc` 的次数，再在 SCOPE 内减少次数，因为 gate 脚本取自 `origin/main`，基线可能已在那里调低。
- 跑 gate 时不改 `TMPDIR`，因为重型锁是 `${TMPDIR:-/tmp}/agent-gate-heavy.flock`，换目录后就不再与其他 gate 互斥。
- `TEST_ARGS` 含 `|` 时在值里再加一层引号，如 `make test TEST_ARGS="-run 'TestA|TestB'"`，因为 Makefile 原样展开它，裸 `|` 会变成 shell 管道。
- 用假可执行文件测试从 stdin 传入内容的命令时，让它先读完 stdin 再退出（`cat > /dev/null`），因为提前退出会让写入方偶发 EPIPE。
- 在 gate 中校验 JSON 文件时，直接从文件读原始字节并严格解析，因为 Bash 命令替换会丢掉 NUL，`jq` 会接受 `NaN` 和前导零。
- 跨阶段使用同一份证据时，只读取一次内容，后续比较和摘要都用这一份，因为 `readonly` 只固定路径变量，文件内容仍可能被改。

## driver 代码与模型配置

- 给 scheduler 的 `Backend` 加可选能力时，同时在 `driver/cmd/driver/serve.go` 的 `statusBackend` 转发并加断言，因为 serve 用它包住真实 Backend，漏转发时类型断言失败，功能静默不运行。
- 改 driver CLI 输出时，在 `driver/README.md` 和 `driver/CONTRACTS.md` 搜索该命令，更新每一处输出说明，因为同一输出常在多节描述。
- 核对模型兜底链时，除 `config --json` 外还要看仓库 env 和 `profiles.toml` 中的升档档，因为 `roles[]` 不含 `AGENT_TIER_MAX` 这类档位。
- 新增 worker 或处置候选时，用 Orca `worker-start` 验证 agent、model、effort 组合，因为 doctor 直接调用 Agent CLI，探测通过不代表 Orca 接受。

## 工坊沙盘

代码在 `.claude/skills/ziikoo-driver/`，运行方式见其 [README](../../.claude/skills/ziikoo-driver/README.md)。

- 断言 Scene 的项目数时，按 config 仓库与票据仓库的并集计算，因为 `sceneOf` 会补上只出现在票据里的仓库。
- 判断 status 有没有某个字段时，直接看 driver 的原始输出，因为 Scene 只含 `hooks/scene.ts` 映射过的字段。
- 断言工位标签详情或“已连接”文字前，先把 `localStorage` 的 `diorama.renderMode` 设为 `full`，因为默认的清爽模式会隐藏它们。
- 测试事件流名额时，保留占位的 `Response` 对象直到显式释放，因为它被垃圾回收后连接会断开并让出名额。
- 升级 vendor 中的 three.js 时，同时替换 `three.module.min.js` 和 `three.core.min.js`，因为前者会导入后者。
- 新增 `*.min.js` 时，用 `git check-ignore -v` 检查并从 `git archive HEAD` 的结果验证加载，因为个人全局忽略规则可能让文件漏提交。
