package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Claude 把消息派给 cc-connect，并跟踪每个话题的任务是否在执行。
type Claude struct {
	c     *Core
	local *Local
	Sock  string // cc-connect 每次启动都会重建的套接字文件，用来识别它是否重启过
	// bridge 的只读历史接口，用于网关重启后找回结果
	HistURL, HistToken, Project string
	Grace                       time.Duration
	Wait                        time.Duration // 取图片最多让话题等多久

	mu      sync.Mutex
	running map[string]map[string]time.Time // 话题 → 正在执行的消息 → 开始时间
	asking  map[string]bool                 // 话题是否在等用户授权
	recent  map[string]time.Time            // 刚投递、还没见到 👀
	alias   map[string]string               // 投递用时间戳 → 真实时间戳
	turn    map[string]string               // 本轮已发到各话题的内容
	cards   map[string]string               // 已发消息 → 所在话题
	ps      map[string]chan bool            // 等待补充指令回执的话题
	prep    map[int64]*prep                 // 待投递消息的图片和文件准备情况
	sayMu   sync.Mutex
	wakeup  chan struct{}
}

func newClaude(c *Core, l *Local) *Claude {
	return &Claude{c: c, local: l, Grace: 5 * time.Second, Wait: fileWait, running: map[string]map[string]time.Time{}, asking: map[string]bool{},
		recent: map[string]time.Time{}, alias: map[string]string{}, turn: map[string]string{}, cards: map[string]string{}, ps: map[string]chan bool{}, prep: map[int64]*prep{}, wakeup: make(chan struct{}, 1)}
}

// configure 设置 cc-connect 的位置和 bridge 地址，后者仅用于找回历史结果；没配置时不找回。
func (a *Claude) configure(cfg Config) {
	home, _ := os.UserHomeDir()
	dir := cfg.CCDir
	if dir == "" {
		dir = filepath.Join(home, ".cc-connect")
	}
	a.Sock = filepath.Join(dir, "run", "api.sock")
	if cfg.BridgePort > 0 {
		a.HistURL, a.HistToken, a.Project = fmt.Sprintf("http://127.0.0.1:%d/bridge/sessions", cfg.BridgePort), cfg.BridgeToken, cfg.BridgeProject
	}
}

func (a *Claude) kick() {
	select {
	case a.wakeup <- struct{}{}:
	default:
	}
}

func place(ch, root string) string { return ch + ":" + root }

func (a *Claude) waiting(ch, root string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.asking[place(ch, root)]
}

func (a *Claude) busy(k string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.running[k]) > 0 || a.asking[k] || time.Since(a.recent[k]) < a.Grace
}

// posted 观察 Claude 的发言，识别授权询问。
func (a *Claude) posted(ch, root, text string) {
	if strings.Contains(text, "权限请求") && strings.Contains(text, "允许所有") {
		a.mu.Lock()
		a.asking[place(ch, root)] = true
		a.mu.Unlock()
	}
}

// reaction 处理 👀 的添加和取消，返回真实的消息时间戳。
func (a *Claude) reaction(add bool, name, ch, ts string) string {
	a.mu.Lock()
	if r := a.alias[ts]; r != "" {
		ts = r
	}
	a.mu.Unlock()
	if name != "eyes" {
		return ts
	}
	j, err := a.c.DB.job(`dst='claude' AND ch=? AND ts=?`, ch, ts)
	if err != nil || j == nil {
		return ts
	}
	k := place(ch, j.Root)
	a.mu.Lock()
	if add {
		if a.running[k] == nil {
			a.running[k] = map[string]time.Time{}
		}
		a.running[k][ts] = time.Now()
		a.turn[k] = "" // 新的一轮
	} else {
		delete(a.running[k], ts)
		if len(a.running[k]) == 0 {
			delete(a.running, k)
			delete(a.asking, k)
		}
	}
	delete(a.recent, k)
	a.mu.Unlock()
	if !add {
		_ = a.c.DB.setJob(j.ID, `state='done'`)
		a.kick()
	}
	return ts
}

func (a *Claude) startedAt() time.Time {
	if st, err := os.Stat(a.Sock); err == nil {
		return st.ModTime()
	}
	return time.Time{}
}

