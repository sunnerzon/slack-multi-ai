package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"time"
)

// MuseApp 是 Muse 应用的那条连接。它收到的频道消息和 Claude 应用的进同一个入口，同一条只算一次；
// 用户在 Muse 私聊里的话由程序直接送给 Muse，不判断、不写入 heard。
// 它的 token 只用来收消息和读历史，网关从不用它发言。
type MuseApp struct {
	c      *Core
	Slack  *Slack // Token 为 Muse 应用的 xoxb-
	sock   *Socket
	Wake   chan struct{}
	relist atomic.Bool  // 重连后先重新列一遍频道，断线时新开的私聊和频道才补得到
	ready  atomic.Bool  // 已核对过 token 是 Muse 的
	note   atomic.Value // 没启用的原因或最近的问题，空表示正常
	since  string       // 从什么时候开始接收，更早的不补
	scopes string
}

const (
	museSince = "muse_app_since"
	dmOwner   = "dm_app:" // 私聊频道 → 属于哪个应用
)

// newMuseApp 没填 token 时返回 nil，一切和只有 Claude 应用时一样。填了但不能用时只停用这条连接，原因写在健康状态里。
func newMuseApp(c *Core, bot, app *Slack, dial *http.Client) *MuseApp {
	cfg := c.Cfg
	if cfg.MuseSlackToken == "" && cfg.MuseAppToken == "" {
		return nil
	}
	a := &MuseApp{c: c, Slack: bot, Wake: make(chan struct{}, 1)}
	a.note.Store("正在核对 token")
	switch {
	case cfg.MuseSlackToken == "" || cfg.MuseAppToken == "":
		a.note.Store("没有启用：muse_slack_token 和 muse_app_token 都要写明")
	case cfg.MuseAppToken == cfg.AppToken:
		a.note.Store("没有启用：muse_app_token 和 app_token 相同，要用 Muse 应用自己的")
	default:
		a.sock = newSocket(app, dial)
		a.sock.Name = "Muse 应用的 "
		a.sock.OnMsg = a.live // 不设 OnOther：斜杠命令、按钮只确认，不转给 cc-connect
		a.sock.OnUp = func() { a.relist.Store(true); wake(a.Wake) }
	}
	return a
}

// report 只在情况有变化时写日志。
func (a *MuseApp) report(s string) {
	if a.note.Swap(s) != s && s != "" {
		log.Printf("Muse 应用的连接：%s", s)
	}
}

func (a *MuseApp) run(ctx context.Context) {
	if a.sock == nil {
		log.Printf("Muse 应用的连接%s", a.note.Load())
		return
	}
	for !a.ready.Load() {
		err := a.verify(ctx)
		if ctx.Err() != nil {
			return
		} else if err == nil {
			break
		}
		if _, bad := errors.AsType[SlackError](err); bad || errors.Is(err, errNotMuse) {
			a.report("没有启用：" + err.Error())
			return
		}
		a.report("暂时连不上 Slack，会自动重试")
		sleep(ctx, 5*a.c.Tick)
	}
	go a.sock.run(ctx)
	a.runPoller(ctx)
}

var errNotMuse = errors.New("muse_slack_token 不是 Muse 应用的，成员 ID 或工作区对不上")

// verify 确认 token 属于 Muse 应用：填错成别的应用时，私聊会送错人。
func (a *MuseApp) verify(ctx context.Context) error {
	d, err := a.Slack.call(ctx, "auth.test", url.Values{})
	if err != nil {
		return err
	}
	if d.UserID != a.c.Me || d.TeamID != a.c.TeamID {
		return errNotMuse
	}
	if a.since = a.c.DB.get(museSince); a.since == "" { // 首次启用，或关掉后重新启用：从现在开始，不翻旧消息
		a.since = slackTS(now())
		if err = a.c.DB.set(museSince, a.since); err != nil {
			return err
		}
	}
	a.scopes = d.Scopes
	a.report("")
	a.ready.Store(true)
	return nil
}

// ---------- 收消息 ----------

