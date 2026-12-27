package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"log"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// Transport 是到 Muse 的通道（正式环境为 WhatsApp，测试时为假实现）。
type Transport interface {
	Ready() bool
	NewID() string
	Send(ctx context.Context, id, text string) error
}

type Config struct {
	SlackToken     string            `json:"slack_token"`
	UserID         string            `json:"user_id"`
	UserName       string            `json:"user_name"`
	Manager        string            `json:"manager"`
	Names          map[string]string `json:"names"` // 成员 ID → 名称
	DefaultChannel string            `json:"default_channel"`
	Proxy          string            `json:"proxy"`
	AppToken       string            `json:"app_token"` // Claude 应用的 xapp-，用于 WebSocket
	MuseID         string            `json:"muse_id"`
	MuseSlackToken string            `json:"muse_slack_token"` // Muse 应用的 xoxb-，只用来收消息和读历史；和下一项都不填就只有 Claude 应用
	MuseAppToken   string            `json:"muse_app_token"`   // Muse 应用的 xapp-
	LocalAddr      string            `json:"local_addr"`       // 本机模拟 Slack 的监听地址，默认 127.0.0.1:17995；不要改成对外地址
	LocalToken     string            `json:"local_token"`      // cc-connect 连接本机 Slack 用的 xapp-
	SlackAPI       string            `json:"slack_api"`        // 仅测试用
	PollMS         int               `json:"poll_ms"`          // 仅测试用
	MaxRounds      int               `json:"max_rounds"`
	Start          string            `json:"start"`       // 只处理这个时间之后的消息
	ClaudeRole     string            `json:"claude_role"` // Claude 负责什么，写进判断用的提示词
	MuseRole       string            `json:"muse_role"`   // Muse 负责什么
	MuseTopics     []string          `json:"muse_topics"` // 明显归 Muse 的词，出现时不按“接着上一个人说”处理
	CCDir          string            `json:"cc_dir"`      // cc-connect 的 data_dir，默认 ~/.cc-connect
	BridgePort     int               `json:"bridge_port"` // 以下三项与 cc-connect 的 [bridge] 和项目名一致，用来在网关重启后找回结果
	BridgeToken    string            `json:"bridge_token"`
	BridgeProject  string            `json:"bridge_project"`
}

type Core struct {
	Cfg    Config
	DB     *Store
	Slack  *Slack
	WA     Transport
	Me     string // Muse 的成员 ID
	Self   string // Claude 应用的成员 ID，网关用它收发
	Team   string // 工作区网址
	TeamID string // 工作区编号
	Rooms  map[string]string
	Files  string // 图片和文件的缓存目录

	Gap, Tick, Skew             time.Duration
	PollOnline, PollOffline     time.Duration
	Wake                        chan struct{}
	MaxRounds, MaxRoundsManager int
	Judge                       Judge
	Claude                      *Claude
	Muse                        *MuseApp // Muse 应用的连接，没填 token 时为空
	MuseOn                      func() bool
	SlackUp                     func() bool
	MuseState                   func() string

	names    map[string]string
	private  map[string]bool      // 频道列表里标明是私有的频道
	member   map[string]bool      // Claude 应用在里面的频道
	absent   map[string]time.Time // 查到 Claude 应用不在里面的频道和时间
	gate     sync.Mutex           // 收件逐条处理：两个应用会同时送来同一条
	scopes   string
	mu       sync.Mutex
	lastSend time.Time
}

func newCore(cfg Config, db *Store, sl *Slack, wa Transport) *Core {
	c := &Core{Cfg: cfg, DB: db, Slack: sl, WA: wa,
		Gap: time.Second, Tick: time.Second, Skew: 5 * time.Second, PollOnline: 30 * time.Second, PollOffline: 4 * time.Second, Wake: make(chan struct{}, 1), Rooms: map[string]string{}, MaxRounds: 12, MaxRoundsManager: 30, Judge: claudeJudge, MuseOn: func() bool { return true }, names: map[string]string{}, private: map[string]bool{}, member: map[string]bool{}, absent: map[string]time.Time{}}
	for k, v := range cfg.Names {
		c.names[k] = v
	}
	c.names[cfg.UserID] = cfg.UserName
	return c
}

