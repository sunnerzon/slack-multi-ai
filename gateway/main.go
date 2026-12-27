// multi-ai-gateway：一个工作区里的 Slack 统一收发。Slack → 收件箱 → cc-connect（Claude）/ WhatsApp（Muse）
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/mdp/qrterminal/v3"
)

const slackAPI = "https://slack.com/api/"

func main() {
	log.SetFlags(log.LstdFlags)
	home, _ := os.UserHomeDir()
	dir := os.Getenv("GATEWAY_DIR")
	if dir == "" {
		dir = filepath.Join(home, ".multi-ai-gateway")
	}
	syscall.Umask(0o077)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		log.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	cmd := ""
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	var err error
	switch cmd {
	case "pair":
		err = locked(dir, "wa.lock", func() error { return pair(ctx, dir) })
	case "run":
		err = locked(dir, "run.lock", func() error { return run(ctx, dir) })
	default:
		fmt.Println("用法: multi-ai-gateway pair（扫码关联 WhatsApp） | run（常驻运行）")
		os.Exit(2)
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintln(os.Stderr, "✗", err)
		os.Exit(1)
	}
}

func tryLock(path string) (func(), bool) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, false
	}
	if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		f.Close()
		return nil, false
	}
	return func() { f.Close() }, true
}

func locked(dir, name string, fn func() error) error {
	unlock, ok := tryLock(filepath.Join(dir, name))
	if !ok {
		if name == "wa.lock" {
			return errors.New("WhatsApp 正由常驻网关使用。已经关联好了，直接在 Slack 里 @Muse 即可")
		}
		return errors.New("网关已在运行")
	}
	defer unlock()
	return fn()
}

func loadConfig(dir string) (c Config, err error) {
	b, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if err != nil {
		return c, err
	}
	if err = json.Unmarshal(b, &c); err != nil {
		return c, fmt.Errorf("config.json 格式不对: %w", err)
	}
	if c.UserName == "" {
		c.UserName = "用户"
	}
	if c.Proxy == "" {
		c.Proxy = os.Getenv("HTTPS_PROXY")
	}
	return
}

func (c Config) localAddr() string {
	if c.LocalAddr != "" {
		return c.LocalAddr
	}
	return "127.0.0.1:17995"
}

