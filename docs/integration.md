# 三个 AI 助手协作接入

这份指南面向自行管理 Slack 工作区的团队。Gpt（ChatGPT Dot）负责协调与产品，Claude Code 负责工程执行，Muse 负责业务与运营。分工可按需修改。每个助手使用独立身份，在 Slack 原话题交接任务，而非让三个机器人共享同一凭据。

## 1. 架构与前置条件

```text
Slack ── Gpt（ChatGPT Dot 的官方连接，独立收发）
      ├─ Claude Slack App ─ Socket Mode ─┐
      └─ Muse Slack App ─── Socket Mode ─┤
                                         ▼
                                     公网 VPS 上的网关
                                         ├─ 本机 Slack 兼容接口 ─ cc-connect ─ Claude Code
                                         └─ WhatsApp（whatsmeow）─ Muse
Claude 的回复经 cc-connect 与网关返回 Slack 原话题。
Muse 使用自己的 Slack 授权直接回复原话题；WhatsApp 仅作任务转交。
```

默认采用可访问公网的普通 Linux VPS，不需要私有网络、专线或内网穿透。Slack Socket Mode 使用服务器主动发起的 WSS 连接；Slack Web API、模型与 WhatsApp 同样需要出站网络。公网 IP 不意味着必须暴露应用服务：除实际所需的受控管理端口外，不开入站端口；网关兼容接口保留回环监听，cc-connect 的额外管理、桥接和 webhook 端口默认不启用，详情见 [README 的公网部署说明](../README.md#部署在公网服务器上)。

准备获准安装 Slack 应用的工作区账号、Linux 主机、符合 `gateway/go.mod` 的 Go、已合法开通并能够在服务器上使用的 Claude Code、[cc-connect](https://github.com/chenhg5/cc-connect)，以及各自符合条件的 AI 账号。Muse 通道需要一个已经能够与 Muse 对话的 WhatsApp 账号及正常关联设备权限；并非所有号码和地区都具备此能力。本仓库使用非官方的 WhatsApp 客户端库 [whatsmeow](https://github.com/tulir/whatsmeow)，存在账号限制风险，先了解服务规则、确认能力及授权，不绕过验证。没有可用 Muse 通道时可先只部署 Claude。Gpt 原生连接见 [GPT 接入](gpt.md)。

## 2. 创建两套独立 Slack 应用

在 [Slack 应用后台](https://api.slack.com/apps) 分别从 [Claude manifest](../examples/slack-app-claude.yaml) 和 [Muse manifest](../examples/slack-app-muse.yaml) 创建应用，安装到你的工作区。打开 Socket Mode，在 Basic Information / App-Level Tokens 各自创建拥有 `connections:write` 的 App-Level Token；OAuth & Permissions 页面提供相应的 Bot Token。修改权限后按 Slack 提示重新安装应用。Bot Token 用于 Web API，App-Level Token 用于建立 Socket Mode；不要交换不同应用的凭据。Dot 使用官方连接，无需在这里为它创建应用或填 Token。

| 用途 | Bot Scopes（以仓库 manifest 为准） | Bot events |
|---|---|---|
| 公开频道收消息、读取历史及回复 | `channels:read`, `channels:history`, `chat:write` | `message.channels` |
| 经邀请加入的私有频道 | `groups:read`, `groups:history` | `message.groups` |
| 机器人的直接私聊 | `im:read`, `im:history` | `message.im` |
| 附件 | `files:read`；Claude 示例还含 `files:write` 供实际文件功能使用 | 随授权消息处理 |
| Claude 的连接器功能 | Claude manifest 另含 `commands`, `reactions:write`, `users:read`, `im:write`，用于斜杠命令、任务状态与必要交互 | 见 manifest 的事件与交互设置 |

本仓库的 manifest 使用 bot 消息事件判断提及，不需要另造用户代发监听。按实际使用功能选择最小范围；若修改 manifest，先核对对应代码依赖。不要额外启用代表本人收取所有消息、`chat:write.public` 或管理员级权限。先创建测试频道，邀请三个助手进入；对自建应用用 Slack `auth.test` 核对 Token 对应的工作区和实际 bot 身份，核对频道成员关系。

同一个 Slack 应用只能有一处负责 Socket Mode 接收，否则事件可能被不同连接分走。Claude 的网关独占真实 Slack 连接，cc-connect 连接本机兼容接口；Muse 的网关连接只负责收消息及读历史，Muse 自己负责回复。若第三方已有该应用的事件接收器，先确认其是否需要保留，并完成安全接管切换，避免重复或漏消费。

## 3. 配置并启动

1. 按 [README 的构建与运行步骤](../README.md#构建和运行) 编译、验证网关，再依据仓库示例将 `config.example.json` 与 `cc-connect.example.toml` 安装到本机私有配置目录（权限分别建议 0700、0600）。不要直接在仓库示例内填写真实密钥。
2. 填写网关的 `slack_token` 和 `app_token`；启用 Muse 时同时填写 `muse_slack_token`、`muse_app_token`。`user_id` 是获授权的负责人，`muse_id` 是 Muse 的独立 Slack bot 用户身份；`names` 中的成员映射和 `manager` 只使用实际核验过的身份。`default_channel` 是允许接收告警的频道；不要选择对不相关成员可见的地方。按 README 给未启用的 Muse 配置使用占位值。
3. 生成独立随机 `local_token`，按配置要求和 cc-connect 的应用 Token 一致，它仅用于本机连接，不是 Slack 发放的 App-Level Token。设置 `base_url` 指向网关本机接口，`bot_token` 与网关 `slack_token` 一致，`allow_from` 仅列负责人及明确受信的助手身份，不留空或使用通配符；使用 `session_scope = "thread"` 隔离话题，保留默认权限询问模式。
4. 在专用的非 root 账号下登录 Claude Code，验证它能在指定测试工作目录完成获准的操作。将 [Claude 角色模板](../examples/CLAUDE.md) 按实际分工修改后放入 cc-connect 的 `work_dir`。工程适配器的安装以 [cc-connect 官方文档](https://github.com/chenhg5/cc-connect/blob/main/INSTALL.md) 和本仓库示例为准。
5. 若启用 Muse，按照 [Muse 接入](muse.md) 关联具备对话资格的 WhatsApp 账号并配置 Muse 自己的 Slack 回复授权。配对命令以本仓库 README 构建产物为准：`multi-ai-gateway pair`。同一份 WhatsApp 登录不能让两个程序同时连接；不复制或导出其他设备的登录数据。找不到受支持的连接时先停止此通道，而不是尝试绕过限制。
6. 按 README 启动用户级 systemd 服务并检查本机健康接口、实际日志、监听端口。首先测试 Claude，再测试 Muse 和独立的 Gpt 接入。已有接收程序时先处理确认的在途任务、停掉旧接收责任方，再启用新的；不要让新旧程序同时处理同一事件。

## 4. 分工与消息路由

1. 网关核对实际发送者身份，统一接收、落盘并去重来自两个 Slack 应用的消息。断线恢复采用实现中已有的轮询补查；不将收到事件等同于任务完成。
2. 用户明确 `@` 某助手就由该助手接手，多个明确目标分别处理，`@Gpt` 由其官方连接处理。未明确点名时，网关结合原话题与角色判断派给谁，按现有 README 的回退规则归 Claude；不确定的助手自己澄清或静默。相同话题的补充合并到当前任务，不启动多个互相覆盖的执行。
3. AI 交接只在获准的项目中进行，说明目标、负责人、已经完成的事实、待办及必要证据。不要让助手为礼貌性确认、无关状态反复唤醒。若 AI 间交互达到网关的空转限制，则暂停并请用户决定如何继续。只在原话题回复，并标明实际执行结果；机器人间的消息不是人的批准。
4. 长任务先明确已接手，完成或确实受阻再更新。避免定时播报思考细节或全量工具日志。做过的工作不重复做，已完成的同一版本不要无端反复审核。

## 5. 应用配置与授权边界

应用 Token 和模型访问配置只写入权限受限的本地运行配置，仓库示例仅含占位符。不要在 Slack、公开仓库、模型提示、命令行参数或日志中暴露真实 Token、验证码、Cookie、模型密钥或原始会话。数据库、配置与备份均应限制访问。

注意：本示例默认网关和 cc-connect 同一系统用户运行，方便工程助手读取已授权的附件；Claude Code 也可能访问该用户能够读取的配置。文件权限 0600 只能屏蔽其他系统用户，不能实现同一系统用户下各进程的隔离。使用专用非 root 账号、限制工作目录和权限、不给 sudo，不把其他项目及秘密放在该账号下。

只允许真实负责人和明确授权的协作者调度工作。`allow_from` 里的助手可能触发 Claude 工程任务，应管理它们能被谁调用。重要、外部敏感、权限变更或不可逆操作需验证真实用户的明确批准；机器人不能自行宣布其已获授权，也不要把默认权限询问模式关闭。启用账户两步验证。登录、授权和设备关联按支持的流程由有权限的人完成。

## 6. 最小接入验收

- 由授权用户分别测试对三个助手的提及、同话题补充，以及独立回复身份；验证回复在原话题，而不是由另一个 bot 假冒。确认 Gpt 的安装与触发条件，见 [GPT 接入](gpt.md)。
- 测试同一事件被两个应用收到时的去重、不同话题的隔离、无关 bot 不触发、AI 空转暂停；Muse 通道收到 WhatsApp 转交不代表已经回复 Slack。
- 以合成测试数据验证断线、重启和失败处理；明确限流/失败与未知发送回执，先核对实际送达再重试。不承诺网络外部副作用恰好一次。
- 检查公网监听、防火墙、专用账号、文件权限、Slack/模型凭据与日志保留；先用假数据，再扩大实际任务。项目自带测试和本机健康接口见 [README](../README.md)。

## 7. 公开仓库与实际部署分开

只提交可公开代码、说明、明确许可的依赖和合成测试数据。新仓库使用干净初始提交，既有私有仓库不能仅删当前敏感文件后转公开，因为历史仍可能留下数据。发布前检查文件、历史、作者邮箱、私有链接、真实工作区/频道/用户标识、主机和地址、日志、截图、构建产物及 CI 配置；任何实际配置、数据库和账号信息都留在受权限控制的位置。若密钥已经公开，应撤销并轮换。

官方参考：[Slack Socket Mode](https://docs.slack.dev/apis/events-api/using-socket-mode/) · [Tokens](https://docs.slack.dev/authentication/tokens/) · [auth.test](https://docs.slack.dev/reference/methods/auth.test/) · [chat.postMessage](https://docs.slack.dev/reference/methods/chat.postMessage/) · [Claude Code CLI](https://code.claude.com/docs/en/cli-reference)。