// commit 由构建时写入。
var commit = "dev"

// health 供巡检使用，只含状态，不含消息内容。
func (c *Core) health() map[string]any {
	h := map[string]any{"commit": commit, "slack": c.SlackUp == nil || c.SlackUp(), "cc": false, "whatsapp": ""}
	if c.Claude != nil {
		_, h["cc"] = c.Claude.local.up()
	}
	if c.MuseState != nil {
		h["whatsapp"] = c.MuseState()
	}
	if c.Muse != nil {
		c.Muse.health(h)
	}
	h["queued"] = c.DB.count(`SELECT COUNT(*) FROM jobs WHERE state IN ('queued','sending')`)
	h["outbox"] = c.DB.count(`SELECT COUNT(*) FROM outbox`)
	h["ok"] = h["slack"] == true && h["cc"] == true && h["whatsapp"] == ""
	return h
}

func (c *Core) can(scope string) bool { return hasScope(c.scopes, scope) }

func hasScope(scopes, scope string) bool {
	return strings.Contains(","+scopes+",", ","+scope+",")
}

func (c *Core) name(m Msg) string {
	id := m.sender()
	c.mu.Lock()
	defer c.mu.Unlock()
	if n := c.names[id]; n != "" {
		return n
	}
	for _, n := range []string{m.Profile.Name, m.Username} {
		if n != "" && m.BotID != "" {
			c.names[id] = strings.Join(strings.Fields(n), " ")
			return c.names[id]
		}
	}
	return "其他成员"
}

func (m Msg) sender() string {
	if m.User != "" {
		return m.User
	}
	return m.BotID
}

func (c *Core) clean(t string) string {
	return strings.TrimSpace(reMention.ReplaceAllStringFunc(t, func(s string) string {
		id := reMention.FindStringSubmatch(s)[1]
		c.mu.Lock()
		defer c.mu.Unlock()
		if n := c.names[id]; n != "" {
			return "@" + n
		}
		return "@" + id
	}))
}

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// ---------- Slack → 队列 ----------

// accept 是 Claude 应用收到或读到的消息。
func (c *Core) accept(ch string, m Msg) error {
	if !strings.HasPrefix(ch, "D") {
		c.joined(ch)
	} else if own, err := c.ownsDM(ch, toClaude); err != nil || !own { // Muse 的私聊不归这边
		return err
	}
	return c.take(ch, m, false)
}

// take 登记一条 Slack 消息并决定去向：点名的直接派发，其余交给 review 判断。museOnly 表示 Claude 应用不在这个频道里。
func (c *Core) take(ch string, m Msg, museOnly bool) error {
	c.gate.Lock()
	defer c.gate.Unlock()
	if m.TS <= c.Cfg.Start || !fresh(m) {
		return nil
	}
	uid, bot, dm := m.sender(), m.BotID != "", strings.HasPrefix(ch, "D")
	who := c.name(m)
	if c.own(ch, m) {
		return nil
	}
	bot = bot || uid == c.Me || uid == c.Self
	if !bot && uid != c.Cfg.UserID || dm && uid != c.Cfg.UserID {
		return nil // 其他真人不处理
	}
	root := m.ThreadTS
	if root == "" && !dm {
		root = m.TS
	}
	j := Job{Ch: ch, Root: root, TS: m.TS, UID: uid, Who: who, Bot: bot, Text: m.Text, Raw: string(m.Raw)}
	if strings.TrimSpace(j.Text) == "" && len(m.Files) == 0 {
		return nil
	}
	if !dm {
		if _, err := c.DB.db.Exec(`INSERT OR IGNORE INTO heard VALUES(?,?,?,?,?)`, ch, root, m.TS, who, clip(redact(c.clean(m.Text)), 1500)); err != nil {
			return err
		}
	}
	last := c.lastSpeaker(&j)
	direct, need := c.assign(ch, root, m.Text, uid, bot, dm, last != "", last)
	if museOnly { // Claude 在这里发不了言
		claude := func(s string) bool { return s == toClaude }
		direct, need = slices.DeleteFunc(direct, claude), slices.DeleteFunc(need, claude)
	}
	added, err := c.DB.receive(j, direct, strings.Join(need, ","))
	if added {
		log.Printf("听到 %s %s/%s 直接派给=%v 待判断=%v", who, ch, m.TS, direct, need)
		if c.Claude != nil {
			c.Claude.kick()
		}
	}
	return err
}