func (a *MuseApp) live(ch string, m Msg) { a.c.persist(func() error { return a.accept(ch, m) }) }

func (a *MuseApp) accept(ch string, m Msg) error {
	if strings.HasPrefix(ch, "D") {
		return a.dm(ch, m)
	}
	in, err := a.c.claudeIn(ch)
	if err != nil {
		return err
	}
	return a.c.take(ch, m, !in)
}

// dm 登记用户在 Muse 私聊里的话，直接派给 Muse。
func (a *MuseApp) dm(ch string, m Msg) error {
	c := a.c
	if m.User != c.Cfg.UserID || m.BotID != "" || m.TS <= max(c.Cfg.Start, a.since) || !fresh(m) || strings.TrimSpace(m.Text) == "" && len(m.Files) == 0 {
		return nil
	}
	if own, err := c.ownsDM(ch, toMuse); err != nil || !own {
		return err
	}
	var to []string
	if c.MuseOn() {
		to = []string{toMuse}
	}
	added, err := c.DB.receive(Job{Ch: ch, Root: m.ThreadTS, TS: m.TS, UID: m.User, Who: c.name(m), Text: m.Text, Raw: string(m.Raw)}, to, "")
	if added {
		log.Printf("听到 Muse 私聊 %s/%s 直接派给=%v", ch, m.TS, to)
	}
	return err
}

// ownsDM 防止应用多订阅了“代表用户”的事件时，把另一个应用的私聊也收进来：私聊归最先收到或列出它的应用。
func (c *Core) ownsDM(ch, app string) (bool, error) {
	if c.Muse == nil {
		return true, nil
	}
	if _, err := c.DB.db.Exec(`INSERT OR IGNORE INTO kv VALUES(?,?)`, dmOwner+ch, app); err != nil {
		return false, err
	}
	return c.DB.get(dmOwner+ch) == app, nil
}

