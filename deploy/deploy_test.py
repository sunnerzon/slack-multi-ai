#!/usr/bin/env python3
"""deploy.py 的隔离测试：临时目录、假网关、假 Slack、假 systemctl 和假 claude，不碰线上，不调用模型。约 4 分钟。"""
import json, os, shutil, signal, subprocess, sys, tempfile, threading, time, unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

HERE = os.path.dirname(os.path.abspath(__file__))
FAKE_TOKEN = "xoxb-" + "0" * 20   # 拼出来，免得被密钥扫描拦下
GATEWAY = '''package main

import (
	"fmt"
	"net/http"
	"os"
)

var commit = "dev"

func healthy() bool { return true }

func main() {
	_, err := os.Stat(os.Getenv("HOME") + "/broken")
	http.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{"commit":%q,"slack":true,"cc":%v,"whatsapp":""}`, commit, healthy() && err != nil)
	})
	_ = http.ListenAndServe("ADDR", nil)
}
'''
TEST = 'package main\n\nimport "testing"\n\nfunc TestOK(t *testing.T) {}\n'
SYSTEMCTL = '''#!/bin/sh
echo "$*" >>"$HOME/calls"
[ "$2" = is-active ] && { echo active; exit; }
[ "$2" = restart ] || exit 0
[ -f "$HOME/pid" ] && kill "$(cat "$HOME/pid")" && sleep 0.3
"$HOME/.local/bin/multi-ai-gateway" run >/dev/null 2>&1 &
echo $! >"$HOME/pid"
'''


def read(path):
    with open(path) as f:
        return f.read()


class Slack(BaseHTTPRequestHandler):
    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        if self.server.down:
            return self.send_error(500)
        if self.path.endswith("chat.postMessage"):
            self.server.said.append(body["text"])
        self.send_response(200)
        self.end_headers()
        self.wfile.write(b'{"ok":true}')

    def log_message(self, *_):
        pass