// fresh 判断是不是新发的话，编辑、入群等系统消息不算。
func fresh(m Msg) bool {
	return slices.Contains([]string{"", "bot_message", "file_share", "thread_broadcast"}, m.Subtype)
}

// assign 决定一条消息给谁。用户的话规则固定：
//   - @ 了谁就只给谁，不再猜测与别人是否有关；但 @Muse 不在句首时可能只是提到它
//     （如“@Gpt 你和 @Muse 谁更熟这块”），Muse 又不会自己静默，所以先看语境再决定；
//   - 没 @ 任何人、又明显在接某个助手的话（见 follows），就只给那个助手；
//   - 其余情况交给判断。
func (c *Core) assign(ch, root, text, uid string, bot, dm, follow bool, last string) (direct, need []string) {
	atClaude, atMuse, atAny := strings.Contains(text, "<@"+c.Self), strings.Contains(text, "<@"+c.Me), strings.Contains(text, "<@")
	claudeOn, museOn := c.Claude != nil && uid != c.Self, uid != c.Me && !dm && c.MuseOn() && (!bot || uid == c.Self || c.Cfg.Names[uid] != "") // 机器人里只认团队成员
	if bot {
		switch {
		case !claudeOn:
		case atClaude:
			direct = append(direct, toClaude)
		case !atAny || reGroup.MatchString(text) || c.DB.count(`SELECT COUNT(*) FROM jobs WHERE dst='claude' AND ch=? AND root=?`, ch, root) > 0:
			need = append(need, toClaude)
		}
		switch { // 助手之间要互通，但必须 @Muse：直接对它说的送达，句中 @ 的看语境；汇报里只写到它的名字不算
		case !museOn:
		case c.calls(text, c.Me):
			direct = append(direct, toMuse)
		case atMuse:
			need = append(need, toMuse)
		}
		return
	}
	if claudeOn && (dm || c.Claude.waiting(ch, root) && !atAny || c.Claude.busy(place(ch, root)) && reStop.MatchString(strings.TrimSpace(text))) {
		return []string{toClaude}, nil // 私聊、回答授权询问、喊停
	}
	everyone := reEveryone.MatchString(text)
	follow = follow && !everyone && c.follows(ch, root, text, last)
	pick := func(on, at bool, name, dst string) {
		switch {
		case !on:
		case dst == toMuse && at && !c.calls(text, c.Me):
			need = append(need, dst)
		case at, follow && last == name:
			direct = append(direct, dst)
		case atAny: // 点了别人的名；只有顺带提到 Claude 或面向全体时才需要判断
			if dst == toClaude && !atMuse && reGroup.MatchString(text) || everyone {
				need = append(need, dst)
			}
		case follow: // 在接另一个助手的话
		case dst == toClaude && everyone && c.spoke(ch, root, "Claude"):
			direct = append(direct, dst)
		default:
			need = append(need, dst)
		}
	}
	pick(claudeOn, atClaude, "Claude", toClaude)
	pick(museOn, atMuse, "Muse", toMuse)
	return
}

// follows 判断用户没点名的话是不是明显在接 last 的话，是就不用再判断一次。
// 提到了哪个助手、说到 muse_topics 里的词、另起一件事的都不算。剩下的里，简短答复和“那……”“为什么……”这类接话算；
// 话题里只有 Claude 和用户时也都算，因为看不出来的本来就归 Claude。Muse 收错了不会转交，所以对它更严。
func (c *Core) follows(ch, root, text, last string) bool {
	text = strings.TrimSpace(text)
	about := func(w string) bool { return w != "" && strings.Contains(text, w) }
	if last != "Claude" && last != "Muse" || reShift.MatchString(text) || slices.ContainsFunc(c.Cfg.MuseTopics, about) {
		return false
	}
	return reAnswer.MatchString(text) || reCarry.MatchString(text) && len([]rune(text)) <= 20 ||
		last == "Claude" && c.DB.count(`SELECT COUNT(*) FROM heard WHERE ch=? AND root=? AND who NOT IN ('Claude',?)`, ch, root, c.Cfg.UserName) == 0
}

