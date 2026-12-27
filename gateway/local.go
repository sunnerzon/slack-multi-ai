package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// Local 是给 cc-connect 用的本机 Slack：只监听 127.0.0.1，事件由网关投递，接口调用由网关转给真 Slack。
type Local struct {
	c     *Core
	Token string // 本机 xapp-
	Addr  string

	mu     sync.Mutex
	link   *websocket.Conn
	since  time.Time
	ticket string
	acks   map[string]chan struct{}
}

func newLocal(c *Core, addr, token string) *Local {
	return &Local{c: c, Addr: addr, Token: token, acks: map[string]chan struct{}{}}
}

func (l *Local) up() (time.Time, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.since, l.link != nil
}

func (l *Local) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/", l.api)
	mux.HandleFunc("/link", l.serveLink)
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(l.c.health())
	})
	return mux
}

// ---------- 事件投递 ----------

func (l *Local) serveLink(w http.ResponseWriter, r *http.Request) {
	l.mu.Lock()
	ok := l.ticket != "" && r.URL.Query().Get("ticket") == l.ticket
	l.ticket = ""
	l.mu.Unlock()
	if !ok {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{OriginPatterns: []string{"api.slack.com"}}) // Slack SDK 固定带这个来源；身份由一次性票据保证
	if err != nil {
		return
	}
	conn.SetReadLimit(1 << 20)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	defer conn.CloseNow()
	if conn.Write(ctx, websocket.MessageText, []byte(`{"type":"hello","num_connections":1,"connection_info":{"app_id":"ALOCAL"},"debug_info":{"host":"multi-ai-gateway","approximate_connection_time":86400}}`)) != nil {
		return
	}
	l.mu.Lock()
	if l.link != nil {
		_ = l.link.CloseNow()
	}
	l.link, l.since = conn, time.Now()
	l.mu.Unlock()
	log.Print("cc-connect 已接入本机 Slack")
	go l.c.Claude.linked()
	go func() {
		for ctx.Err() == nil {
			sleep(ctx, 10*time.Second)
			pctx, c := context.WithTimeout(ctx, 10*time.Second)
			err := conn.Ping(pctx)
			c()
			if err != nil {
				_ = conn.CloseNow()
				return
			}
		}
	}()
	for {
		_, b, err := conn.Read(ctx)
		if err != nil {
			break
		}
		var a struct {
			ID string `json:"envelope_id"`
		}
		_ = json.Unmarshal(b, &a)
		l.mu.Lock()
		if ch := l.acks[a.ID]; ch != nil {
			close(ch)
			delete(l.acks, a.ID)
		}
		l.mu.Unlock()
	}
	l.mu.Lock()
	if l.link == conn {
		l.link = nil
		log.Print("cc-connect 与本机 Slack 断开，消息先排队")
	}
	l.mu.Unlock()
}

var errNoLink = errors.New("cc-connect 未连接")

// deliver 投递一个事件，cc-connect 确认后才返回成功。
func (l *Local) deliver(ctx context.Context, id string, event map[string]any) error {
	b, _ := json.Marshal(map[string]any{"type": "events_api", "envelope_id": id, "accepts_response_payload": false, "payload": map[string]any{
		"type": "event_callback", "team_id": "TLOCAL", "api_app_id": "ALOCAL", "event_id": "Ev" + id, "event_time": time.Now().Unix(), "event": event}})
	ack := make(chan struct{})
	l.mu.Lock()
	conn := l.link
	l.acks[id] = ack
	l.mu.Unlock()
	defer func() {
		l.mu.Lock()
		delete(l.acks, id)
		l.mu.Unlock()
	}()
	if conn == nil {
		return errNoLink
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := conn.Write(ctx, websocket.MessageText, b); err != nil {
		return err
	}
	select {
	case <-ack:
		return nil
	case <-ctx.Done():
		return errors.New("cc-connect 没有确认")
	}
}

// raw 原样转发斜杠命令等其他事件。
func (l *Local) raw(b []byte) {
	l.mu.Lock()
	conn := l.link
	l.mu.Unlock()
	if conn == nil {
		log.Print("cc-connect 未连接，一个非消息事件未能转发")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = conn.Write(ctx, websocket.MessageText, b)
}

// ---------- 接口 ----------

func (l *Local) api(w http.ResponseWriter, r *http.Request) {
	reply := func(v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 32<<20))
	if err != nil {
		http.Error(w, "read", http.StatusBadRequest)
		return
	}
	q := url.Values{}
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
		q, _ = url.ParseQuery(string(body))
	}
	tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if tok == "" {
		tok = q.Get("token")
	}
	method := strings.TrimPrefix(r.URL.Path, "/api/")
	if method == "apps.connections.open" {
		if tok != l.Token {
			reply(map[string]any{"ok": false, "error": "invalid_auth"})
			return
		}
		t := rand.Text()
		l.mu.Lock()
		l.ticket = t
		l.mu.Unlock()
		reply(map[string]any{"ok": true, "url": "ws://" + r.Host + "/link?ticket=" + t})
		return
	}
	if tok != l.c.Slack.Token {
		reply(map[string]any{"ok": false, "error": "invalid_auth"})
		return
	}
	q.Del("token")
	switch method {
	case "users.info":
		l.c.mu.Lock()
		n := l.c.names[q.Get("user")]
		l.c.mu.Unlock()
		if n != "" {
			reply(map[string]any{"ok": true, "user": map[string]any{"id": q.Get("user"), "name": n, "real_name": n, "profile": map[string]any{"display_name": n, "real_name": n}}})
			return
		}
	case "reactions.add", "reactions.remove": // cc-connect 用 👀 标记处理中：借此得知任务开始和结束
		real := l.c.Claude.reaction(method == "reactions.add", q.Get("name"), q.Get("channel"), q.Get("timestamp"))
		if l.c.can("reactions:write") {
			q.Set("timestamp", real)
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				defer cancel()
				_, _ = l.c.Slack.call(ctx, method, q)
			}()
		}
		reply(map[string]any{"ok": true})
		return
	case "chat.postMessage":
		reply(l.say(r.Context(), q))
		return
	case "chat.update": // 不编辑旧消息，只把新增的部分发成新消息
		ts := q.Get("ts")
		l.c.Claude.mu.Lock()
		root, ok := l.c.Claude.cards[ts]
		l.c.Claude.mu.Unlock()
		if !ok {
			root = l.c.rootOf(q.Get("channel"), ts)
		}
		if root != "" {
			q.Set("thread_ts", root)
		}
		q.Del("ts")
		if d := l.say(r.Context(), q); d["ok"] != true {
			reply(d)
			return
		}
		reply(map[string]any{"ok": true, "channel": q.Get("channel"), "ts": ts, "text": q.Get("text")})
		return
	}
	l.proxy(w, r, method, body)
}

