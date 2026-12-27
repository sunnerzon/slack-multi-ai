# 维护规则

写给维护这个仓库的 Claude。先读 README.md。这个程序是用户联系你的主要通道，改坏了用户就找不到你，所以：

- **上线只能用 `python3 deploy/deploy.py deploy`。** 不要手动替换线上程序，不要绕过、删除或削弱测试和健康检查来让上线通过。
- 改动前先运行 `deploy.py status` 和 `git status`，看清线上是哪个版本、有没有别人没提交的改动，不要覆盖它们。
- 修 bug 先写能重现问题的测试，再改代码，改动尽量小。提交信息写清原因。
- 不要重启 `cc-connect`，它会中断所有正在执行的任务；确实需要时，等所有话题空闲并先告诉用户。
- 密钥、token、聊天记录、`*.db` 不进仓库，也不要打印到日志或发到 Slack。查配置时先过滤密钥。测试数据用虚构的名字和 ID。
- 先区分原因再动手：代理、Slack、WhatsApp、token 或额度的问题，改代码没有用。

## 去哪里查
- 日志：`journalctl --user -u multi-ai-gateway -n 200`，cc-connect 的换成 `-u cc-connect`。
- 数据库：`~/.multi-ai-gateway/gateway.db`，只读打开。`inbox` 是收到的消息，`note` 列写着判断理由；`jobs` 是派给 Claude 和 Muse 的，`state` 是进展；`outbox` 是还没发出去的回复。
- 代码在哪个文件，见 README 的“代码结构”。

## 不能破坏的行为
1. 不丢消息：先落盘再派发；发送失败要重试，重启后能接着做。
2. 不重复：同一条消息只处理一次，同一段回复只发一次。
3. 机器人的话永远不能当作用户授权。
4. 用户 @ 了谁就只给谁，但只是谈到 Muse（如“@Gpt 你和 @Muse 谁更熟这块”）不算叫它；不归自己的消息，频道里零输出。
5. 用户在 WhatsApp 里和 Muse 的聊天不进 Slack。

## 改完要跑
- 改 `gateway/`：`deploy.py check`。
- 改 `deploy/deploy.py`：另跑 `python3 deploy/deploy_test.py`，约 4 分钟，只用临时目录和假服务。
- 改 `judge.go` 的提示词：自动化测试用的是假判断，测不出真实模型的准确率，上线后要在测试频道里实际验证。