var (
	reShift  = regexp.MustCompile(`(?i)claude|muse|gpt|^(另外|还有|对了|顺便|换个|再有)`)
	reAnswer = regexp.MustCompile(`(?i)^(可以|同意|批准|拒绝|好|好的|好了|行|对|是|是的|嗯|不|不用|不行|不对|停|停止|取消|继续|开始|重试|算了|没有|没看懂|没有看懂|ok|yes|no|\d{1,3})[\s。.!！~，,?？]*$`)
	reCarry  = regexp.MustCompile(`^(那(?:[^边个]|$)|这样|它|再快|再慢|再来|再试|再改|继续|不是|不对|为什么|为啥|怎么会|怎么还|什么叫|什么意思)`)
)

// calls 判断消息是否以 @某人 开头、在直接对他说话；“@某人 的消息……”是在说他，不算。
func (c *Core) calls(text, id string) bool {
	m := reLead.FindStringSubmatch(text)
	return m != nil && m[1] == id && !strings.HasPrefix(m[2], "的")
}

var reLead = regexp.MustCompile(`(?s)^\s*<@([A-Z0-9]+)(?:\|[^>]*)?>\s*(.*)`)

var reEveryone = regexp.MustCompile(`(?i)大家|各位|你们|你俩|所有人|全体|三方|各自|每个人|everyone`)

func (c *Core) spoke(ch, root, who string) bool {
	return c.DB.count(`SELECT COUNT(*) FROM heard WHERE ch=? AND root=? AND who=?`, ch, root, who) > 0
}

// reGroup 机器人的消息已明确 @ 别人时，只有提到 Claude 或面向全体才需要判断。
var reGroup = regexp.MustCompile(`(?i)claude|\bcc\b|大家|各位|你们|所有人|全体|三方|各自|每个人|everyone|\ball\b`)

// floor 是核对的起点，更早的消息不补。
// 普通私有频道和私聊第一次核对时从当时开始：网关以前没有权限读它，旧消息不该现在才派出去；
// 但靠实时推送处理过消息的，从最后处理的那条接着补，免得漏掉重启期间的。
func (c *Core) floor(ch string) (string, error) {
	since := c.DB.get("since:" + ch)
	c.mu.Lock()
	private := c.private[ch]
	c.mu.Unlock()
	if private && since == "" {
		var known int
		var last string
		if err := c.DB.db.QueryRow(`SELECT (SELECT COUNT(*) FROM kv WHERE k='cursor:'||?1), COALESCE((SELECT MAX(ts) FROM inbox WHERE ch=?1),'')`, ch).Scan(&known, &last); err != nil {
			return "", err
		}
		if known == 0 {
			if since = last; since == "" {
				since = slackTS(now())
			}
			if err := c.DB.set("since:"+ch, since); err != nil {
				return "", err
			}
		}
	}
	return max(since, c.Cfg.Start), nil
}

// pollChannel 拉取新消息；任何一步出错都不推进游标，下次重来（入队是幂等的）。
func (c *Core) pollChannel(ctx context.Context, ch string, sweep bool) error {
	floor, err := c.floor(ch)
	if err != nil {
		return err
	}
	return c.pollWith(ctx, c.Slack, c.accept, ch, floor, sweep)
}

// pollWith 用指定应用的 token 读历史，读到的交给它的 accept。
func (c *Core) pollWith(ctx context.Context, sl *Slack, accept func(string, Msg) error, ch, floor string, sweep bool) error {
	cursor := max(c.DB.get("cursor:"+ch), floor)
	var top []Msg
	err := sl.pages(ctx, "conversations.history", url.Values{"channel": {ch}, "limit": {"50"}}, func(ms []Msg) bool {
		top = append(top, ms...)
		return len(ms) > 0 && ms[len(ms)-1].TS > cursor // 停机期间的消息逐页补齐
	})
	if err != nil {
		return err
	}
	newest, seen := cursor, map[string]bool{}
	slices.SortFunc(top, func(a, b Msg) int { return strings.Compare(a.TS, b.TS) })
	for _, m := range top {
		seen[m.TS] = true
		if m.TS > cursor {
			if err := accept(ch, m); err != nil {
				return err
			}
			newest = max(newest, m.TS)
		}
		if m.Latest > max(c.DB.latest(ch, m.TS), floor) {
			if err := c.pollThread(ctx, sl, accept, ch, m.TS, floor); err != nil {
				return err
			}
		}
	}
	if sweep { // 已不在最近一页里的老话题
		for _, root := range c.DB.activeThreads(ch) {
			if !seen[root] {
				if err := c.pollThread(ctx, sl, accept, ch, root, floor); err != nil {
					return err
				}
			}
		}
	}
	if newest > cursor {
		return c.DB.set("cursor:"+ch, newest)
	}
	return nil
}