func pair(ctx context.Context, dir string) error {
	cfg, err := loadConfig(dir)
	if err != nil {
		return err
	}
	w, err := openWA(ctx, dir, cfg.Proxy)
	if err != nil {
		return err
	}
	defer w.cli.Disconnect()
	if w.paired() {
		fmt.Println("这台设备已关联过 WhatsApp，正在检查连接……")
		if err := w.cli.ConnectContext(ctx); err != nil {
			return err
		}
	}
	for !w.paired() {
		qr, err := w.cli.GetQRChannel(ctx)
		if err != nil {
			return err
		}
		if err = w.cli.ConnectContext(ctx); err != nil {
			return fmt.Errorf("连接 WhatsApp 失败: %w", err)
		}
		result := ""
		for it := range qr {
			if it.Event == "code" {
				fmt.Print("\033[H\033[2J手机打开 WhatsApp → 设置 → 已关联的设备 → 关联设备，扫描下面的二维码（会自动刷新）\n\n")
				qrterminal.GenerateHalfBlock(it.Code, qrterminal.L, os.Stdout)
			} else {
				result = it.Event
				if it.Error != nil {
					result += ": " + it.Error.Error()
				}
			}
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if result == "success" {
			break
		}
		w.cli.Disconnect()
		if result != "timeout" {
			return fmt.Errorf("关联失败: %s", result)
		}
	}
	fmt.Println("\n✓ 已关联，正在等手机同步 Muse 的加密密钥（请保持手机联网并打开 WhatsApp）……")
	for i := 0; i < 180; i++ {
		if w.Ready() {
			fmt.Println("✓ 已就绪。常驻网关会在十几秒内自动接上，之后直接在 Slack 里 @Muse 即可")
			sleep(ctx, 5*time.Second) // 留时间写完初始同步
			return nil
		}
		if p, _ := w.problem.Load().(string); p != "" {
			return errors.New(p)
		}
		sleep(ctx, time.Second)
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	return errors.New("3 分钟内没有等到 Muse 密钥。请在手机的 WhatsApp 里先和 Muse 聊一句，再重新运行 pair；如果找不到 Muse，说明这个号暂不支持")
}

func newSlack(token, proxy string) *Slack {
	tr := &http.Transport{MaxIdleConns: 4, IdleConnTimeout: 60 * time.Second}
	if u, err := url.Parse(proxy); err == nil && proxy != "" {
		tr.Proxy = http.ProxyURL(u)
	}
	return &Slack{Token: token, Base: slackAPI, HTTP: &http.Client{Timeout: 30 * time.Second, Transport: tr}, Backoff: time.Second}
}

// waLink 让网关在没有关联 WhatsApp 时也能为 Claude 服务；扫码后自动接上，登出后自动等待重新扫码。
type waLink struct {
	cur atomic.Pointer[WA]
	c   *Core
}

func (l *waLink) Ready() bool { w := l.cur.Load(); return w != nil && w.Ready() }
func (l *waLink) NewID() string {
	if w := l.cur.Load(); w != nil {
		return w.NewID()
	}
	return ""
}
func (l *waLink) Send(ctx context.Context, id, text string) error {
	if w := l.cur.Load(); w != nil {
		return w.Send(ctx, id, text)
	}
	return errors.New("WhatsApp 未关联")
}

func (l *waLink) status() string {
	if l.c.DB.get("wa_paired") != "1" {
		return "" // 从未关联过：Muse 功能尚未启用，不算故障
	}
	if w := l.cur.Load(); w != nil {
		return w.status()
	}
	return "WhatsApp 已登出，需要重新扫码"
}

func (l *waLink) run(ctx context.Context, dir, proxy string) {
	for ctx.Err() == nil {
		if l.cur.Load() == nil && hasDevice(filepath.Join(dir, "wa.db")) {
			if unlock, ok := tryLock(filepath.Join(dir, "wa.lock")); ok {
				l.serve(ctx, dir, proxy)
				unlock()
			}
		}
		sleep(ctx, 10*time.Second)
	}
}

func (l *waLink) serve(ctx context.Context, dir, proxy string) {
	w, err := openWA(ctx, dir, proxy)
	if err != nil {
		log.Printf("打开 WhatsApp 失败: %v", err)
		return
	}
	defer w.close()
	if !w.paired() {
		return
	}
	w.onAlert = func(t string) { _ = l.c.alert(ctx, t) }
	if err = w.cli.ConnectContext(ctx); err != nil {
		log.Printf("连接 WhatsApp 失败，将自动重试: %v", err)
	}
	_ = l.c.DB.set("wa_paired", "1")
	l.cur.Store(w)
	log.Print("WhatsApp 已接入，Muse 功能启用")
	for ctx.Err() == nil && w.paired() {
		sleep(ctx, 2*time.Second)
	}
	l.cur.Store(nil)
}

func run(ctx context.Context, dir string) error {
	cfg, err := loadConfig(dir)
	if err != nil {
		return err
	}
	if cfg.SlackToken == "" || cfg.UserID == "" || cfg.MuseID == "" || cfg.DefaultChannel == "" || cfg.LocalToken == "" {
		return errors.New("配置不完整：slack_token、user_id、muse_id、default_channel、local_token 都要填")
	}
	db, err := openStore(filepath.Join(dir, "gateway.db"))
	if err != nil {
		return err
	}
	defer db.db.Close()
	if cfg.Start == "" { // 首次启动：从现在开始处理，不翻旧消息
		if cfg.Start = db.get("start"); cfg.Start == "" {
			cfg.Start = fmt.Sprintf("%d.000000", time.Now().Unix())
			if err = db.set("start", cfg.Start); err != nil {
				return err
			}
		}
	}
	sl := newSlack(cfg.SlackToken, cfg.Proxy)
	if cfg.SlackAPI != "" {
		sl.Base = cfg.SlackAPI
	}
	link := &waLink{}
	c := newCore(cfg, db, sl, link)
	link.c, c.Me = c, cfg.MuseID
	c.MuseState = link.status
	c.MuseOn = func() bool { return db.get("wa_paired") == "1" }
	if cfg.PollMS > 0 {
		c.PollOffline = time.Duration(cfg.PollMS) * time.Millisecond
	}
	if cfg.MaxRounds > 0 {
		c.MaxRounds, c.MaxRoundsManager = cfg.MaxRounds, cfg.MaxRounds
	}
	for {
		d, err := c.Slack.call(ctx, "auth.test", url.Values{})
		if err == nil {
			c.Self, c.Team, c.TeamID, c.scopes = d.UserID, d.URL, d.TeamID, d.Scopes
			break
		}
		if _, bad := errors.AsType[SlackError](err); bad || ctx.Err() != nil {
			return fmt.Errorf("Slack 凭据: %w", err)
		}
		log.Printf("暂时连不上 Slack，5 秒后重试: %v", err)
		sleep(ctx, 5*time.Second)
	}
	c.names[c.Self] = "Claude"
	c.names[c.Me] = "Muse"

	addr := cfg.localAddr()
	c.Files = filepath.Join(dir, "files")
	c.tidyFiles(cacheMax)
	local := newLocal(c, addr, cfg.LocalToken)
	c.Claude = newClaude(c, local)
	c.Claude.configure(cfg)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: local.handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	mk := func(token string) *Slack {
		s := newSlack(token, cfg.Proxy)
		s.Base = sl.Base
		return s
	}
	museApp := mk(cfg.MuseAppToken)
	if c.Muse = newMuseApp(c, mk(cfg.MuseSlackToken), museApp, &http.Client{Transport: museApp.HTTP.Transport}); c.Muse == nil || c.Muse.sock == nil {
		_, _ = db.db.Exec(`DELETE FROM kv WHERE k=?`, museSince) // 停用期间的消息以后重新启用时不补
	}
	var sock *Socket
	if cfg.AppToken != "" {
		app := newSlack(cfg.AppToken, cfg.Proxy)
		sock = newSocket(app, &http.Client{Transport: app.HTTP.Transport})
		sock.OnMsg, sock.OnUp, sock.OnOther = c.live, c.wake, local.raw
		c.SlackUp = sock.online
		go sock.run(ctx)
	} else {
		log.Print("未配置 app_token，使用轮询接收")
	}
	go c.runPoller(ctx, sock.online)
	if c.Muse != nil {
		go c.Muse.run(ctx)
	}
	go c.runReviewer(ctx)
	go c.Claude.run(ctx)
	go link.run(ctx, dir, cfg.Proxy) // WhatsApp 登录同时只能由一个程序使用
	go c.monitor(ctx, func() string {
		var bad []string
		if _, up := local.up(); !up {
			bad = append(bad, "我的后台服务没连上，暂时收不到消息")
		}
		if s := link.status(); s != "" {
			bad = append(bad, s)
		}
		return strings.Join(bad, "；")
	})
	log.Printf("网关已启动，本机 Slack 在 %s", addr)
	c.runWorker(ctx)
	return nil
}

// monitor 在持续异常 5 分钟后告警一次，恢复后再通知。
func (c *Core) monitor(ctx context.Context, status func() string) {
	var since time.Time
	told := ""
	for ctx.Err() == nil {
		s := status()
		switch {
		case s == "":
			if told != "" && c.alert(ctx, "已经恢复，正在处理排队的消息。") == nil {
				told = ""
			}
			since = time.Time{}
		case since.IsZero():
			since = time.Now()
		case time.Since(since) > 5*time.Minute && told == "":
			n := c.DB.count(`SELECT COUNT(*) FROM jobs WHERE state IN ('queued','sending')`)
			if c.alert(ctx, fmt.Sprintf("%s，已经 5 分钟。有 %d 条消息在排队，恢复后会自动处理。", s, n)) == nil {
				told = s
			}
		}
		sleep(ctx, 15*time.Second)
	}
}
