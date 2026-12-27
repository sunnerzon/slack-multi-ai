# slack-multi-ai

让 Claude、Gpt、Muse 三个 AI 在同一个 Slack 工作区里协作的网关代码。Go 单程序，一个 SQLite 文件存状态。

网关负责 Claude 和 Muse 两条通道：统一接收 Slack 消息、去重、判断该给谁、送达、失败重试。Gpt 不经过网关，它用自己的 Slack 应用收发，在网关眼里是一名可以 @ 的团队成员。

> 状态：代码的自动化测试用模拟的 Slack、cc-connect 和 Muse 完成；这份精简版还没有用真实账号做过三方联调，上线前请先在测试频道验证。

## 接入指南

- [三 AI 接入、角色分工与权限](docs/integration.md)
- [Gpt（ChatGPT Dot）官方连接](docs/gpt.md)
- [Muse 的 WhatsApp 转交与独立 Slack 回复](docs/muse.md)
- [Claude 怎样改进自己：修改、上线、退回和自动修复](docs/self-iteration.md)

Claude Code 的网关、cc-connect 配置与服务器部署命令见本页下方。

## 架构

```
Slack ──Claude 应用（Socket Mode）──┐
      ──Muse 应用（Socket Mode）────┤
                                    ▼
                    收件：去重、落盘、过滤发送者
                                    │
              点了名的直接派发；其余用 claude -p 判断该叫谁
                    │                               │
                    ▼                               ▼
        本机模拟的 Slack 接口                 WhatsApp（whatsmeow）
          127.0.0.1:17995                           │
                    │                               ▼
       cc-connect ── Claude Code                  Muse
                    │                               │
        回复经网关发回原话题            由 Muse 用自己的 Slack 应用回复
```

- 同一条消息被两个应用同时收到，只处理一次。WebSocket 断线时改用轮询，重连后补上漏掉的。
- 消息先写进 SQLite 再派发，网关重启后接着处理。
- 用户 @ 了谁就给谁；没点名时看在接谁的话，看不出来再交给模型判断，仍看不出来归 Claude。
- AI 之间在一个话题里来回过多（默认 12 条，管理者 30 条），会暂停并 @ 用户一次。

