## 现状
两处都在 `scripts/local-runner/supervisor.py`。
一、`container_args`（`:30-39`）没有 `--oom-score-adj`，门禁容器里的进程 OOM 分值调整是 0。本机用户服务（driver、Orca）最低只能设到 100。全局 OOM 时内核按「占用 + 调整值」挑牺牲者，控制面带着 100 的加成，会排在几 G 的门禁测试进程前面被杀。2026-11-19 16:51 的全局 OOM 杀的就是只占 648M 的用户服务 hermes-gateway。
二、槽位 1 的租约从 2026-11-18 16:01 起停在 `registering`：当时内存吃紧，注册 POST 的响应丢了。`resolve_intent`（`:145-160`）在 GitHub 上找不到同名 runner 时抛出 `unresolved registration intent; retained for next recovery`，systemd 每 30 秒重启一次。到 11-19 23:39 重启了 3652 次，槽位停用约 31 小时。GitHub 上没有这个名字的 runner，Docker 里也没有同名容器。11-19 23:40 Claude 按 README 的显式维护步骤手工释放后恢复。README 把这种情况留给人工维护，但维护步骤全是机械核对（停槽位、分页核对 GitHub 无同名 runner、确认无同名容器、归档租约），supervisor 自己就能做。

## 验收
断言: `container_args` 返回的参数里 `--oom-score-adj` 的值是 `500`。
恢复一份 `registering`、没有 runner id 的租约时：租约文件修改时间距今不满 10 分钟，行为不变（保留意图并报错）。满 10 分钟、GitHub 全部分页读取成功且没有同名 runner、Docker 没有同名容器时，supervisor 把租约原样归档到状态目录的 `maintenance/`，把租约改为 `active=false`、`phase=registration_abandoned`，写事件 `registration_abandoned`，然后正常进入下一轮注册。GitHub 上有多于一个同名 runner、API 读取失败或容器存在时，仍保留意图并报错。

## LANE 预判
2（依据：裁定后 SCOPE 含 `driver/*`，命中 `$AGENT_LANE2_GLOBS`）

## 依赖
无阻塞。

## intake 自检
- CHECK 可执行且会红：是，第一段 grep 在 main（c901bc0）上实际运行，退出码 1
- CHECK 红因：断言失败，测试文件里还没有这个测试函数
- SCOPE 路径存在：是（新增的测试写在已有测试文件里）
- 外部契约样本：不解析新的外部输出；GitHub runner 列表与 `docker container inspect` 的解析沿用现有代码
- 行为追踪：容器参数、意图释放 → scripts/local-runner/supervisor.py；行为测试 → scripts/local-runner/test_supervisor.py；维护说明 → scripts/local-runner/README.md
- lane 预判与 glob 一致：是
- project / Todo / ready-for-agent：project 与 Todo 是；建票后立即打 ready-for-agent（用户 2026-11-10 要求所有票交给 driver）
- 依赖：无阻塞。
- 拆票形状：接口票 无；11-19 内存吃紧停摆的后续加固，每个缺陷一张票，SCOPE 重叠的未完成票列为 related
- estimate=2

## 要做
1. 先写测试看它失败：`scripts/local-runner/test_supervisor.py` 的 `test_container_policy` 加一对 `("--oom-score-adj", "500")`；新增 `test_stale_unresolved_intent_is_released`（租约文件修改时间设为 11 分钟前，API 返回空的 runner 列表，容器不存在；断言租约变为 `active=false`、`phase=registration_abandoned`，`maintenance/` 下有一份内容等于原租约的归档，没有调用 runner 的 DELETE 接口）；新增 `test_fresh_unresolved_intent_is_retained`（修改时间为 1 分钟前，断言仍抛 `unresolved registration intent`，租约不变）。
2. `container_args` 在 `--pids-limit` 一行加 `"--oom-score-adj", "500"`。
3. `resolve_intent` 在匹配数为 0 时判断释放条件：租约文件 `st_mtime` 距今不少于常量 `INTENT_ABANDON_SECONDS = 600`，且 `inspect_container` 返回 `None`。满足时归档、改租约、写事件并返回；`recover` 据此不再执行 `finish`。匹配数大于 1 或其他情况保持抛错。归档文件名用 `slot 租约名 + .json`，写法与 `save` 一致（先写临时文件再替换）。
4. `scripts/local-runner/README.md` 第 39 行与第 57 行相应改写：悬空意图满 10 分钟且两处都查无此名时自动释放并归档；其余情况仍按显式维护处理。
5. 运行 `PYTHONDONTWRITEBYTECODE=1 python3 scripts/local-runner/test_supervisor.py`。

### 2026-11-20 01:10 终审处置请求的人工裁定（PR #721，SCOPE 扩展）
6. 批准把 `driver/testdata/recorded/github/actions-runners-list.json` 与 `driver/CONTRACTS.md` 加入 SCOPE。correction 在 `resolve_intent` 里加了 `runners` 类型校验，改变了 GitHub runner 列表的解析，按外部契约条款要有读取真实录制样本的测试。60998b4 已补样本、契约行与 `test_recorded_runner_list_resolves_exact_name`，保持。样本只含 runner id、名称、标签，不含凭据。
7. SCOPE 含 `driver/*` 后本票为 LANE 2。在新 head 上重跑 gate、reviewer 与 CI，再提交 merge handoff。

不做：不改容器的 CPU、内存、PID 上限与槽位数；不改注册 POST 的失败分类；不动 registered 或运行中的租约；不重装本机副本（合并后由 Claude 在排空槽位后执行 install.sh）；不改 driver 的 runnerhealth。

## 验收
CHECK: grep -q 'def test_stale_unresolved_intent_is_released' scripts/local-runner/test_supervisor.py && PYTHONDONTWRITEBYTECODE=1 python3 scripts/local-runner/test_supervisor.py

## SCOPE
scripts/local-runner/supervisor.py scripts/local-runner/test_supervisor.py scripts/local-runner/README.md driver/testdata/recorded/github/actions-runners-list.json driver/CONTRACTS.md

## 依赖
DEPENDENCIES: {"blockers":[],"related":["091082c6-f66e-4bac-bcc0-3d973bb26c4b","57153929-601d-4668-bf3a-ea9949c16928","8066d479-4968-4463-9d30-4817bc6b81af","83fbcf70-a63b-4b82-b7ff-45abdbf7e7bc","9d94c96f-175e-41fa-8c27-cccb7b095868","bf8c99e2-d6d6-4488-9128-548bb99b218c","caeaad2d-2a21-4a01-a061-8b1065d77faf","e1a19385-8c02-4f62-94f9-f07d672d2bdc"]}