func (c *Core) pollThread(ctx context.Context, sl *Slack, accept func(string, Msg) error, ch, root, floor string) error {
	since := max(c.DB.latest(ch, root), floor)
	last := since
	var aerr error
	err := sl.pages(ctx, "conversations.replies", url.Values{"channel": {ch}, "ts": {root}, "limit": {"100"}, "oldest": {since}}, func(ms []Msg) bool {
		for _, m := range ms {
			if m.TS == root || m.TS <= since {
				continue
			}
			if aerr = accept(ch, m); aerr != nil {
				return false
			}
			last = max(last, m.TS)
		}
		return true
	})
	if err = errors.Join(err, aerr); err != nil {
		return err
	}
	if last > since {
		return c.DB.setLatest(ch, root, last)
	}
	return nil
}

// ---------- 队列 → Muse ----------

var (
	reLinkOut = regexp.MustCompile(`<((?:https?://|mailto:)[^|>]+)(?:\|([^>]+))?>`)
	reChanRef = regexp.MustCompile(`<#[A-Z0-9]+\|([^>]*)>`)
)

// compose 是发给 Muse 的内容：先给出消息在 Slack 里的位置，方便它自己取上下文和回到原话题回复，再附原话；是谁说的看“发送者”一行。
func (c *Core) compose(j *Job) string {
	root := j.Root
	if root == "" {
		root = j.TS
	}
	c.mu.Lock()
	room := c.Rooms[j.Ch]
	c.mu.Unlock()
	if room == "" { // 刚启动、频道列表还没取到
		room = j.Ch
	} else {
		room = "#" + room + "（" + j.Ch + "）"
	}
	text := c.plain(j.Text)
	if text == "" {
		text = "（没有文字，请看原消息）"
	}
	return fmt.Sprintf("[任务 #%d] Slack 有新消息需要你处理\n频道：%s\n话题 thread_ts：%s，消息 ts：%s\n链接：%s\n发送者：%s\n内容：%s",
		j.ID, room, root, j.TS, c.permalink(j.Ch, root, j.TS), j.Who, text)
}

// permalink 拼出消息的 Slack 链接；话题内的回复要带上话题首条，才能直接打开到那一条。
func (c *Core) permalink(ch, root, ts string) string {
	u := strings.TrimSuffix(c.Team, "/") + "/archives/" + ch + "/p" + strings.ReplaceAll(ts, ".", "")
	if root != ts {
		u += "?thread_ts=" + root + "&cid=" + ch
	}
	return u
}

// plain 把 Slack 的内部写法还原成用户看到的样子。
func (c *Core) plain(t string) string {
	t = reLinkOut.ReplaceAllStringFunc(t, func(x string) string {
		m := reLinkOut.FindStringSubmatch(x)
		if m[2] == "" || strings.HasSuffix(strings.TrimSuffix(m[1], "/"), m[2]) {
			return m[1]
		}
		return m[2] + " " + m[1]
	})
	return html.UnescapeString(c.clean(reChanRef.ReplaceAllString(t, "#$1")))
}

func hasFiles(raw string) bool {
	var m Msg
	return json.Unmarshal([]byte(raw), &m) == nil && len(m.Files) > 0
}

// own 判断是不是网关自己发的提示：看发送记录里的编号或时间戳，正文写得再像也不算。
func (c *Core) own(ch string, m Msg) bool {
	if m.User != c.Self {
		return false
	}
	return c.DB.count(`SELECT COUNT(*) FROM posts WHERE ch=? AND (mark=? OR ts=?)`, ch, m.mark(), m.TS) > 0
}