// claudeIn 判断 Claude 应用在不在频道里。不在的频道它发不了言，消息不派给它，历史也要用 Muse 的 token 读。
// 出错时由调用方稍后重试，不能猜。
func (c *Core) claudeIn(ch string) (bool, error) {
	c.mu.Lock()
	in, t := c.member[ch], c.absent[ch]
	c.mu.Unlock()
	if in || time.Since(t) < 5*time.Minute { // 被邀请时 Claude 应用会先收到入群消息，不用等这里过期
		return in, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second) // 正在收消息的连接上，不能久等
	defer cancel()
	d, err := c.Slack.call(ctx, "conversations.info", url.Values{"channel": {ch}})
	e, refused := errors.AsType[SlackError](err)
	switch {
	case err != nil && !refused:
		return false, err
	case refused: // 缺权限等查不出来的，按在里面算，和只有一个应用时一样
		in = e != "channel_not_found"
	default:
		var r Room
		if err = json.Unmarshal(d.Channel, &r); err != nil {
			return false, err
		}
		in = r.Member
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if in {
		c.member[ch] = true
	} else if !c.member[ch] {
		c.absent[ch] = time.Now()
	}
	return in || c.member[ch], nil
}

// joined 记下 Claude 应用在这个频道里：它收到或读到了里面的消息。
func (c *Core) joined(ch string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.member[ch] = true
	delete(c.absent, ch)
}

// reader 返回能读这个频道的应用。
func (c *Core) reader(ch string) (*Slack, error) {
	if c.Muse == nil || !c.Muse.ready.Load() {
		return c.Slack, nil
	}
	if strings.HasPrefix(ch, "D") {
		if c.DB.get(dmOwner+ch) == toMuse {
			return c.Muse.Slack, nil
		}
		return c.Slack, nil
	}
	if in, err := c.claudeIn(ch); err != nil || in {
		return c.Slack, err
	}
	return c.Muse.Slack, nil
}

// noticeFor 在消息所在的话题里发提示；Claude 应用进不去的地方（Muse 私聊、只有 Muse 应用的频道）改在默认频道说。
// 只写位置，不带内容，也不写链接，免得展开出原文。
func (c *Core) noticeFor(ctx context.Context, j *Job, text string) error {
	sl, err := c.reader(j.Ch)
	if err != nil {
		return err
	}
	if sl == c.Slack {
		return c.notice(ctx, j.Ch, j.Root, text)
	}
	where := "频道 " + j.Ch
	if strings.HasPrefix(j.Ch, "D") {
		where = "Muse 私聊"
	}
	return c.alert(ctx, where+"，消息 ts "+j.TS+"："+text)
}

// ---------- 补漏 ----------

// runPoller 用 Muse 的 token 核对它的私聊和只有它在的频道；两个应用都在的频道由 Claude 应用核对，不重复读。
func (a *MuseApp) runPoller(ctx context.Context) {
	var chans []string
	var listed, swept time.Time
	for ctx.Err() == nil {
		if a.relist.Swap(false) || time.Since(listed) > 5*time.Minute {
			got, err := a.list(ctx)
			if err == nil {
				chans, listed = got, time.Now()
				a.report("")
			} else if ctx.Err() == nil {
				a.report("频道列表读不到，暂时不能补漏: " + err.Error())
			}
		}
		sweep := time.Since(swept) > time.Minute
		for _, ch := range chans {
			if err := a.poll(ctx, ch, sweep); err != nil && ctx.Err() == nil {
				log.Printf("用 Muse 应用核对 %s: %v", ch, err)
			}
		}
		if sweep {
			swept = time.Now()
		}
		a.c.rest(ctx, a.Wake, a.sock.online)
	}
}

// list 列出 Muse 应用所在的频道，以及它和用户本人的私聊。
func (a *MuseApp) list(ctx context.Context) (chans []string, err error) {
	types := kinds(a.scopes)
	if !hasScope(a.scopes, "channels:read") || !hasScope(a.scopes, "channels:history") {
		types = slices.DeleteFunc(types, func(s string) bool { return s == "public_channel" })
	}
	if len(types) == 0 {
		return nil, errors.New("应用缺少读频道和私聊的权限")
	}
	c, q := a.c, url.Values{"types": {strings.Join(types, ",")}, "exclude_archived": {"true"}, "limit": {"200"}}
	for {
		d, err := a.Slack.call(ctx, "conversations.list", q)
		if err != nil {
			return nil, err
		}
		for _, x := range d.Channels {
			im := strings.HasPrefix(x.ID, "D")
			if im && x.User != c.Cfg.UserID || !im && !x.Member {
				continue
			}
			if im {
				if err = c.DB.set(dmOwner+x.ID, toMuse); err != nil {
					return nil, err
				}
			} else {
				c.mu.Lock()
				c.Rooms[x.ID] = x.Name
				c.mu.Unlock()
			}
			chans = append(chans, x.ID)
		}
		if d.Meta.Next == "" {
			return chans, nil
		}
		q.Set("cursor", d.Meta.Next)
	}
}

func (a *MuseApp) poll(ctx context.Context, ch string, sweep bool) error {
	c := a.c
	if strings.HasPrefix(ch, "D") { // 启用之后的都要补，包括断线时才新开的私聊
		return c.pollWith(ctx, a.Slack, a.accept, ch, max(a.since, c.Cfg.Start), sweep)
	}
	if in, err := c.claudeIn(ch); err != nil || in {
		return err
	}
	c.mu.Lock()
	c.private[ch] = true // 公开频道也一样：第一次核对从当时开始，不补派更早的历史
	c.mu.Unlock()
	floor, err := c.floor(ch)
	if err != nil {
		return err
	}
	return c.pollWith(ctx, a.Slack, a.accept, ch, max(floor, a.since), sweep)
}

// health 是两条连接各自是否在线，只供查看，不影响健康判断。
func (a *MuseApp) health(h map[string]any) {
	note := fmt.Sprint(a.note.Load())
	if note == "" && !a.sock.online() {
		note = "离线，正在重连，期间改用轮询"
	}
	h["slack_apps"], h["muse_slack"] = map[string]any{"claude": h["slack"], "muse": a.sock.online()}, note
}
