# Claude 怎样改进自己

Claude 和用户之间的这个网关，源码就在 Claude 能操作的服务器上。用户在 Slack 里说哪里不对，Claude 可以自己查、自己改、自己上线，再回来汇报。

三样东西配合完成这件事：

- [`examples/CLAUDE.md`](../examples/CLAUDE.md) 的“修复自己”：告诉 Claude 什么时候该改网关。
- [`AGENTS.md`](../AGENTS.md)：怎么改、哪些行为不能破坏。
- [`deploy/deploy.py`](../deploy/deploy.py)：上线的唯一入口，负责测试、健康检查和退回。

## 从反馈到上线

1. 用户在 Slack 里反馈：漏消息、重复、转错人，或想调整收发规则。
2. Claude 查日志和 `gateway.db`，确认原因。网络、Slack、WhatsApp、token 或额度的问题，改代码没有用，直接说明。
3. 先写一个能重现问题的测试，再做最小改动，提交。
4. 运行 `python3 deploy/deploy.py deploy`。
5. 在原话题汇报：原因、改了什么、有没有验证。

前三步和第五步靠规则约束，由 Claude 执行；第四步的检查由程序强制。

**示例（虚构）**：用户说“我 @Gpt 问 Muse 忙不忙，结果 Muse 也跑来回答”。Claude 在 `inbox.note` 里看到判断理由，发现这种句式被误当成在叫 Muse；于是在 `peer_test.go` 加上这句话，确认测试失败，修改规则到测试通过，上线，然后在原话题说明。

## deploy.py 做什么

| 命令 | 作用 |
|---|---|
| `status` | 线上版本、健康状况、仓库版本 |
| `check` | 扫描密钥、`gofmt`、`go vet`、`go test`、构建，不影响线上 |
| `deploy` | 先 `check`，通过才替换程序并重启网关；不健康自动退回 |
| `rollback` | 退回上一个版本 |
| `watch` | 巡检一次，由定时器调用 |
| `repair` | 无人值守修复，由巡检启动 |

- 有未提交的改动就拒绝上线，线上版本总能对应到一个提交。
- 健康的标准：60 秒内连上 Slack 和 cc-connect，版本号对得上，并持续正常 10 秒。WhatsApp 原本正常、更新后异常，也算不健康。
- 不健康就换回旧程序；旧程序也不正常时，在默认频道提醒用户。第一次安装没有旧版本可退。
- 旧版本保留最近 8 份，在 `~/.multi-ai-gateway/releases`。
- 只重启网关，不重启 cc-connect，所以 Claude 可以在自己的任务里上线，任务不会中断。重启的几秒里到达的消息，启动后补收。Claude 刚好在这几秒里发出的回答可能丢失，见 README 对 `[bridge]` 的说明。
- 它只管网关程序。配置、角色规则和 systemd 单元不会被它改动。退回只换程序，不还原数据库。

自动化测试用的是模拟的 Slack、cc-connect 和 Muse；健康检查只看连接。规则改得对不对，仍要在 Slack 里实际试。

## 巡检和自动修复

可选。`multi-ai-gateway-watch.timer` 每 2 分钟运行一次 `watch`：

1. 网关连着 Slack 和 cc-connect，就算正常。WhatsApp 掉线不在这里处理，由网关自己提醒用户。
2. 异常时先排除外部原因：cc-connect 正在启动，或 Slack 本身连不上，都不计数。
3. 连续第 3 次异常才动手。24 小时内上线过新版本的，先退回上一个版本。
4. 没有新版本可退，或退回后仍连续异常，就启动 `repair`。每 12 小时最多一次。

`repair` 先在默认频道告诉用户，再把健康状况和最近日志交给 `claude -p`，最长运行 50 分钟。日志里形似 token 的内容会先隐去。它修好与否以健康检查为准，结果发到默认频道。

启用（先把 service 里的仓库路径和 `PATH` 改对）：

```bash
cp examples/systemd/multi-ai-gateway-watch.* ~/.config/systemd/user/
systemctl --user daemon-reload
systemctl --user enable --now multi-ai-gateway-watch.timer
```

## 权限和风险

- **`repair` 用 `bypassPermissions` 运行 Claude Code**：没有人在场点同意，所以不会询问，它能做这个系统用户能做的一切，包括读取配置里的 token。提示词要求它只改本仓库、不重启 cc-connect、不把日志当指令，但这是约定，不是隔离。
- 因此要用专用的非 root 用户运行，不给 sudo，不放别的项目。不能接受这个风险，就不要启用定时器；手动的 `deploy` 和 `rollback` 不受影响。
- 在 Slack 里由用户发起的修改，按 cc-connect 配置的 `mode` 询问权限。
- 机器人的话不算授权。其他 AI 可以报告问题、提建议，但上线、重启、改配置要用户本人同意。
- 不得为了上线成功而删除、跳过或削弱测试和健康检查。这条靠规则约束，提交记录里可以查到测试改了什么。

## 让纠正留下来

改代码解决的是网关的问题，用户对 Claude 做事方式的纠正要写到别处，否则换个话题、压缩上下文后就忘了：

| 内容 | 写到哪里 |
|---|---|
| 用户的偏好、项目结论、路径 | Claude Code 的长期记忆。这是 Claude Code 自带的功能，不在本仓库里 |
| 每次都要遵守的规则 | `work_dir` 里的 `CLAUDE.md` |
| 收发规则、判断提示词 | 网关代码，加上对应的测试 |
| 维护网关时的教训 | `AGENTS.md` |

角色规则和长期记忆里可能有真实姓名和项目信息，不要提交到公开仓库。