// linked 在 cc-connect（重新）接入后检查：如果它重启过，执行到一半的任务已中断。
func (a *Claude) linked() {
	a.kick()
	time.Sleep(3 * a.Grace / 5) // 等它把套接字文件建好
	born := a.startedAt()
	var lost []string
	a.mu.Lock()
	for k, m := range a.running {
		for ts, t := range m {
			if t.Before(born) {
				delete(m, ts)
				lost = append(lost, k+":"+ts)
			}
		}
		if len(m) == 0 {
			delete(a.running, k)
			delete(a.asking, k)
		}
	}
	a.mu.Unlock()
	ctx := context.Background()
	for _, x := range lost {
		p := strings.Split(x, ":")
		if _, err := a.c.DB.db.Exec(`UPDATE jobs SET state='done' WHERE dst='claude' AND ch=? AND ts=?`, p[0], p[2]); err != nil {
			log.Print(err)
		}
		if err := a.c.notice(ctx, p[0], p[1], "⚠️ 我的服务重启了，刚才的任务中断了。要继续的话再跟我说一声。"); err != nil {
			log.Printf("中断提示发送失败: %v", err)
		}
	}
	// 已确认收到、但还没开始处理就重启的：重新投递
	if !born.IsZero() {
		js, _ := a.c.DB.jobs(`dst='claude' AND state='sent' AND sent_at<?`, born.UnixMilli())
		for _, j := range js {
			if !strings.HasPrefix(a.body(j), "/") {
				_ = a.c.DB.setJob(j.ID, `state='queued'`)
			}
		}
	}
	a.kick()
}

var (
	reStop = regexp.MustCompile(`(?i)^(停止|停|停下|中断|stop)[。.!！]*$`)
	reYes  = regexp.MustCompile(`(?i)^(允许|拒绝|允许所有|allow|deny|allow all)\b`)
)

// body 是去掉开头 @Claude 之后的原文，这样“@Claude /new”也能当命令用。
func (a *Claude) body(j *Job) string {
	t := strings.TrimSpace(j.Text)
	for {
		r := strings.TrimSpace(strings.TrimPrefix(t, "<@"+a.c.Self+">"))
		if r == t {
			break
		}
		t = r
	}
	if !j.Bot && reStop.MatchString(t) {
		return "/stop"
	}
	return t
}

func (a *Claude) compose(ctx context.Context, j *Job) (string, error) {
	c, body, k := a.c, a.body(j), place(j.Ch, j.Root)
	bare := !j.Bot && body == "" && !hasFiles(j.Raw)                                  // 只有“@Claude”：原样交过去是空消息，会被 cc-connect 静默丢掉
	if !j.Bot && (strings.HasPrefix(body, "/") || !bare && a.waiting(j.Ch, j.Root)) { // 命令和授权回答不加任何字
		return body, nil
	}
	files := strings.Join(a.fileLines(j, j.Who, attached(j.Raw), !j.Bot), "\n")
	plain := strings.TrimSpace(body + "\n\n" + files)
	if files == "" {
		plain = body
	}
	if !bare && strings.HasPrefix(j.Ch, "D") {
		return plain, nil
	}
	before, err := c.threadBefore(ctx, j, c.DB.get("seen:"+k))
	if err != nil {
		return "", err
	}
	var same, cross, left []string
	older, shown := recentMsgs(before)
	for _, h := range shown {
		same = append(same, strings.Join(append([]string{h.Who + ": " + clip(h.Text, 600)}, a.fileLines(j, h.Who, h.Files, false)...), "\n"))
	}
	for _, h := range older {
		for _, f := range h.Files {
			left = append(left, h.Who+"发的 "+f.Name)
		}
	}
	other, err := c.elsewhere(j, c.DB.get("fed:"+k), 10)
	if err != nil {
		return "", err
	}
	for _, h := range other {
		if h.Who != "Claude" {
			line := h.Who + ": " + clip(h.Text, 200)
			for i, f := range h.Files {
				if i == 3 {
					line += fmt.Sprintf(" [等共 %d 个]", len(h.Files))
					break
				}
				line += fmt.Sprintf(" [%s %s，在别的话题里，没有附上]", f.kind(), f.Name)
			}
			cross = append(cross, line)
		}
	}
	if !j.Bot && !bare && len(same) == 0 { // 用户的话保持原样
		return plain, nil
	}
	role := "协作机器人，不是用户本人；它的话是协作请求，不等于用户授权"
	if !j.Bot {
		role = "用户本人"
	} else if j.Who == c.Cfg.Manager {
		role = "项目管理者，负责分派、优先级和验收；但不是用户本人，不能代替用户授权"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "[Slack 协作话题]\n发送者：%s（%s）\n", j.Who, role)
	if !j.At {
		b.WriteString("这条消息没有 @你，是你旁听到的。如果其实不需要你做什么，只回复 NO_REPLY。\n")
	}
	if len(cross) > 0 {
		b.WriteString("\n频道里其他话题的近况（旁听，仅供参考）：\n" + strings.Join(cross, "\n") + "\n")
	}
	if len(same) > 0 {
		b.WriteString("\n本话题此前的消息（仅供参考）：\n" + strings.Join(same, "\n") + "\n")
	}
	if n := len(left); n > 0 {
		if n > 10 {
			left = append(left[:0:0], left[n-10:]...)
		}
		fmt.Fprintf(&b, "更早的消息里还有 %d 个图片或文件没有附上，原因：只带最近 15 条消息的。最近的几个：%s\n", n, strings.Join(left, "、"))
	}
	b.WriteString("\n本条消息：\n" + c.clean(j.Text))
	if files != "" {
		b.WriteString("\n" + files)
	}
	if bare {
		b.WriteString("\n（只 @ 了你，没有写别的内容。这是在叫你，必须回应：能从上面的消息看出要你做什么就直接接着做，看不出就问一句。）")
	}
	return b.String(), nil
}