// post 转发 Claude 的发言。Slack 暂时不可用时先存盘再补发，不让 cc-connect 丢掉回复。
func (l *Local) post(ctx context.Context, q url.Values) map[string]any {
	c := l.c
	ch, root, text := q.Get("channel"), q.Get("thread_ts"), q.Get("text")
	c.Claude.posted(ch, root, text)
	c.polish(q)
	created := now()
	d, err := c.Slack.call(ctx, "chat.postMessage", q)
	if err == nil {
		return map[string]any{"ok": true, "channel": ch, "ts": d.TS, "message": map[string]any{"text": q.Get("text"), "ts": d.TS}}
	}
	if e, ok := errors.AsType[SlackError](err); ok {
		log.Printf("Slack 拒绝了 Claude 的发言: %v", e)
		return map[string]any{"ok": false, "error": string(e)}
	}
	if _, serr := c.DB.db.Exec(`INSERT INTO outbox(params,created) VALUES(?,?)`, q.Encode(), created); serr != nil {
		return map[string]any{"ok": false, "error": "internal_error"}
	}
	log.Printf("Slack 暂时不可用，Claude 的发言已存盘待补发: %v", err)
	return map[string]any{"ok": true, "channel": ch, "ts": slackTS(created)}
}

// polish 隐藏密钥、去掉全员通知、把 @名字 变成真正的提及。
func (c *Core) polish(q url.Values) url.Values {
	c.mu.Lock()
	names := map[string]string{}
	for id, n := range c.names {
		if id != c.Self && !strings.HasPrefix(id, "B") {
			names[id] = n
		}
	}
	c.mu.Unlock()
	q.Set("text", mention(reNotify.ReplaceAllString(redact(q.Get("text")), "<\u200b!$1"), names))
	return q
}

// rootOf 查出某条已听到的消息所在的话题。
func (c *Core) rootOf(ch, ts string) (root string) {
	_ = c.DB.db.QueryRow(`SELECT root FROM heard WHERE ch=? AND ts=?`, ch, ts).Scan(&root)
	return
}

// flushOutbox 按顺序补发；先核对上次是否其实已发出。
func (c *Core) flushOutbox(ctx context.Context) error {
	for {
		var id, created int64
		var p string
		if c.DB.db.QueryRow(`SELECT id,params,created FROM outbox ORDER BY id LIMIT 1`).Scan(&id, &p, &created) != nil {
			return nil
		}
		q, _ := url.ParseQuery(p)
		have, err := c.said(ctx, &Job{Ch: q.Get("channel"), Root: q.Get("thread_ts")}, slackTS(created-c.Skew.Milliseconds()))
		if err != nil {
			return err
		}
		if have[normalize(q.Get("text"))] == "" {
			if _, err = c.Slack.call(ctx, "chat.postMessage", q); err != nil {
				if e, ok := errors.AsType[SlackError](err); !ok {
					return err
				} else {
					log.Printf("补发被 Slack 拒绝，放弃这条: %v", e)
				}
			}
		}
		if _, err = c.DB.db.Exec(`DELETE FROM outbox WHERE id=?`, id); err != nil {
			return err
		}
	}
}

// proxy 其余接口原样转给真 Slack。
func (l *Local) proxy(w http.ResponseWriter, r *http.Request, method string, body []byte) {
	u := l.c.Slack.Base + method
	if r.URL.RawQuery != "" {
		u += "?" + r.URL.RawQuery
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, u, bytes.NewReader(body))
	if err == nil {
		req.Header.Set("Content-Type", r.Header.Get("Content-Type"))
		req.Header.Set("Authorization", "Bearer "+l.c.Slack.Token)
		var resp *http.Response
		if resp, err = l.c.Slack.HTTP.Do(req); err == nil {
			defer resp.Body.Close()
			for _, h := range []string{"Content-Type", "Retry-After"} {
				if v := resp.Header.Get(h); v != "" {
					w.Header().Set(h, v)
				}
			}
			w.WriteHeader(resp.StatusCode)
			_, _ = io.Copy(w, resp.Body)
			return
		}
	}
	log.Printf("转发 %s 失败: %v", method, err)
	http.Error(w, fmt.Sprint("upstream: ", method), http.StatusBadGateway)
}
