package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	museDM, claudeDM = "D0MUSE0001", "D0CLAUDE01"
	solo             = "C0MUSEONLY" // 只有 Muse 应用在的频道
	allScopes        = "channels:read,channels:history,groups:read,groups:history,im:read,im:history"
)

// appView 是某一个应用眼里的 Slack：只看得到自己所在的频道和私聊。
type appView struct {
	*fakeSlack
	id    string
	mu    sync.Mutex
	rooms map[string]Room
	reads map[string]int // 读过哪些频道的历史
	down  bool
}

func (v *appView) set(rs ...Room) {
	v.mu.Lock()
	defer v.mu.Unlock()
	for _, r := range rs {
		v.rooms[r.ID] = r
	}
}

func (v *appView) read(ch string) int { v.mu.Lock(); defer v.mu.Unlock(); return v.reads[ch] }

func (v *appView) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	method, at := filepath.Base(r.URL.Path), r.Form.Get("channel")
	v.mu.Lock()
	room, ok := v.rooms[at]
	var all []Room
	for _, x := range v.rooms {
		all = append(all, x)
	}
	if strings.HasPrefix(method, "conversations.history") || method == "conversations.replies" {
		v.reads[at]++
	}
	down := v.down
	v.mu.Unlock()
	out := map[string]any{"ok": true}
	switch {
	case down:
		w.WriteHeader(500)
		return
	case method == "auth.test":
		w.Header().Set("X-Oauth-Scopes", allScopes)
		out["user_id"], out["team_id"] = v.id, "T1"
	case method == "conversations.list":
		out["channels"] = all
	case !ok || !room.Member && !room.IM && method != "conversations.info":
		out = map[string]any{"ok": false, "error": "channel_not_found"}
	case method == "conversations.info":
		out["channel"] = room
	default:
		v.fakeSlack.ServeHTTP(w, r)
		return
	}
	_ = json.NewEncoder(w).Encode(out)
}

// twoApps 是接了两个应用的网关，各有自己的假连接。Claude 应用不在 solo 和 Muse 私聊里。
type twoApps struct {
	*env
	cv, mv *appView
	ch, mh *wsHub
	cs     *Socket
	mBase  string
	hBase  string
}

func hub(t *testing.T) (*wsHub, string) {
	h := &wsHub{open: true}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	h.url = srv.URL
	return h, srv.URL + "/"
}

func setupTwo(t *testing.T) *twoApps {
	t.Helper()
	x := &twoApps{env: setupEnv(t)}
	view := func(id string, rs ...Room) (*appView, string) {
		v := &appView{fakeSlack: x.s, id: id, rooms: map[string]Room{}, reads: map[string]int{}}
		v.set(rs...)
		srv := httptest.NewServer(v)
		t.Cleanup(srv.Close)
		return v, srv.URL + "/"
	}
	both := Room{ID: ch, Name: "general", Member: true}
	x.cv, x.url = view(claude, both, Room{ID: claudeDM, IM: true, User: user})
	x.mv, x.mBase = view(me, both, Room{ID: solo, Name: "solo", Private: true, Member: true}, Room{ID: museDM, IM: true, User: user}, Room{ID: "D0OTHER001", IM: true, User: human})
	x.mh, x.hBase = hub(t)
	x.ch, _ = hub(t)
	x.boot(nil)
	return x
}

// boot 模拟（重新）启动，set 用来改配置。
func (x *twoApps) boot(set func(*Config)) {
	x.t.Helper()
	x.open()
	c := x.c
	c.scopes, c.Claude = allScopes, newClaude(c, newLocal(c, "", "local"))
	c.Cfg.MuseSlackToken, c.Cfg.MuseAppToken, c.Cfg.AppToken = "muse", "muse-app", "claude-app"
	if set != nil {
		set(&c.Cfg)
	}
	api := func(tok, base string) *Slack {
		return &Slack{Token: tok, Base: base, HTTP: http.DefaultClient, Backoff: time.Millisecond}
	}
	c.Muse = newMuseApp(c, api("muse", x.mBase), api("muse-app", x.hBase), nil)
	if c.Muse != nil && c.Muse.sock != nil {
		c.Muse.sock.Retry = 5 * time.Millisecond
	}
	x.cs = newSocket(api("claude-app", x.ch.url+"/"), nil)
	x.cs.OnMsg, x.cs.OnUp, x.cs.OnOther, x.cs.Retry = c.live, c.wake, c.Claude.local.raw, 5*time.Millisecond
	c.SlackUp = x.cs.online
}

