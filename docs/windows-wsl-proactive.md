# Windows 宿主机 + WSL Runtime Proactive 拓扑

LuckyAgent 正式支持 **Windows 宿主机 + WSL Runtime** 部署拓扑：`lh serve` 运行在 WSL2 内，通过 WSL Interop 启动轻量级原生 Windows 采集/通知程序 `lh-capture.exe`，复用现有 `Collector` -> `ActivityEpisode` -> `Behavior Buffer` -> `IntentSnapshot` -> `ActionDecision` -> `Recommendation / Claim / ACK / AttentionReservation` 认知与投递链路。

## 职责边界

- **`lh-capture.exe`（Windows 交互会话 Win32 端）**
  - 使用 `SetWinEventHook`（`EVENT_SYSTEM_FOREGROUND` / `EVENT_OBJECT_NAMECHANGE` / `EVENT_SYSTEM_DESKTOPSWITCH`）监听前台窗口切换，包含 UWP `ApplicationFrameHost.exe` 子窗口真实进程解析。
  - 使用 `WTSRegisterSessionNotification` + `WM_POWERBROADCAST` 感知锁屏、解锁、休眠与唤醒。
  - 严格默认关闭：仅当 WSL Runtime 通过长生命周期 JSONL `stdin` 下发 `configure` 授权时才采集并上报事件；`allow_window_title=false` 时清空窗口标题；撤销、暂停或 `stdin` EOF 时立即停采并退出。
  - 严禁采集键盘内容、剪贴板或屏幕内容；内置过滤密码管理器（`1password`、`bitwarden`、`keepass`、`keepassxc`）与锁屏/凭据界面（`lockapp`、`logonui`、`consent`、`credentialuibroker`、`windowssecurity`）。
  - 使用 `Shell_NotifyIconW`（`NIF_INFO`）投递 Windows 原生系统通知，支持长连接 `notify` 指令及 `--notify-once` 回退。
- **WSL Runtime（`luckyagent-runtime` & `luckyagent-app`）**
  - 在 WSL 环境自动选择 `WindowsHostFocusProvider`，不再误走 X11/Wayland 采集器。
  - 通过 `ResolveWSLInteropSocket()` 探测 `/run/WSL/*_interop` 恢复长驻守护进程失效的 `WSL_INTEROP` 句柄。
  - 在 `LocalFocusCapturer.Step` 中强制隔离锁屏、休眠、断连与跨挂起采样间隙，在最后一次已知专注时间（`lastSeenAt`）封口，绝不把离线/锁屏时间计入活动停留时长。
  - `WindowsDesktopNotifier` 自动接管 WSL 宿主系统的 `out_of_app_notify` 投递并复用全局 Claim / ACK 与注意力预算。

## 构建与部署

1. 在 WSL 构建主程序与 Windows 原生采集器：

   ```bash
   make build-wsl
   make install-win-capture
   ```

   `FindCaptureExe` 按顺序查找：`LUCKYAGENT_WINDOWS_CAPTURE_EXE` → `lh` 同目录 `lh-capture.exe` → `$HOME_DIR/runtime/bin/lh-capture.exe` → `$HOME_DIR/bin/lh-capture.exe` → `~/.local/bin/lh-capture.exe` → `PATH`。

2. 配置 `~/.luckyagent/config.json`：

   ```json
   {
     "proactive": {
       "controller": "behavior_intent"
     },
     "behavior": {
       "enabled": true,
       "scope_id": "default",
       "upload_enabled": true,
       "local_capture": true,
       "capture_interval_seconds": 5,
       "max_batch_window_seconds": 900,
       "max_output_tokens": 512
     }
   }
   ```

3. 启动 `lh serve`，并按需显式授予独立权限（默认关闭）：

   - 前台应用：`POST /behavior/grant`（`source=foreground_app`, `device_id=local`, `confirm=true`）
   - 窗口标题（可选）：`POST /behavior/grant`（`source=window_title`, `device_id=local`, `confirm=true`）
   - Windows 原生通知：`POST /api/v1/proactive/delivery/grant`（`source=out_of_app_notify`, `device_id=desktop`, `confirm=true`）

   可随时通过 `pause=true`、`resume=true` 或 `revoke=true` 暂停、恢复与撤销，并通过 `GET /behavior/grant/status?source=all&device_id=local` 查看 `platform` 实时连接与锁屏/断连状态。`max_batch_window_seconds` 未配置时默认 900 秒（15 分钟），到期会封口任意非空批次；`GET /behavior/status` 返回 `open_events` 与 `oldest_open_event_age_seconds`，用于检查未封口积压。

## 真实环境验收检查项

1. 仅在 WSL 终端运行 `lh serve`（不启动 LuckyAgent Desktop）。
2. 在 Windows 宿主机依次切换并停留于 Zed、浏览器（Edge/Chrome/Firefox）、Obsidian。
3. 验证 `behavior_events` 写入对应 `activity_episode`（应用切换、停留时长、`locked_or_asleep` 锁屏截断），且在满足 `batch_size` 或 `max_batch_window_seconds` 到期后生成 `intent_snapshots` 与 `action_decisions`。
4. 当产生 `eligible` 推荐并通过价值门控后，Windows 宿主机收到 `lh-capture.exe` 弹出的系统通知，且对应建议在 `recommendations` 中流转为 `consumed` 并记录 `notification_id`。
