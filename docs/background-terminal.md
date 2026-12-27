# 后台终端与 Android OpenUI

长任务仍经 terminal 正常审批和沙箱，显式使用 `background=true`，拿到 `task_id` 即可把控制权交给用户。不要重复执行或围绕 terminal_output 轮询。前台 timeout 仍会终止命令，后台不继承这个截止时间。读操作超时只停止等待。

Android 原生聊天在收到成功启动回执后，从该次工具调用和返回值构建本地 OpenUI WebWidget。打开聊天不拉日志。点“查看进度”读取一页，后续点“刷新”或“继续读取”，每次 8 KiB。页面销毁不取消进程。卡片通过现有工具桥调用 terminal.tasks.output，不启动模型轮次。只有当前可交互卡片允许 terminalKill，须由原生确认，网络异常不会自动重放。历史记录可只读查看。真实附件沿用 file_send；不要把日志路径当作可下载的文件。退出码 0 只说明命令正常退出，产物需另行检查后交付。

## 边界

- 受保护的管理路由要求由原生客户端绑定的 session_id。它限制已授权的管理端选择会话，并非额外身份凭证。工具侧按执行上下文取会话。未找到、重启、被淘汰或会话不匹配都不开放任务内容。
- 同一进程最多同时运行 10 个任务，完成后最多保留 32 条记录（共 48 MiB，最长 1 小时），每条最近 1 MiB。使用 next_offset 字节游标，offset 大于请求值代表旧日志有缺口。客户端只在当前连接的会话内缓存游标，切换服务器会清空。重启 App 后可以从头重读保留段。
- 正常完成只发一条含退出码与字节数的通知。必要时先调用 terminal_output 查看状态，再按 offset、limit 请求具体诊断页（最多 4096 字节）。命令输出仅作为数据。
- 原生 Android、App 和 Tools 需配套，CLI 等无 OpenUI 的渠道仍可使用任务 ID 和增量工具。未给任何网页开放通用请求接口。

## 可复现检查

在 agent 模块运行 `go test -race -run 'BackgroundTerminal|UnloadedTerminal|ForegroundTerminal' .`。使用相同的测试执行入口和注入的测试会话，比较基线与候选的启动结果、结束通知、一次默认 terminal_output 文本。不连接生产服务或模型。在 shell 中用于产生测试输出的命令如下。

```sh
i=0; while [ $i -lt 400 ]; do printf 'build step %04d: checking example package ... OK\n' $i; i=$((i+1)); done; sleep 2; exit 7
```

对上述 19,600 字节输出的三个字段分别用 tiktoken 的 cl100k_base 编码并取长度。采样时启动 60 → 31，通知 2463 → 40，默认状态 2468 → 43。仅启动加通知 2523 → 71，另读一次默认状态合计 4991 → 114。显式读取同一页 offset=18944、limit=256 时 120 → 150，因 UUID 与 total_bytes 元数据增加。不同 UUID 会引起小幅波动。这些是实测文本 token，未包含系统提示、工具定义、历史重发和计费开销，也没有把旧的内部轮询算作模型调用。

### 按提交复跑

用两个本地检出目录分别指向基线 9e52bfa 和本 PR。以下命令在候选检出根目录运行。capture 适用于带 Go、CGO 的 Linux 环境，使用 go test 的只读 overlay，不改动被测检出。输出路径须尚不存在。count 需要安装 tiktoken 并能使用 cl100k_base，可以拷贝样本到另一台装有该库的电脑计数。

~~~sh
python3 scripts/benchmark-terminal.py capture /path/to/baseline /tmp/terminal-before.json
python3 scripts/benchmark-terminal.py capture . /tmp/terminal-after.json
python3 scripts/benchmark-terminal.py count /tmp/terminal-before.json /tmp/terminal-after.json
~~~

每行先列文件名、启动耗时及收到结束通知的总耗时（毫秒），再列各字段的 token 数。两份样本均只包含合成命令的结果，不需要真实会话数据。

使用这份脚本单独复跑时，基线和候选均在 1 ms 收到任务 ID，总耗时分别为 2280 ms 和 2037 ms。基线启动加结束通知仍为 2523 token，候选为 77 token；计入一次默认读取分别为 4991 和 123。等长诊断页分别为 120 和 153。结果因任务 ID 变化而略有不同。