// verified 只核对 token，不开连接，用来直接测收件。
func (x *twoApps) verified() {
	x.t.Helper()
	if err := x.c.Muse.verify(x.t.Context()); err != nil {
		x.t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond) // 启用时间精确到毫秒
}

// run 开两条连接和两边的核对，返回停止函数。
func (x *twoApps) run() (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	c := x.c
	c.PollOnline, c.PollOffline = time.Hour, 10*time.Millisecond // 在线时只有重连才会核对
	wg.Go(func() { x.cs.run(ctx) })
	wg.Go(func() { c.runPoller(ctx, x.cs.online) })
	wg.Go(func() { c.Muse.run(ctx) })
	waitFor(x.t, "两条连接都在线", func() bool { return x.cs.online() && c.Muse.sock.online() })
	waitFor(x.t, "第一遍核对", func() bool { return c.DB.get("since:"+solo) != "" && x.mv.read(museDM) > 0 })
	time.Sleep(5 * time.Millisecond)
	return sync.OnceFunc(func() { cancel(); x.mh.drop(true); x.ch.drop(true); wg.Wait() })
}

func (x *twoApps) jobsOf(ts string) (out []string) {
	js, err := x.c.DB.jobs(`ts=? ORDER BY dst`, ts)
	if err != nil {
		x.t.Fatal(err)
	}
	for _, j := range js {
		out = append(out, j.Dst)
	}
	return
}

func ackCount(h *wsHub) int { h.mu.Lock(); defer h.mu.Unlock(); return h.acks }

func Test两条连接送来同一条只处理一次(t *testing.T) {
	t.Parallel()
	x := setupTwo(t)
	defer x.run()()
	for i, order := range [][]*wsHub{{x.ch, x.mh}, {x.mh, x.ch}} { // 谁先到都一样
		m := x.s.say(ch, user, at+"先后", "")
		for _, h := range order {
			n := ackCount(h)
			h.push(ch, m)
			waitFor(t, "各自确认", func() bool { return ackCount(h) == n+1 })
		}
		eq(t, x.jobsOf(m.TS), []string{toMuse})
		is(t, x.c.DB.count(`SELECT COUNT(*) FROM inbox`), i+1)
		is(t, x.c.DB.count(`SELECT COUNT(*) FROM heard`), i+1)
	}
	var want []string
	a, b := ackCount(x.ch), ackCount(x.mh)
	for i := range 20 { // 同时到，叫 Claude 的也一样
		who := at
		if i%2 == 0 {
			who = "<@" + claude + "> "
		}
		m := x.s.say(ch, user, who+fmt.Sprint(i), "")
		want = append(want, m.TS)
		var wg sync.WaitGroup
		wg.Go(func() { x.ch.push(ch, m) })
		wg.Go(func() { x.mh.push(ch, m) })
		wg.Wait()
	}
	waitFor(t, "全部确认", func() bool { return ackCount(x.ch) == a+20 && ackCount(x.mh) == b+20 })
	for i, ts := range want {
		eq(t, x.jobsOf(ts), []string{[]string{toClaude, toMuse}[i%2]})
	}
	is(t, x.c.DB.count(`SELECT COUNT(*) FROM inbox`), 22)
}