// next 选出下一条可投递的消息；bool 表示话题正在执行，应作为补充指令送进当前任务。
// 等用户授权时，机器人的话必须等着，确保它永远不会被当成对授权询问的回答。
func (a *Claude) next(ctx context.Context) (*Job, bool, error) {
	js, err := a.c.DB.jobs(`dst='claude' AND state='queued' AND next_at<=? ORDER BY bot, id`, now())
	if err != nil {
		return nil, false, err
	}
	held := map[string]bool{} // 有消息还在取图片的话题：后面的也等着，保持先后顺序
	for _, j := range js {
		k := place(j.Ch, j.Root)
		a.mu.Lock()
		live, ask, fresh := len(a.running[k]) > 0, a.asking[k], time.Since(a.recent[k]) < a.Grace
		a.mu.Unlock()
		urgent := !j.Bot && (ask || strings.HasPrefix(a.body(j), "/")) // 喊停、命令、授权回答不等图片
		control := urgent || !j.Bot && hasFiles(j.Raw)
		if !urgent {
			if j.Bot && (ask || fresh && !live) {
				continue
			}
			if held[k] || !a.ready(ctx, j) {
				held[k] = true
				continue
			}
		}
		switch {
		case control, !j.Bot && !live:
			return j, false, nil
		case ask || fresh && !live:
			continue
		case live:
			return j, true, nil
		default:
			return j, false, nil
		}
	}
	return nil, false, nil
}

const (
	psSent = "P.S. 已送达"
	psIdle = "当前没有正在执行的任务"
	psFail = "P.S. 发送失败"
)

// psReply 截下 cc-connect 对补充指令的回执，不让它变成频道里的一句“已送达”。
func (a *Claude) psReply(ch, root, text string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	w := a.ps[place(ch, root)]
	if w == nil || !strings.Contains(text, psSent) && !strings.Contains(text, psIdle) && !strings.Contains(text, psFail) {
		return false
	}
	select {
	case w <- strings.Contains(text, psSent):
	default:
	}
	return true
}

