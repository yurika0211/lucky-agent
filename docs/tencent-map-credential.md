# 腾讯地图凭据代理

腾讯地图 0.2.0 的安装快照声明 `tencent_map.read`。原有地图工具由 LuckyAgent
宿主注册，名称与旧 MCP 工具一致。代理绑定当前连接、插件摘要、操作和参数，使用
固定 HTTPS 入口 `apis.map.qq.com`，禁用代理继承和重定向。安装信任、连接绑定
和具体调用审批分别生效。

`tmap_status` 可查看当前连接是否已绑定。查询结果保留地图业务数据。静态地图
返回经验证的 PNG，`saveTo` 仅接受工作区内的新 PNG 文件名。受限沙箱继续执行
现有插件限制。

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

用过旧版工具目录的会话应开启新会话。回退以预先备份的 launcher 和已审核的旧
插件摘要为准，恢复旧版后仍可使用保留的旧配置。