// speak 用 Claude 应用发网关的提示，返回时间戳。先登记随机编号再发：事件可能比接口响应先到，响应也可能丢。
func (c *Core) speak(ctx context.Context, ch, root, text string) (string, error) {
	mark := "gw-" + rand.Text()
	if _, err := c.DB.db.Exec(`INSERT INTO posts(ch,root,mark,at) VALUES(?,?,?,?)`, ch, root, mark, now()); err != nil {
		return "", err
	}
	ts, err := c.Slack.postTS(ctx, ch, root, text, mark)
	if err == nil {
		if _, e := c.DB.db.Exec(`UPDATE posts SET ts=? WHERE mark=?`, ts, mark); e != nil {
			log.Printf("提示的时间戳没记下，仍可按编号认出: %v", e)
		}
	}
	return ts, err
}

// notice 发一条用户不知道就会误事的提示，用 Claude 的口吻写，不提网关。
func (c *Core) notice(ctx context.Context, ch, root, text string) error {
	_, err := c.speak(ctx, ch, root, text)
	return err
}

// said 返回某时刻之后，话题里 Claude 和 Muse 说过的全部内容。
func (c *Core) said(ctx context.Context, j *Job, after string) (texts map[string]string, err error) {
	texts = map[string]string{}
	method, q := "conversations.replies", url.Values{"channel": {j.Ch}, "ts": {j.Root}, "limit": {"100"}, "oldest": {after}}
	if j.Root == "" {
		method, q = "conversations.history", url.Values{"channel": {j.Ch}, "limit": {"50"}}
	}
	err = c.Slack.pages(ctx, method, q, func(ms []Msg) bool {
		for _, m := range ms {
			if m.TS > after && (m.User == c.Me || m.User == c.Self) {
				texts[normalize(m.Text)] = m.TS
			}
		}
		return j.Root != ""
	})
	return
}

func slackTS(ms int64) string { return fmt.Sprintf("%d.%03d000", ms/1000, ms%1000) }

// step 把下一条立刻送给 Muse，送达就算完成：Muse 会直接在 Slack 原话题里回答，
// 它在 WhatsApp 里说的话既不等也不转，所以各话题互不等待。
func (c *Core) step(ctx context.Context) error {
	j, err := c.DB.job(`dst='muse' AND state IN ('sending','queued') AND next_at<=? ORDER BY state='queued', id`, now())
	if err != nil || j == nil {
		return err
	}
	if stop, err := c.spinning(ctx, j); stop || err != nil {
		return err
	}
	if !c.WA.Ready() || time.Since(c.lastSend) < c.Gap {
		return nil
	}
	if j.WA == "" { // 先记下消息编号再发送：中途崩溃会用同一编号重发，不会变成两条
		j.WA = c.WA.NewID()
	}
	if err = c.DB.setJob(j.ID, `state='sending', wa=?, sent_at=?`, j.WA, now()); err != nil {
		return err
	}
	c.lastSend = time.Now()
	if err = c.WA.Send(ctx, j.WA, c.compose(j)); err != nil {
		j.Attempts++
		log.Printf("#%d 发送失败(第 %d 次): %v", j.ID, j.Attempts, err)
		if j.Attempts >= 8 {
			if err = c.noticeFor(ctx, j, "⚠️ 这条消息试了多次都没能送到 Muse，请稍后再 @ 它一次。"); err != nil {
				return err
			}
			return c.DB.setJob(j.ID, `state='failed'`)
		}
		return c.DB.setJob(j.ID, `state='queued', attempts=?, next_at=?`, j.Attempts, now()+min(int64(5000)<<j.Attempts, 600_000)*int64(c.Tick)/int64(time.Second))
	}
	log.Printf("#%d 已送达 Muse", j.ID)
	return c.DB.setJob(j.ID, `state='done'`)
}

var reNorm = regexp.MustCompile(`[\s<>*&;]|https?://|amp|lt|gt`)

func normalize(t string) string { return reNorm.ReplaceAllString(t, "") }

// ---------- 循环与告警 ----------