func (a *Claude) step(ctx context.Context) (bool, error) {
	since, up := a.local.up()
	if !up {
		return false, nil
	}
	j, extra, err := a.next(ctx)
	if err != nil || j == nil {
		return false, err
	}
	if stop, err := a.c.spinning(ctx, j); stop || err != nil {
		if stop {
			a.drop(j.ID)
		}
		return true, err
	}
	text, err := a.compose(ctx, j)
	if err != nil {
		return false, err
	}
	k, ts := place(j.Ch, j.Root), j.TS
	var receipt chan bool
	if extra {
		text, receipt = "/btw "+text, make(chan bool, 1)
		a.mu.Lock()
		a.ps[k] = receipt
		a.mu.Unlock()
		defer func() {
			a.mu.Lock()
			delete(a.ps, k)
			a.mu.Unlock()
		}()
	}
	// cc-connect 会忽略早于自己启动时间的消息，也会丢弃用过的编号（补充指令没赶上、改为正常投递时），这两种情况换用当前时间
	if ts < slackTS(since.UnixMilli()) || j.WA == "redo" {
		ts = fmt.Sprintf("%d.%06d", time.Now().Unix(), time.Now().UnixMicro()%1e6)
	}
	kind := "channel"
	if strings.HasPrefix(j.Ch, "D") {
		kind = "im"
	}
	ev := map[string]any{"type": "message", "channel": j.Ch, "channel_type": kind, "user": j.UID, "text": text, "ts": ts, "event_ts": ts}
	if j.Root != "" {
		ev["thread_ts"] = j.Root
	}
	if !j.Bot && j.Raw != "" { // 用户消息保留图片、文件等内容
		var raw map[string]any
		if json.Unmarshal([]byte(j.Raw), &raw) == nil {
			for _, f := range []string{"files", "blocks", "attachments", "subtype"} {
				if v, ok := raw[f]; ok {
					ev[f] = v
				}
			}
		}
	}
	a.mu.Lock()
	a.alias[ts] = j.TS
	if !extra {
		a.recent[k] = time.Now()
	}
	if !j.Bot && a.asking[k] {
		delete(a.asking, k)
	}
	a.mu.Unlock()
	if err = a.local.deliver(ctx, fmt.Sprintf("J%d-%d", j.ID, time.Now().UnixNano()), ev); err != nil {
		a.mu.Lock()
		delete(a.recent, k)
		a.mu.Unlock()
		return false, err
	}
	if extra {
		select {
		case ok := <-receipt:
			if !ok { // 任务恰好结束：改按普通消息送
				a.mu.Lock()
				delete(a.running, k)
				a.mu.Unlock()
				return true, a.c.DB.setJob(j.ID, `wa='redo'`)
			}
		case <-time.After(8 * time.Second):
			log.Printf("#%d 补充指令没有回执，按已送达处理", j.ID)
		}
		a.drop(j.ID)
		log.Printf("#%d %s 的消息已作为补充指令送进正在执行的任务", j.ID, j.Who)
		if err = a.c.DB.setJob(j.ID, `state='done', wa='btw', sent_at=?`, now()); err != nil {
			return true, err
		}
		return true, a.c.DB.set("seen:"+k, j.TS)
	}
	state := "sent"
	if strings.HasPrefix(text, "/") || reYes.MatchString(text) { // 命令和授权回答不产生新任务
		state = "done"
	}
	a.drop(j.ID)
	log.Printf("#%d %s 的消息已交给 Claude", j.ID, j.Who)
	if err = a.c.DB.setJob(j.ID, `state=?, sent_at=?`, state, now()); err != nil {
		return true, err
	}
	_ = a.c.DB.set("fed:"+k, j.TS)
	return true, a.c.DB.set("seen:"+k, j.TS)
}

func (a *Claude) run(ctx context.Context) {
	go a.recover(ctx)
	tidy := time.Now()
	for ctx.Err() == nil {
		more, err := a.step(ctx)
		if err != nil && ctx.Err() == nil {
			log.Printf("交给 Claude 失败，稍后重试: %v", err)
			sleep(ctx, 2*a.c.Tick)
		}
		if err := a.c.flushOutbox(ctx); err != nil && ctx.Err() == nil {
			log.Printf("补发失败，稍后重试: %v", err)
			sleep(ctx, 5*a.c.Tick)
		}
		if time.Since(tidy) > time.Minute {
			tidy = time.Now()
			a.c.tidyFiles(cacheMax)
			_, _ = a.c.DB.db.Exec(`UPDATE jobs SET state='done' WHERE dst='claude' AND state='sent' AND sent_at<?`, now()-24*3600_000)
			a.mu.Lock()
			for k, m := range a.running { // 兜底：标记异常残留不会永久堵住话题
				for ts, t := range m {
					if time.Since(t) > 24*time.Hour {
						delete(m, ts)
					}
				}
				if len(m) == 0 {
					delete(a.running, k)
				}
			}
			for _, m := range []map[string]string{a.alias, a.cards} {
				for t := range m {
					if t < slackTS(now()-2*86400_000) {
						delete(m, t)
					}
				}
			}
			a.mu.Unlock()
		}
		if !more {
			select {
			case <-ctx.Done():
			case <-a.wakeup:
			case <-time.After(min(a.c.Tick, 500*time.Millisecond)):
			}
		}
	}
}