func Test一条连接断开不影响另一条且重连后补漏(t *testing.T) {
	t.Parallel()
	x := setupTwo(t)
	defer x.run()()
	c := x.c
	got := func(ts string, want ...string) {
		t.Helper()
		waitFor(t, "收到 "+ts, func() bool { return slices.Equal(x.jobsOf(ts), want) })
	}
	// Muse 断线：Claude 照常；断线时 Muse 的私聊、话题、只有它在的频道、新开的频道都补上
	first := x.s.say(museDM, user, "在线时说的", "")
	x.mh.push(museDM, first)
	got(first.TS, toMuse)
	c.mu.Lock()
	c.PollOffline = time.Hour // 之后只能靠重连后的核对
	c.mu.Unlock()
	x.mh.drop(false)
	waitFor(t, "Muse 断线", func() bool { return !c.Muse.sock.online() })
	is(t, x.cs.online(), true)
	h := c.health()
	is(t, h["slack"], true)
	is(t, fmt.Sprint(h["slack_apps"]), "map[claude:true muse:false]")
	m := x.s.say(ch, user, "<@"+claude+"> Muse 断线时", "")
	x.ch.push(ch, m)
	got(m.TS, toClaude)
	x.mv.set(Room{ID: "D0MUSENEW1", IM: true, User: user}) // 断线时才新开的私聊
	missed := []Msg{x.s.say("D0MUSENEW1", user, "新私聊漏掉的", ""), x.s.say(museDM, user, "私聊漏掉的", ""), x.s.say(museDM, user, "私聊话题里漏掉的", first.TS), x.s.say(solo, user, at+"频道漏掉的", "")}
	x.s.say("D0OTHER001", human, "别人和 Muse 的私聊", "")
	x.mh.drop(true)
	waitFor(t, "Muse 重连", c.Muse.sock.online)
	for _, m := range missed {
		got(m.TS, toMuse)
	}
	is(t, x.mv.read("D0OTHER001"), 0)
	is(t, x.mv.read(ch), 0) // 两个应用都在的由 Claude 应用核对
	is(t, x.cv.read(museDM)+x.cv.read(solo), 0)

	// 反过来 Claude 断线
	x.ch.drop(false)
	waitFor(t, "Claude 断线", func() bool { return !x.cs.online() })
	is(t, c.Muse.sock.online(), true)
	m = x.s.say(museDM, user, "Claude 断线时", "")
	x.mh.push(museDM, m)
	got(m.TS, toMuse)
	m = x.s.say(ch, user, "<@"+claude+"> 从 Muse 应用进来的", "")
	x.mh.push(ch, m)
	got(m.TS, toClaude)
	m = x.s.say(ch, user, "<@"+claude+"> 两边都没推的", "")
	x.ch.drop(true)
	got(m.TS, toClaude)
	is(t, c.health()["muse_slack"], "")
}

func Test只有Muse应用在的频道(t *testing.T) {
	t.Parallel()
	x := setupTwo(t)
	x.s.say(solo, user, at+"启用之前的旧消息", "")
	x.verified()
	c := x.c
	if err := c.Muse.poll(t.Context(), solo, true); err != nil {
		t.Fatal(err)
	}
	is(t, x.c.DB.count(`SELECT COUNT(*) FROM inbox`), 0)
	time.Sleep(2 * time.Millisecond)
	root := x.s.say(solo, user, "请Muse看看", "") // 没点名的照样判断，但不会派给 Claude
	c.Muse.live(solo, root)
	is(t, x.c.DB.count(`SELECT COUNT(*) FROM inbox WHERE need='muse'`), 1)
	x.judge = func(string) string {
		return `{"claude":{"act":true,"confidence":1},"muse":{"act":true,"confidence":1}}`
	}
	x.idleMuse()
	eq(t, x.jobsOf(root.TS), []string{toMuse})
	both := x.s.say(solo, user, "<@"+claude+"> 和 "+at+"一起看", "")
	c.Muse.live(solo, both)
	x.idleMuse()
	eq(t, x.jobsOf(both.TS), []string{toMuse})

	// 早于网关启动的话题：上下文要用 Muse 的 token 读
	n := x.mv.read(solo)
	if _, err := c.threadBefore(t.Context(), &Job{Ch: solo, Root: "0900.000000", TS: "2000.000000"}, ""); err != nil || x.mv.read(solo) != n+1 {
		t.Fatal("没有用 Muse 应用读话题", err)
	}

	// Claude 应用被邀请进来后按普通频道处理，不等缓存过期
	x.cv.set(Room{ID: solo, Name: "solo", Private: true, Member: true})
	join := x.s.say(solo, claude, "已加入", "")
	join.Subtype = "channel_join"
	c.live(solo, join)
	m := x.s.say(solo, user, "<@"+claude+"> 现在呢", "")
	c.Muse.live(solo, m)
	eq(t, x.jobsOf(m.TS), []string{toClaude})
	x.none()
}

