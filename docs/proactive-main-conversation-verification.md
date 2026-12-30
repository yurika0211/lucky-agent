# 主会话与回访验收记录

关联 [#720](https://github.com/yurika0211/lucky-agent/issues/720) 和 [#721](https://github.com/yurika0211/lucky-agent/issues/721)。

## 验收范围

Windows 与 WSL 在 G 盘隔离 worktree 中联调。使用合成任务、独立运行目录、模拟服务和测试身份。Android 使用独立应用 ID 和全新模拟器。原有会话历史、账号、凭据和运行数据未用于验收。

| 仓库 | 起始 verify |
| --- | --- |
| LuckyAgent | `8164fca` |
| API | `7edc299` |
| Runtime | `e5cd76c` |
| App | `0eea6da` |
| Orchestrator | `2db236a` |
| Android | `6bbcc30` |

## 已通过

- 主仓以 GOWORK=off 选用已公开的 App、Agent、Runtime、API 与 Orchestrator 版本。主仓只读模式构建与测试通过。保留 LF 的隔离 worktree 中，发布版 Agent 源与主仓生产源码一致。

- Runtime 持久投递回归。覆盖重开 SQLite、稳定主会话 ID、旧版本重放、两连接并发领取、重复 ACK、取消使旧领取失效，同时保存有用与打扰反馈。
- App 真实 HTTP/WS 入口。两主体有不同的主会话。另一主体无法通过会话、WebSocket 或 Worker 任务详情读取结果。显式任务进入发起会话，无来源的授权任务进入主会话，带真实模拟工具观察的执行结果才进入完成状态。审批等待和空结果单独记录。
- App 真实 Worker 和重启。覆盖独立执行会话、用户停止后在途结果不能转为完成、服务及 Agent 重建后恢复主会话与已读位置。两设备竞争得到一份回访领取，放弃领取后另一设备可接手。重复 ACK 后再次回访保持安静。
- 真实 HTTP 合成回放的样本中，回访领取和 ACK 服务端处理为 0–1 毫秒，初次主会话建立约 10–11 毫秒。五秒的队列投影周期单独计入任务可见延迟。设备网络和界面绘制不在上述测量内。
- WSL 的定向竞态回归通过 Runtime 会话、App HTTP、App gRPC 与 Agent 持久执行。App 同时基于公开模块版本，以 GOWORK=off 验证。后台任务运行期间，主会话仍可完成一轮聊天。原授权撤回后的结果不再从收件箱返回。
- API 的 transport、gRPC、resources、WebSocket 与 workflow 包在 Windows 通过。Orchestrator 的 `TestTaskQueueCleanDone` 在未经修改的同一 `verify` 基线上复现。

- Android Kotlin 构建、测试 APK 和 904 项单元测试通过，另有 1 项跳过。实际入口从全新安装的连接表单连到合成服务，并选择稳定主会话。无任务增量时回访保持安静。关闭测试 App 后，让真实的队列和 Worker 执行合成任务，完成时客户端进程仍已停止。首次重开到达服务原有限流，投递结果仍保留。限流恢复后从同一 Android 入口重开，主会话显示一条「欢迎回来」及可追溯的已验证任务。该次领取和 ACK 分别为 16 毫秒和 3 毫秒。在回访卡反馈「有用」，客户端确认已记录。展开收件箱后，已读位置保存。再次强制关闭并重开，仍可看到后台任务入口，回访卡未再出现。收件箱中的任务会话链接成功打开独立执行会话。

## 依赖 PR

[Orchestrator #21](https://github.com/yurika0211/luckyagent-orchestrator/pull/21)、[API #30](https://github.com/yurika0211/luckyagent-api/pull/30)、[Runtime #112](https://github.com/yurika0211/luckyagent-runtime/pull/112)、[App #110](https://github.com/yurika0211/luckyagent-app/pull/110)、[Android #375](https://github.com/yurika0211/luckyagent-android/pull/375)。这些草稿均指向各自的 verify。

## 环境差异与限制

- Android 默认只提示实际进展。简短问候和每日低频是设备偏好。服务端共享最低四小时间隔和回执游标。
- 旧客户端继续使用原有会话和推荐入口。旧服务不支持新接口时，新客户端继续使用原有会话。HTTP/WS 提供有主会话所有权的聊天入口。旧 gRPC 接口保留普通会话，主会话及其 Worker 会话通过 HTTP/WS 打开。
- Windows 上 API 的 CPU 采样公式测试也在干净的同一 verify 基线上复现。Agent 扩展回归中的部分测试受 Windows 临时 SQLite 文件清理限制。
- 合成验收不覆盖真实操作系统通知、真实授权数据或两台物理手机。容器镜像的现有非 CGO 构建不在此次验收范围内，其 SQLite 功能依赖与现有行为管线一致。