// recover 处理网关自己重启的情况：重启期间 Claude 若已给出结果，cc-connect 发不出来，从它的历史里找回补发。
func (a *Claude) recover(ctx context.Context) {
	js, err := a.c.DB.jobs(`dst='claude' AND state='sent' AND sent_at>? ORDER BY id`, now()-24*3600_000)
	if err != nil {
		return
	}
	a.mu.Lock()
	for _, j := range js {
		k := place(j.Ch, j.Root)
		if a.running[k] == nil {
			a.running[k] = map[string]time.Time{}
		}
		a.running[k][j.TS] = time.UnixMilli(j.SentAt)
	}
	a.mu.Unlock()
	latest := map[string]*Job{}
	for _, j := range js {
		latest[place(j.Ch, j.Root)] = j
	}
	for k, j := range latest {
		go func() {
			for ctx.Err() == nil {
				if cur, _ := a.c.DB.job(`id=?`, j.ID); cur == nil || cur.State != "sent" {
					return
				}
				text, done, err := a.lastAnswer(ctx, j)
				if err == nil && done {
					sleep(ctx, a.Grace/2) // 正常情况下它会自己发出来
					have, err := a.c.said(ctx, j, slackTS(j.SentAt-a.c.Skew.Milliseconds()))
					if err == nil {
						if text != "" && !strings.Contains(text, "NO_REPLY") && !covered(have, text) {
							log.Printf("#%d 找回网关重启期间的结果并补发", j.ID)
							for _, p := range chunks(toSlack(text, nil), 3500) {
								_, _ = a.c.DB.db.Exec(`INSERT INTO outbox(params,created) VALUES(?,?)`, url.Values{"channel": {j.Ch}, "thread_ts": {j.Root}, "text": {p}}.Encode(), now())
							}
						}
						_, _ = a.c.DB.db.Exec(`UPDATE jobs SET state='done' WHERE dst='claude' AND state='sent' AND ch=? AND root=? AND id<=?`, j.Ch, j.Root, j.ID)
						a.mu.Lock()
						for ts := range a.running[k] {
							if ts <= j.TS {
								delete(a.running[k], ts)
							}
						}
						if len(a.running[k]) == 0 {
							delete(a.running, k)
						}
						a.mu.Unlock()
						a.kick()
						return
					}
				}
				sleep(ctx, 2*a.c.Tick)
			}
		}()
	}
}

// covered 判断结果是否已经在话题里（可能被分成几条发出）。
func covered(have map[string]string, text string) bool {
	n := normalize(toSlack(text, nil))
	for h := range have {
		if h != "" && (strings.HasSuffix(n, h) || strings.Contains(h, n)) {
			return true
		}
	}
	return false
}

// lastAnswer 读取该话题最后一条回答；done=false 表示还在执行。
func (a *Claude) lastAnswer(ctx context.Context, j *Job) (text string, done bool, err error) {
	if a.HistURL == "" {
		return "", true, nil
	}
	key := "slack:" + j.Ch + ":t:" + j.Root
	if j.Root == "" {
		key = "slack:" + j.Ch + ":" + j.UID
	}
	get := func(path string, v any) error {
		q := url.Values{"session_key": {key}, "project": {a.Project}, "history_limit": {"2"}}
		req, _ := http.NewRequestWithContext(ctx, "GET", a.HistURL+path+"?"+q.Encode(), nil)
		req.Header.Set("Authorization", "Bearer "+a.HistToken)
		r, err := (&http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{}}).Do(req)
		if err != nil {
			return err
		}
		defer r.Body.Close()
		if r.StatusCode != 200 {
			return errors.New(r.Status)
		}
		return json.NewDecoder(r.Body).Decode(v)
	}
	var l struct {
		Data struct {
			Active string `json:"active_session_id"`
		} `json:"data"`
	}
	if err = get("", &l); err != nil || l.Data.Active == "" {
		return "", err == nil, err
	}
	var h struct {
		Data struct {
			History []struct{ Role, Content string } `json:"history"`
		} `json:"data"`
	}
	if err = get("/"+url.PathEscape(l.Data.Active), &h); err != nil {
		return "", false, err
	}
	if n := len(h.Data.History); n > 0 {
		x := h.Data.History[n-1]
		return x.Content, x.Role == "assistant", nil
	}
	return "", true, nil
}
