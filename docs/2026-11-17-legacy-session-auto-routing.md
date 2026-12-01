# Legacy Kiro session Auto 路由契约

## 状态

- 规范版本：r1
- 状态：已生效（随本次实现）
- 范围：桌面 Kiro legacy `GenerateAssistantResponse` 的 Auto 根会话及其 concrete child 请求
- 关联旧契约：[Auto 路由契约](2026-10-20-activity-driven-auto-routing.md)

## 问题与目标

当前桌面 Kiro 不修改请求构造链时只发送 `agentTaskType=vibe`，不发送 workflow v2 身份；而 workflow child 的 `modelId` 还可能已经被 Kiro 解析成具体 UUID，代理因此会绕过 Auto 入口并记录普通手选模型。目标是在不修改 Kiro IDE、扩展 bundle、安装文件或启动桥接的前提下，为正在执行的 Kiro workflow 子会话提供可核对的职责路由。

## 方案取舍

| 方案 | 结果 | 结论 |
| --- | --- | --- |
| 修改 Kiro bundle 注入 `X-Kiro-Proxy-Workflow` | 身份最完整，但会改变 IDE 文件和运行时 | 排除：用户明确要求不改 Kiro IDE |
| 代理侧文本/工具分类 | 入口不变，但职责是近似推断，容易把普通 Vibe 误分流 | 排除：不能把近似结果当成职责事实 |
| 代理只读 Kiro workflow state，按 child session 精确匹配 | 不改 IDE；仅在 session、节点和执行状态都能一一对应时命中 | 采用 |

## 行为契约

1. 代理只读取本机 Kiro 会话的 `workflow-state.json`、必要的 `workflow-definition.json` 和匹配会话的 `session.json`；不写入、删除或修改这些文件。
2. 只有下列条件全部满足时才生成内部 v2 workflow 身份：
   - 请求 `conversationId` 与 workflow state 中的 child `sessionId` 完全相等；
   - child 节点处于执行中，且匹配的 `session.json` 状态为 `in_progress`（缺失或已结束均不命中）；
   - 只能找到一个匹配的 workflow/node；多 workflow、并行冲突或字段非法均不命中；
   - 节点路径由 state 的父子节点结构构造，不能用最近修改时间、文件顺序或任意文本推导。
3. 节点职责只接受固定、可审计的 Kiro/KiroCrew 角色映射：
   - `wf-workflow-creator` / `create-workflow` → `orchestration`
   - `wf-planner` / `investigate` → `investigation`；`wf-planner` / `plan` → `implementation_plan`
   - `wf-design` / `requirements` → `requirements`；`wf-design` / `design`、`startup-design`、`native-design`、`design-fix` → `design`
   - `wf-design-reviewer` / `design-review`、`design-recheck` → `design_review`
   - `wf-code-reviewer` / `review` → `code_review`
   - `semantic_reviewer` / `review`、`independent-review`、`fidelity-review`、`logic-review`、`native-review`、`native-semantic-review` → `semantic_review`
   - `wf-review-aggregator` / `aggregate` → `review_synthesis`；`code-aggregate`、`joint-gate` → `review_verdict`
   - `wf-pr-submitter` / `submit`、`wf-pr-responder` / `respond` → `pr_lifecycle`
   - `wf-coder` 的准备/收尾节点 `setup`、`prepare`、`protect-baseline`、`design-file-gate`、`cleanup`、`restore`、`finalize` → `routine_support`
   - `wf-coder` 的实现节点 `code`、`implement`、`native-code`、`native-implementation`、`repair`、`investigate-fix`、`root-cause-code` → `implementation`
   - `wf-coder` 的验证节点 `verify`、`validate`、`native-code-verify`、`test-and-checks`、`controlled-acceptance`、`quiet-runtime-acceptance`、`local-runtime-acceptance`、`stop-and-verify`、`start-and-verify`、`verify-finalize` → `validation`
   - `wf-coder` / `restart-and-verify` → `operations`；`final-audit`、`delivery-audit` → `delivery_audit`
   - 上述列表之外（尤其是通用节点 `run`）保持未知并回到 default。
4. concrete child 只有在当前 child 的 `modelId` 是 `auto`，或其 `rootConversationId` 对应根会话仍有 Auto 证据时，才继承 Auto。代理在本进程观察到根会话请求 `modelId=auto` 后，将该请求级证据优先于 Kiro 写回的具体 `reasoningModelId`；Kiro 可能把代理实际选出的模型写回为具体 UUID，这个回写不能单独证明用户手动切换。根会话后续明确请求具体模型时清除请求级证据；child 的具体 `modelId` 不清除根证据。没有请求级证据时，才按 session 历史中的 `qdev::auto`/具体模型记录 fail-closed。
5. 生成的身份只绑定当前请求 conversation、agent mode 和 continuation；执行 ID 仅用于诊断，不用于猜测或跨会话继承。
6. 未命中、未知节点、未知角色、并行冲突、读取错误或状态过期时，继续现有 `default:stable_identity_unavailable`，并记录固定原因；不得把 `vibe`、工具名、提示文本或最近时间当作职责。
7. 同一原生 continuation 的既有 Auto 锁优先于新的 session 观察；晚到观察不得换模。

## 非目标

- 不修改 Kiro IDE、extension bundle、用户安装文件、代理 CA 或启动桥接。
- 不读取提示正文来做职责分类，不调用额外分类模型。
- 不把普通 root session 映射到某个 active child；root 只能在自身有精确 workflow 节点证据时命中。
- 不为未知 workflow 自动创建或修改 `node_bindings`。

## 稳定验收条件

- `LEGACY-AUTO/AC-001`：无匹配 session state 的 legacy Auto 仍记录 `default:stable_identity_unavailable`，`selected_duty` 为空。
- `LEGACY-AUTO/AC-002`：唯一执行中 child session 匹配到已知 node/role，且根会话有 Auto 证据时，concrete child 先在代理内部恢复为 `auto`，记录 `workflow_metadata_version=2`、非空 `selected_duty` 和 `selection_source=session_state`，并使用对应 `duty_models` 目标。
- `LEGACY-AUTO/AC-003`：同一 conversation 的已结束节点、未知节点、读取错误或多匹配候选均回到 default，不改变请求成功/失败语义。
- `LEGACY-AUTO/AC-004`：首次选模后出现新的 session state 观察时，同一 continuation 的锁定目标不改变。
- `LEGACY-AUTO/AC-005`：代理测试不写入 Kiro 目录；Kiro IDE 文件、bundle hash 和启动开关保持不变。

## 风险与限制

Kiro session 文件是本地实现细节，不是公开同步协议；版本升级可能改变字段结构。解析器必须 fail closed，未知格式只会回到 default。真实 Kiro workflow 子会话的首轮命中仍需在运行中观察新的 `auto-routing` 日志确认。请求级证据只保存在当前代理进程内；代理重启后，旧 session 中只有具体模型回写且没有新的 Auto 请求时仍不会猜测恢复。