func (c *Core) once(key string, fn func() error) error {
	if c.DB.get(key) == "1" {
		return nil
	}
	if err := fn(); err != nil {
		return err
	}
	return c.DB.set(key, "1")
}

func (c *Core) alert(ctx context.Context, text string) error {
	log.Print("告警: ", text)
	return c.notice(ctx, c.Cfg.DefaultChannel, "", "⚠️ <@"+c.Cfg.UserID+"> "+text)
}

// runPoller 核对有没有漏掉的消息。WebSocket 在线时每 30 秒一次，掉线时每 4 秒一次顶上。
func (c *Core) runPoller(ctx context.Context, online func() bool) {
	var chans []string
	var listed, swept time.Time
	for ctx.Err() == nil {
		if time.Since(listed) > 5*time.Minute {
			d, err := c.Slack.call(ctx, "conversations.list", url.Values{"types": {strings.Join(kinds(c.scopes), ",")}, "exclude_archived": {"true"}, "limit": {"200"}})
			if err != nil {
				log.Printf("频道列表: %v", err)
			} else {
				chans, listed = nil, time.Now()
				in := map[string]bool{}
				for _, x := range d.Channels {
					if x.Member || strings.HasPrefix(x.ID, "D") {
						chans = append(chans, x.ID)
						c.mu.Lock()
						c.Rooms[x.ID], c.private[x.ID] = x.Name, x.Private || x.IM
						c.mu.Unlock()
						in[x.ID] = true
						if c.Muse != nil && strings.HasPrefix(x.ID, "D") {
							_ = c.DB.set(dmOwner+x.ID, toClaude)
						}
					}
				}
				c.mu.Lock()
				c.member = in // 已离开的频道不再算
				c.mu.Unlock()
			}
		}
		sweep := time.Since(swept) > time.Minute
		for _, ch := range chans {
			if err := c.pollChannel(ctx, ch, sweep); err != nil && ctx.Err() == nil {
				log.Printf("核对 %s: %v", ch, err)
			}
		}
		if sweep {
			swept = time.Now()
			_, _ = c.DB.db.Exec(`DELETE FROM posts WHERE at<?`, now()-7*86400_000)
			_, _ = c.DB.db.Exec(`DELETE FROM heard WHERE CAST(ts AS REAL)<?`, time.Now().Unix()-7*86400)
		}
		c.rest(ctx, c.Wake, online)
	}
}

// rest 等到下一次核对的时间：在线时间隔长，掉线时短，被叫醒就马上开始。
func (c *Core) rest(ctx context.Context, wake chan struct{}, online func() bool) {
	for polled := time.Now(); ctx.Err() == nil; {
		every := c.PollOffline
		if online() {
			every = c.PollOnline
		}
		if time.Since(polled) >= every {
			return
		}
		select {
		case <-wake:
			return
		case <-ctx.Done():
		case <-time.After(min(every, 500*time.Millisecond)):
		}
	}
}

// kinds 按已有权限决定能补漏的会话类型。
func kinds(scopes string) []string {
	k := []string{"public_channel"}
	if hasScope(scopes, "groups:read") && hasScope(scopes, "groups:history") {
		k = append(k, "private_channel")
	}
	if hasScope(scopes, "im:read") && hasScope(scopes, "im:history") {
		k = append(k, "im")
	}
	return k
}

// live 处理 WebSocket 推来的一条消息；与核对共用同一入口，重复到达只算一次。
func (c *Core) live(ch string, m Msg) { c.persist(func() error { return c.accept(ch, m) }) }

func (c *Core) persist(accept func() error) {
	if err := accept(); err != nil {
		log.Printf("实时消息落盘失败，稍后重试，仍不行就由核对补上: %v", err)
		go func() {
			for i := range 10 {
				time.Sleep(time.Duration(i+1) * c.Tick)
				if accept() == nil {
					return
				}
			}
		}()
	}
}

func (c *Core) wake() { wake(c.Wake) }

func wake(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (c *Core) runWorker(ctx context.Context) {
	for ctx.Err() == nil {
		if err := c.step(ctx); err != nil && ctx.Err() == nil {
			log.Printf("处理出错，稍后重试: %v", err)
			sleep(ctx, 5*c.Tick)
		}
		sleep(ctx, c.Tick)
	}
}

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}
