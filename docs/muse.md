# 接入 Muse

Muse 运行在云端，不能被公网服务器直接入站调用。本方案的链路是：

```
Slack（Socket Mode）→ 网关（你的公网服务器）→ WhatsApp → Muse
Muse → 用 Muse 自己的 Slack 应用 → 回到原话题
```

网关负责收 Slack 消息并转发给 Muse；Muse 处理后，用它自己的 Slack 应用（独立机器人身份）把回复发回原话题。默认你的服务器在公网上：网关用 Socket Mode 出站连接 Slack，不需要开放任何入站端口，也不依赖内网或 VPN。

## 前置条件

- 一个 Slack 工作区，以及为 Muse 创建的 Slack 应用（见下）。
- 一台能出站访问 Slack 和 WhatsApp 的公网服务器（VPS 即可）。
- 一个能和 Muse 对话的 WhatsApp 账号（见下）。
- Muse 账号已开通，并能在 WhatsApp 里与 Muse 对话。

## 1. 创建 Muse 的 Slack 应用

1. 在 Slack 应用后台用 `examples/slack-app-muse.yaml` 创建应用，权限、事件和 Socket Mode 都已写在里面，然后安装到你的工作区，得到 Bot Token（`xoxb-`）。
2. 生成一个 App-Level Token（`xapp-`），权限选 `connections:write`，用来建立 Socket Mode 连接。
3. 两个 token 都填进网关配置：`muse_slack_token` 填 `xoxb-`，用来读历史；`muse_app_token` 填 `xapp-`，用来收消息。要么都填，要么都不填。
4. 把 Muse 机器人邀请进需要它参与的频道。

注意：网关只用这两个 token 收消息和读历史，不会用它们代 Muse 发言。Muse 回复用的 Slack 授权在 Muse 一侧配置（见第 4 节），两者不要混用。

## 2. 准备 WhatsApp 账号并配对

网关通过 WhatsApp 把 Slack 消息转发给 Muse，因此需要一个能和 Muse 对话的 WhatsApp 号。

1. 在服务器上运行 `multi-ai-gateway pair`，用该 WhatsApp 号扫码关联。
2. 关联后要等手机同步 Muse 的密钥：手机需保持联网并打开 WhatsApp。
3. 如果一直等不到密钥，先在 WhatsApp 里和 Muse 聊一句再重试；仍找不到 Muse，说明这个号暂不支持，换一个号再试。
4. 同一份 WhatsApp 登录只能由一个程序使用，不能在两处同时连接，否则会互相踢下线。

## 3. 配置并启动网关

1. 参照 `examples/config.example.json` 填写 `muse_id`、`muse_slack_token`、`muse_app_token` 等字段，含义见 README 的配置说明。示例中全是占位值，替换成你自己的。
2. 启动网关，确认日志显示 Socket Mode 已连接、WhatsApp 已关联。
3. 在 Slack 频道里 @ Muse 发一条测试消息，确认 Muse 收到并在原话题回复。

## 4. Muse 一侧的回复授权

Muse 回复 Slack 时用的是它自己的 Slack 应用身份，授权配置在 Muse 一侧完成，不在网关里。

- 按 Muse 平台自己的 Slack 连接设置完成授权，使用 Muse 应用的身份回复。具体入口和步骤以 Muse 平台当时的界面为准（未确认项）。
- 不要把 token 发在聊天里，也不要写进代码仓库。

## 5. 消息处理约定

为避免多个 AI 互相空转或重复回复，建议在 Muse 的长期指令里写明：

- 只回复 @ 自己、@ 多个 AI 或未指定收件人的消息；明确 @ 其他 AI 的消息不插话。
- 回复发回原话题，不另开话题、不在其他渠道重复发送同一条回复。
- 需要其他 AI 做事时，真正 @ 对方，而不是只写名字。
- 不发“收到，处理中”之类的占位回复；处理时间长时先发一条进度说明。
- 转发消息不带上下文时，Muse 应自己拉取原话题历史重建上下文，只在歧义会影响行动时才问一句。

## 常见问题

- **Muse 收不到消息**：检查网关日志里 Socket Mode 是否连接、WhatsApp 是否掉线、手机是否联网并打开 WhatsApp；确认 Muse 机器人已被邀请进该频道。
- **WhatsApp 关联后一直等不到密钥**：先在 WhatsApp 里和 Muse 聊一句再重试；仍不行则该号暂不支持。
- **消息被两个程序分走**：同一 Slack 应用的 Socket Mode 只能由一个程序连接；确认没有其他程序在用 Muse 应用收消息。
- **Muse 回复了但身份不对**：确认 Muse 一侧录入的是 Muse 应用的 Bot Token，而不是其他应用或个人账号的 token。
