# 腾讯地图凭据代理

腾讯地图 0.2.0 的安装快照声明 `tencent_map.read`。原有地图工具由 LuckyAgent
宿主注册，名称与旧 MCP 工具一致。代理绑定当前连接、插件摘要、操作和参数，使用
固定 HTTPS 入口 `apis.map.qq.com`，禁用代理继承和重定向。安装信任、连接绑定
和具体调用审批分别生效。

`tmap_status` 可查看当前连接是否已绑定。查询结果保留地图业务数据。静态地图
返回经验证的 PNG，`saveTo` 仅接受工作区内的新 PNG 文件名。受限沙箱继续执行
现有插件限制。

## API 专用安装

在 API 服务的启动环境设置 `LUCKYAGENT_TENCENT_MAP_CATALOG=api`。该服务只从
受保护的 API 目录读取腾讯地图，其余插件仍来自共享目录。先用已审核的 bundle
摘要安装，再启动 API。QQ 和其他旧实例继续使用共享目录里的旧版插件。
API 侧未安装、移除或禁用专用 bundle 时，该侧腾讯地图停用。启动和授权检查
只查看已有安装。专用索引混入其他插件时，宿主拒绝从该索引获取安装授权或修改索引，
共享目录内的其他插件仍可用。专用目录被替换后需要重新核实安装，旧管理器拒绝继续操作。
目录身份校验依赖可信宿主和受保护的本机存储，不能隔离拥有同等系统权限的恶意进程。

```sh
# 以下命令在专用管理终端运行，避免将此选项加入全局环境或 QQ 服务。
export LUCKYAGENT_TENCENT_MAP_CATALOG=api
lh plugin install <审核后的 bundle 路径> --tencent-map-api --trust --expected-digest <已审核摘要>
```

更新专用安装时，重新审核完整摘要，使用同一安装命令并加上 `--replace`。
通用 `plugin update` 不处理这个专用安装。更新后重新检查当前连接的授权。

## 导入和绑定

在可信本机终端审核腾讯地图已安装的摘要，再执行：

```sh
lh credential binding tencent-map
lh credential import-tencent-map tencent-map-webservice --digest <已审核摘要> --confirm
lh credential bind tencent-map tencent-map-webservice --scope tencent-map --digest <已审核摘要> --confirm
lh credential probe-tencent-map tencent-map-webservice --digest <已审核摘要> --confirm
```

导入在 Linux / WSL 中直接打开受保护的固定旧配置，原文件保留作为回退副本。
已存在的凭据 ID 保持原值。含签名密钥的旧配置会拒绝自动导入。也可以在可信
终端用 `lh credential add <id> --kind tencent_map_key --scope tencent-map`
的隐藏输入保存未要求签名的 WebService Key。

CLI 绑定只供本机 CLI 身份使用。Android 等远程连接通过现有认证后的
`/api/v1/credential-bindings/tencent-map` 管理接口绑定自己的连接，需要
`credential_id`、`scope`、已审核的 `digest` 和 `confirm: true`。
正式聊天仍使用当前连接和任务的凭据审批。撤销绑定不会删除加密凭据。

用过旧版工具目录的会话应开启新会话。回退前先撤销本次新增的连接绑定，并分别核实
本机 CLI 和远端连接的绑定状态。回退以预先备份的 API launcher 和启动配置为准。
共享插件索引保留原安装，移除 API 专用启动选项并恢复旧 launcher 后，API 仍可选择共享版本。