// idleMuse 判断和送达都做完；派给 Claude 的不管。
func (x *twoApps) idleMuse() {
	x.t.Helper()
	x.until("Muse 队列清空", func() bool {
		return x.c.DB.count(`SELECT COUNT(*) FROM jobs WHERE dst='muse' AND state IN ('queued','sending')`)+x.c.DB.count(`SELECT COUNT(*) FROM inbox WHERE state='judge'`) == 0
	})
}

// none 确认网关没有以 Muse 的身份说过话。
func (x *twoApps) none() {
	x.t.Helper()
	x.s.mu.Lock()
	defer x.s.mu.Unlock()
	for _, m := range x.s.msgs {
		if m.User == me {
			x.t.Fatalf("网关替 Muse 发了言: %q", m.Text)
		}
	}
}

func Test查不到Claude在不在频道时先不处理(t *testing.T) {
	t.Parallel()
	x := setupTwo(t)
	x.verified()
	x.cv.down = true
	m := x.s.say(solo, user, at+"在吗", "")
	if x.c.Muse.accept(solo, m) == nil || x.c.DB.count(`SELECT COUNT(*) FROM inbox`) != 0 {
		t.Fatal("查不到时应当稍后重试")
	}
	x.cv.mu.Lock()
	x.cv.down = false
	x.cv.mu.Unlock()
	if err := x.c.Muse.accept(solo, m); err != nil {
		t.Fatal(err)
	}
	eq(t, x.jobsOf(m.TS), []string{toMuse})
}