class DeployTest(unittest.TestCase):
    def setUp(self):
        self.home = tempfile.mkdtemp(prefix="deploy-test-")
        self.addCleanup(shutil.rmtree, self.home, True)
        self.addCleanup(self.stop)
        self.slack = ThreadingHTTPServer(("127.0.0.1", 0), Slack)
        self.slack.said, self.slack.down = [], False
        threading.Thread(target=self.slack.serve_forever, daemon=True).start()
        self.addCleanup(self.slack.server_close)
        self.addCleanup(self.slack.shutdown)
        free = ThreadingHTTPServer(("127.0.0.1", 0), Slack)
        addr = f"127.0.0.1:{free.server_port}"
        free.server_close()
        self.repo = f"{self.home}/repo"
        self.state = f"{self.home}/.multi-ai-gateway/releases"
        self.write("repo/gateway/go.mod", "module fake\n\ngo 1.21\n")
        self.write("repo/gateway/main.go", GATEWAY.replace("ADDR", addr))
        self.write("repo/gateway/main_test.go", TEST)
        self.write("repo/deploy/deploy.py", read(f"{HERE}/deploy.py"))
        self.write(".multi-ai-gateway/config.json", json.dumps({"slack_token": "x", "default_channel": "C1", "local_addr": addr, "slack_api": f"http://127.0.0.1:{self.slack.server_port}/"}))
        self.tool("systemctl", SYSTEMCTL)
        self.tool("systemd-run", '#!/bin/sh\necho "systemd-run $*" >>"$HOME/calls"\n')
        self.tool("journalctl", f"#!/bin/sh\necho 日志 {FAKE_TOKEN}\n")
        self.tool("claude", '#!/bin/sh\necho "$*" >"$HOME/claude-args"\ncat >"$HOME/claude-in"\necho 根因已查明\n')
        go = json.loads(subprocess.run(["go", "env", "-json", "GOCACHE", "GOMODCACHE", "GOPATH"], capture_output=True, text=True, check=True).stdout)
        self.env = {**{k: v for k, v in os.environ.items() if k.upper() not in ("GATEWAY_DIR", "HTTPS_PROXY", "HTTP_PROXY", "ALL_PROXY")}, **go,
                    "HOME": self.home, "PATH": f"{self.home}/tools:{os.environ['PATH']}", "PYTHONDONTWRITEBYTECODE": "1", "GIT_CONFIG_GLOBAL": "/dev/null"}
        self.git("init", "-q")
        self.commit()

    def stop(self):
        try:
            os.kill(int(read(f"{self.home}/pid")), signal.SIGTERM)
        except (OSError, ValueError):
            pass

    def write(self, name, text):
        p = f"{self.home}/{name}"
        os.makedirs(os.path.dirname(p), exist_ok=True)
        with open(p, "w") as f:
            f.write(text)
        return p

    def tool(self, name, text):
        os.chmod(self.write(f"tools/{name}", text), 0o700)

    def git(self, *a):
        return subprocess.run(["git", "-c", "user.name=t", "-c", "user.email=t@example.com", *a], cwd=self.repo, env=self.env, capture_output=True, text=True, check=True).stdout.strip()

    def commit(self, name="", old="", new=""):
        if name:
            p = f"{self.repo}/{name}"
            text = read(p)
            self.assertIn(old, text)
            self.write(f"repo/{name}", text.replace(old, new, 1))
        self.git("add", "-A")
        self.git("commit", "-qm", "改动")
        return self.git("rev-parse", "--short=12", "HEAD")

    def dep(self, cmd):
        r = subprocess.run([sys.executable, f"{self.repo}/deploy/deploy.py", cmd], env=self.env, capture_output=True, text=True, timeout=170)
        return r.returncode, r.stdout + r.stderr

    def current(self):
        return json.loads(read(f"{self.state}/current.json"))

    def calls(self):
        try:
            return read(f"{self.home}/calls")
        except OSError:
            return ""

    def test_上线_失败自动退回_手动退回(self):
        v1 = self.commit("gateway/main_test.go", "TestOK", "TestFine")
        self.assertEqual(self.dep("deploy")[0], 0)
        self.assertEqual(self.current()["commit"], v1)
        v2 = self.commit("gateway/main_test.go", "TestFine", "TestGood")
        self.assertEqual(self.dep("deploy")[0], 0)
        self.assertEqual(self.current()["commit"], v2)
        self.commit("gateway/main.go", "bool { return true }", "bool { return false }")
        code, out = self.dep("deploy")
        self.assertEqual(code, 1)
        self.assertIn("已自动退回，现在正常", out)
        self.assertEqual(self.current()["commit"], v2)
        self.assertIn(v2, self.dep("status")[1])
        self.assertEqual(self.dep("rollback")[0], 0)
        self.assertEqual(self.current()["commit"], v1)
        self.assertNotIn("cc-connect", self.calls())   # 从不重启 cc-connect
        self.assertEqual(self.slack.said, [])          # 能自己退回的不打扰用户

    def test_检查不过就不碰线上(self):
        self.write("repo/note.txt", "没提交")
        self.assertIn("未提交", self.dep("deploy")[1])
        self.commit()
        self.commit("note.txt", "没提交", FAKE_TOKEN)
        self.assertIn("疑似有真实密钥", self.dep("deploy")[1])
        self.commit("note.txt", FAKE_TOKEN, "")
        self.commit("gateway/main_test.go", "{}", '{ t.Fatal("测试失败") }')
        code, out = self.dep("deploy")
        self.assertEqual(code, 1)
        self.assertIn("测试失败", out)
        self.assertEqual(self.calls(), "")
        self.assertFalse(os.path.exists(f"{self.home}/.local/bin/multi-ai-gateway"))

    def test_巡检先退回再修复(self):
        self.write(".multi-ai-gateway/releases/watch.json", "{}")
        # Slack 本身连不上：不算网关的错
        self.slack.down = True
        self.assertIn("外部原因", self.dep("watch")[1])
        self.slack.down = False
        self.assertEqual(self.dep("deploy")[0], 0)
        self.commit("gateway/main_test.go", "TestOK", "TestFine")
        self.assertEqual(self.dep("deploy")[0], 0)
        self.write("broken", "")   # 运行中坏掉，旧版本也救不回来
        self.env["GATEWAY_DIR"] = f"{self.home}/.multi-ai-gateway"
        subprocess.run([f"{self.home}/tools/systemctl", "--user", "restart", "multi-ai-gateway"], env=self.env)
        time.sleep(0.5)
        for _ in range(2):
            self.assertNotIn("自动退回", self.dep("watch")[1])
        self.assertIn("自动退回上一个版本", self.dep("watch")[1])
        self.assertTrue(self.current()["rolled_back"])
        self.assertNotIn("systemd-run", self.calls())
        self.dep("watch")
        self.assertIn("--unit=multi-ai-gateway-repair", self.calls())
        for _ in range(4):   # 12 小时内不再启动第二次
            self.dep("watch")
        self.assertEqual(self.calls().count("systemd-run"), 1)

    def test_修复时的权限_日志脱敏和通知(self):
        self.dep("repair")
        self.assertEqual(read(f"{self.home}/claude-args").strip(), "-p --permission-mode bypassPermissions")
        given = read(f"{self.home}/claude-in")
        self.assertIn("日志 <密钥>", given)
        self.assertNotIn(FAKE_TOKEN, given)
        self.assertEqual(len(self.slack.said), 2)
        self.assertIn("正在自动修复", self.slack.said[0])
        self.assertIn("没能自动修好", self.slack.said[1])   # 以健康检查为准，不信模型自己说的
        self.assertIn("根因已查明", self.slack.said[1])


if __name__ == "__main__":
    unittest.main()