[cc-connect](https://github.com/chenhg5/cc-connect) 是第三方开源工具，负责把聊天消息交给本机的 Claude Code 并取回回答。本仓库不含它的代码，安装见它的 [INSTALL.md](https://github.com/chenhg5/cc-connect/blob/main/INSTALL.md)。

## 代码结构

| 文件 | 内容 |
|---|---|
| `gateway/main.go` | 命令入口、读配置、启动各循环、故障告警 |
| `gateway/core.go` | 配置定义、收件与去重、点名规则、轮询补漏、送给 Muse |
| `gateway/judge.go` | 没点名时的模型判断、提示词、AI 空转限制 |
| `gateway/claude.go` | 把消息交给 cc-connect，跟踪每个话题是否在执行 |
| `gateway/local.go` | 本机模拟的 Slack 接口，转发 Claude 的回复，失败存盘补发 |
| `gateway/card.go` | 把不断编辑的长消息改成只发新增部分 |
| `gateway/files.go` | 下载图片和附件供 Claude 查看，清理缓存 |
| `gateway/muse_app.go` | Muse 应用的连接、私聊、只有 Muse 在的频道 |
| `gateway/wa.go` | WhatsApp 连接，只向 Muse 发送 |
| `gateway/socket.go`、`slack.go` | Socket Mode 连接、Slack 接口调用和文字格式 |
| `gateway/store.go` | SQLite 表结构和读写 |
| `gateway/*_test.go` | 测试，只用本机的假 Slack、假 cc-connect 和假 Muse |
| `deploy/deploy.py` | 测试、上线、不健康自动退回、巡检和自动修复 |
| `deploy/deploy_test.py` | 上线流程的隔离测试，只用临时目录和假服务 |
| `AGENTS.md` | 写给 Claude 的维护规则 |
| `examples/` | 网关和 cc-connect 配置、Slack 应用 manifest、systemd 单元、Claude 的角色规则模板 |

## 两条通道怎么接

**Claude**：网关独占 Claude 应用的 Socket Mode 连接，cc-connect 不直接连 Slack，而是把 `base_url` 指向网关。网关经 `/link` 投递消息，等 cc-connect 确认收到；cc-connect 加减 👀 表示任务开始和结束；它调用 `chat.postMessage`、`chat.update` 时，由网关转发到真正的 Slack。任务执行中收到的新消息以 `/btw` 送进当前任务。Claude 回复 `NO_REPLY` 时由 cc-connect 静默处理。同一个 Slack 应用不能同时接网关和 cc-connect，否则 Slack 会把消息随机分给其中一个。

**Muse**：网关用 WhatsApp 把原话连同频道、话题和链接发给 Muse，发出就算完成，不等也不读它在 WhatsApp 里的回复。Muse 要用它自己的 Slack 应用回到原话题回答，这一步在 Muse 那边设置，不在本仓库的代码里。网关拿 Muse 应用的 token 只收消息和读历史，从不代它发言。没有关联 WhatsApp 时 Muse 通道不启用，Claude 照常可用。

WhatsApp 这一段用的是非官方客户端库 [whatsmeow](https://github.com/tulir/whatsmeow)，账号有被限制的可能，建议不要用重要的号码。

## 配置字段

`~/.multi-ai-gateway/config.json`，示例见 `examples/config.example.json`。目录可用环境变量 `GATEWAY_DIR` 改。

| 字段 | 必填 | 说明 |
|---|---|---|
| `slack_token` | 是 | Claude 应用的 Bot token（`xoxb-`） |
| `app_token` | | Claude 应用的 App-Level token（`xapp-`，权限 `connections:write`）。不填则只用轮询 |
| `user_id` | 是 | 你本人的 Slack 成员 ID，只处理这个人的话 |
| `user_name` | | 你的称呼，默认“用户” |
| `muse_id` | 是 | Muse 应用的机器人成员 ID；不用 Muse 时也要填，可填一个占位值 |
| `default_channel` | 是 | 发故障告警的频道 ID |
| `local_token` | 是 | 自己生成的随机串，以 `xapp-` 开头，只用于 cc-connect 连网关 |
| `muse_slack_token`、`muse_app_token` | | Muse 应用的两个 token，要么都填要么都不填。不填时收不到 Muse 私聊 |
| `names` | | 成员 ID → 名称。Muse 只接收列在这里的机器人的话 |
| `manager` | | 项目管理者的名称，与 `names` 中一致 |
| `claude_role`、`muse_role` | | 各自负责什么，用于判断该叫谁 |
| `muse_topics` | | 明显归 Muse 的词，出现时不按“接着上一个人说”处理 |
| `local_addr` | | 本机接口地址，默认 `127.0.0.1:17995` |
| `proxy` | | 访问外网的代理，默认取 `HTTPS_PROXY` |
| `max_rounds` | | AI 来回多少条后暂停，同时覆盖两个默认值 |
| `start` | | 只处理这个 Slack 时间戳之后的消息，默认从首次启动开始 |
| `cc_dir` | | cc-connect 的数据目录，默认 `~/.cc-connect` |
| `bridge_port`、`bridge_token`、`bridge_project` | | 可选，见下文端口说明 |
| `slack_api`、`poll_ms` | | 仅测试用 |

环境变量 `GATEWAY_JUDGE_MODEL` 可换判断用的模型，默认 `haiku`。

## 构建和运行

需要 Linux、`gateway/go.mod` 里写明版本的 Go，以及已安装并登录的 Claude Code（`claude` 要在 `PATH` 里）。

```bash
cd gateway
go vet . && go test .
go build -trimpath -o ~/.local/bin/multi-ai-gateway .
cd ..

# 配置，填好后再启动
install -d -m 700 ~/.multi-ai-gateway ~/.cc-connect
install -m 600 examples/config.example.json ~/.multi-ai-gateway/config.json
install -m 600 examples/cc-connect.example.toml ~/.cc-connect/config.toml

# 用 Muse 时：扫码关联 WhatsApp
multi-ai-gateway pair

# 常驻运行
install -d ~/.config/systemd/user
cp examples/systemd/multi-ai-gateway.service examples/systemd/cc-connect.service ~/.config/systemd/user/
systemctl --user daemon-reload
systemctl --user enable --now multi-ai-gateway cc-connect
loginctl enable-linger   # 退出登录后继续运行
```

Slack 应用用 `examples/slack-app-claude.yaml` 和 `examples/slack-app-muse.yaml` 创建，装好后把应用邀请进要用的频道。把 `examples/CLAUDE.md` 改好后放到 cc-connect 的 `work_dir`。

验证：

```bash
curl -s http://127.0.0.1:17995/health   # "ok":true 表示 Slack 和 cc-connect 都已连上，WhatsApp 没有故障
journalctl --user -u multi-ai-gateway -f
```

然后在频道里 @Claude 说一句话，应在同一话题里得到回复。`whatsapp` 为空表示正常，或从未关联过。

之后更新网关用 `python3 deploy/deploy.py deploy`：先测试再上线，不健康自动退回，不重启 cc-connect。需要 git 和 Python 3。巡检和自动修复是可选的，见 [docs/self-iteration.md](docs/self-iteration.md)。

## 部署在公网服务器上

**不需要开放任何入站端口。** 以下连接都由服务器主动向外发起：

- 两个 Slack 应用的 Socket Mode（WSS）、Slack 接口和文件下载（HTTPS）
- WhatsApp
- Claude Code 到模型服务

**防火墙只放行 SSH**，云厂商的安全组也一样。监听情况：

| 端口 | 程序 | 范围 |
|---|---|---|
| 17995 | 网关 | 默认只在 127.0.0.1。不要把 `local_addr` 改成对外地址：没有加密，`/health` 也不需要认证 |
| 无 | cc-connect，按示例配置 | 只用本机 unix 套接字 |
| 9810、9820 等 | cc-connect 的 `[bridge]`、`[management]`、`[webhook]` | 示例没有启用。启用后会在**所有网卡**上监听（按 v1.5.5 源码），必须由防火墙挡住 |

`[bridge]` 只有一个用处：网关重启期间 Claude 刚好答完时，从 cc-connect 的历史里找回这条回答。不启用时这种回答可能丢失，再问一次即可。要启用就填 `bridge_*` 三项，并确认防火墙已挡住该端口。

启动后用 `ss -ltnp` 核对一遍，除 SSH 外不应有监听在 `0.0.0.0`、`*` 或 `[::]` 的端口属于这两个程序。

**账号和文件**

- 建一个专用的非 root 用户运行网关和 cc-connect，不给 sudo，不放别的项目和密钥。两者要用同一个用户，因为 Claude 要读网关下载的附件。
- 两个配置文件权限设为 600。网关自己建的目录和文件只有本用户可读。
- `gateway.db` 保存收到的消息原文，`wa.db` 保存 WhatsApp 登录凭据，备份时按密钥对待。没点名的消息会连同近期对话一起发给 Claude 模型做判断。

**谁能指挥 AI**

Claude Code 能在服务器上执行命令。能让它听话的人，就等于拿到了这个系统用户的权限；它也读得到同一用户下的配置和 token。现有的限制是：

- 网关只处理 `user_id` 本人的消息，其他真人的消息直接忽略；Claude 的私聊也只认本人。
- cc-connect 的 `allow_from` 再限制一次。斜杠命令由网关原样转交，只靠这一项把关，所以要列出具体成员，不要留空或写 `*`（两者都表示谁都可以）。
- 机器人的话会标明“不等于用户授权”，等待授权时不会送给 Claude，避免被当成同意。这是提示和流程上的约束，不是系统权限隔离。
- `allow_from` 里的机器人可以让 Claude 干活。只列信得过的，并管好它们各自能被谁使用。
- 示例用 `mode = "default"`，敏感操作会先在话题里问你。改成 `bypassPermissions` 就不再询问，公网服务器上不建议。

你的 Slack 账号要开两步验证：账号被盗，服务器也就被人控制了。

## 许可证

[MIT](LICENSE)