// 不能并行：要截下日志。
func Test两边私聊互不串线(t *testing.T) {
	x := setupTwo(t)
	var logs strings.Builder
	var mu sync.Mutex
	old := log.Writer()
	log.SetOutput(writerFunc(func(b []byte) (int, error) { mu.Lock(); defer mu.Unlock(); return logs.Write(b) }))
	defer log.SetOutput(old)
	c := x.c
	x.verified()
	const secret, other = "只给缪斯的悄悄话", "只给克劳德的悄悄话"
	a := x.s.say(museDM, user, secret+" <@"+claude+"> 停", "")
	b := x.s.say(museDM, user, secret+"二", a.TS)
	d := x.s.say(claudeDM, user, other+" "+at, "")
	for range 2 {
		c.Muse.live(museDM, a)
		c.Muse.live(museDM, b)
		c.live(claudeDM, d)
		c.live(museDM, a) // 应用多订阅了事件，把对方的私聊也推了过来
		c.Muse.live(claudeDM, d)
	}
	for _, m := range []Msg{x.s.say(museDM, me, "Muse 自己的回答", ""), x.s.say(museDM, human, "别人", ""), x.s.say(museDM, gpt, "机器人", "")} {
		c.Muse.live(museDM, m)
	}
	eq(t, x.jobsOf(a.TS), []string{toMuse})
	eq(t, x.jobsOf(b.TS), []string{toMuse})
	eq(t, x.jobsOf(d.TS), []string{toClaude})
	is(t, c.DB.count(`SELECT COUNT(*) FROM inbox`), 3)
	is(t, c.DB.count(`SELECT COUNT(*) FROM heard`), 0)
	x.idleMuse()
	is(t, len(x.jcalls), 0) // 不经过判断
	link := func(ts string) string {
		return "https://t.slack.com/archives/" + museDM + "/p" + strings.ReplaceAll(ts, ".", "")
	}
	is(t, x.m.sent[0].text, "[任务 #1] Slack 有新消息需要你处理\n频道："+museDM+"\n话题 thread_ts："+a.TS+"，消息 ts："+a.TS+"\n链接："+link(a.TS)+"\n发送者：Alice\n内容："+secret+" @Claude 停")
	is(t, x.m.sent[1].text, "[任务 #2] Slack 有新消息需要你处理\n频道："+museDM+"\n话题 thread_ts："+a.TS+"，消息 ts："+b.TS+"\n链接："+link(b.TS)+"?thread_ts="+a.TS+"&cid="+museDM+"\n发送者：Alice\n内容："+secret+"二")
	is(t, len(x.m.sent), 2)

	// 频道里的判断和 Claude 的上下文里都看不到
	m := x.s.say(ch, user, "请Muse看看", "")
	c.live(ch, m)
	j, _ := c.DB.toJudge()
	in, err := c.judgeInput(t.Context(), j)
	if err != nil || strings.Contains(in, secret) {
		t.Fatalf("Muse 私聊进了判断材料 %v: %s", err, in)
	}
	m = x.s.say(ch, gpt, "<@"+claude+"> 看看", "")
	c.live(ch, m)
	j, _ = c.DB.job(`dst='claude' AND ts=?`, m.TS)
	if text, err := c.Claude.compose(t.Context(), j); err != nil || strings.Contains(text, secret) {
		t.Fatalf("Muse 私聊进了 Claude 的上下文 %v: %s", err, text)
	}

	// 送不到时在默认频道提示，不带内容，也不去私聊里说
	x.idleMuse()
	x.m.mu.Lock()
	x.m.fail = 8
	x.m.mu.Unlock()
	lost := x.s.say(museDM, user, secret+"三", "")
	c.Muse.live(museDM, lost)
	x.until("放弃", func() bool {
		return c.DB.count(`SELECT COUNT(*) FROM jobs WHERE ts=? AND state='failed'`, lost.TS) == 1
	})
	n := x.s.notices("")
	if len(n) != 1 || !strings.Contains(n[0], "Muse 私聊") || !strings.Contains(n[0], lost.TS) || strings.Contains(n[0], "悄悄话") || strings.Contains(n[0], "http") {
		t.Fatalf("提示不对: %q", n)
	}
	mu.Lock()
	defer mu.Unlock()
	if strings.Contains(logs.String(), "悄悄话") {
		t.Fatal("日志里有私聊内容")
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(b []byte) (int, error) { return f(b) }

func TestMuse连接上的命令和按钮只确认不转发(t *testing.T) {
	t.Parallel()
	x := setupTwo(t)
	var hit atomic.Int32
	x.cs.OnOther = func([]byte) { hit.Add(1) }
	defer x.run()()
	send := func(h *wsHub) {
		n := ackCount(h)
		for _, kind := range []string{"slash_commands", "interactive"} {
			h.mu.Lock()
			_ = h.conn.Write(context.Background(), 1, fmt.Appendf(nil, `{"type":%q,"envelope_id":"E-%s","payload":{"channel_id":%q}}`, kind, kind, ch))
			h.mu.Unlock()
		}
		waitFor(t, "确认", func() bool { return ackCount(h) == n+2 })
	}
	send(x.mh)
	is(t, hit.Load(), int32(0))
	send(x.ch)
	is(t, hit.Load(), int32(2))
}

func Test没填或填错Muse的token时只有Claude应用(t *testing.T) {
	t.Parallel()
	x := setupTwo(t)
	conns := func() int { x.mh.mu.Lock(); defer x.mh.mu.Unlock(); return x.mh.conns }
	alone := func(want string) { // 网关照常，第二条连接没有建立
		t.Helper()
		if want == "" {
			if h := x.c.health(); x.c.Muse != nil || h["muse_slack"] != nil || h["slack_apps"] != nil {
				t.Fatalf("没填 token 时健康状态应当不变: %v", h)
			}
		} else {
			x.c.Muse.run(t.Context())
			if s := fmt.Sprint(x.c.health()["muse_slack"]); !strings.Contains(s, "没有启用") || !strings.Contains(s, want) {
				t.Fatalf("原因不对: %q", s)
			}
		}
		is(t, conns(), 0)
		m := x.s.say(ch, user, at+"照常", "")
		x.c.live(ch, m)
		is(t, x.c.DB.count(`SELECT COUNT(*) FROM inbox WHERE ts=?`, m.TS), 1)
		m = x.s.say(claudeDM, user, "私聊照常", "")
		x.c.live(claudeDM, m)
		eq(t, x.jobsOf(m.TS), []string{toClaude})
	}
	x.boot(func(c *Config) { c.MuseSlackToken, c.MuseAppToken = "", "" })
	alone("")
	x.boot(func(c *Config) { c.MuseAppToken = "" })
	alone("都要写明")
	x.boot(func(c *Config) { c.MuseAppToken = c.AppToken })
	alone("相同")
	x.boot(nil)
	x.mv.id = claude // bot token 填成了 Claude 应用的
	alone("对不上")
}

func TestMuse离线不影响健康判断(t *testing.T) {
	t.Parallel()
	x := setupTwo(t)
	x.c.SlackUp = func() bool { return true }
	before := x.c.health()
	x.c.Muse = nil
	after := x.c.health()
	is(t, fmt.Sprint(before["slack_apps"]), "map[claude:true muse:false]")
	is(t, before["ok"], after["ok"])
	is(t, before["slack"], true)
}

// 用真正的启动过程走一遍：Claude 应用不填 app_token 走轮询，只连假 Slack。
func Test启动时接上Muse应用(t *testing.T) {
	x := setupTwo(t)
	dir := t.TempDir()
	t.Setenv("HTTPS_PROXY", "")
	both := http.NewServeMux()
	both.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Authorization") {
		case "Bearer muse-app":
			x.mh.ServeHTTP(w, r)
		case "Bearer muse":
			x.mv.ServeHTTP(w, r)
		default:
			x.cv.ServeHTTP(w, r)
		}
	})
	api := httptest.NewServer(both)
	defer api.Close()
	ln := httptest.NewServer(nil) // 借一个空闲端口
	addr := ln.Listener.Addr().String()
	ln.Close()
	db, err := openStore(filepath.Join(dir, "gateway.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.db.Close()
	_ = db.set("wa_paired", "1")
	start := func() (stop func()) {
		b, _ := json.Marshal(map[string]any{"slack_token": "x", "user_id": user, "user_name": "Alice", "muse_id": me, "default_channel": ch, "local_token": "l", "local_addr": addr,
			"slack_api": api.URL + "/", "cc_dir": dir, "poll_ms": 20, "muse_slack_token": "muse", "muse_app_token": "muse-app"})
		if err := os.WriteFile(filepath.Join(dir, "config.json"), b, 0o600); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		end := make(chan error, 1)
		go func() { end <- run(ctx, dir) }()
		return func() {
			cancel()
			if err := <-end; err != nil {
				t.Error(err)
			}
			time.Sleep(50 * time.Millisecond) // 等其他循环退出
		}
	}
	health := func() (h map[string]any) {
		r, err := http.Get("http://" + addr + "/health")
		if err != nil {
			return nil
		}
		defer r.Body.Close()
		_ = json.NewDecoder(r.Body).Decode(&h)
		return
	}
	defer start()()
	waitFor(t, "Muse 应用在线", func() bool { return fmt.Sprint(health()["slack_apps"]) == "map[claude:true muse:true]" })
	m := x.s.say(museDM, user, "在吗", "")
	x.mh.push(museDM, m)
	waitFor(t, "私聊派给 Muse", func() bool { return db.count(`SELECT COUNT(*) FROM jobs WHERE dst='muse' AND ts=?`, m.TS) == 1 })
}
