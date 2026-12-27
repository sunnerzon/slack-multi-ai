package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

type event struct {
	Text, TS, Thread string
	Files            int
}

// fakeCC 模拟 cc-connect：连接本机 Slack，确认事件，按编号去重。
type fakeCC struct {
	t    *testing.T
	base string
	mu   sync.Mutex
	got  []event // 实际被接受处理的
	seen map[string]bool
	on   func(event)
	wg   sync.WaitGroup
}

func (f *fakeCC) api(method string, q url.Values, token string) map[string]any {
	req, _ := http.NewRequest("POST", f.base+"/api/"+method, strings.NewReader(q.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Authorization", "Bearer "+token)
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		f.t.Error(err)
		return nil
	}
	defer r.Body.Close()
	out := map[string]any{}
	_ = json.NewDecoder(r.Body).Decode(&out)
	return out
}

func (f *fakeCC) run(ctx context.Context) {
	u, _ := f.api("apps.connections.open", url.Values{}, "local")["url"].(string)
	c, _, err := websocket.Dial(ctx, u, nil)
	if err != nil {
		f.t.Error(err)
		return
	}
	defer c.CloseNow()
	for {
		_, b, err := c.Read(ctx)
		if err != nil {
			return
		}
		var e struct {
			ID      string `json:"envelope_id"`
			Payload struct {
				Event struct {
					Text, TS string
					Files    []any
					Thread   string `json:"thread_ts"`
				}
			}
		}
		_ = json.Unmarshal(b, &e)
		if e.ID == "" {
			continue
		}
		_ = c.Write(ctx, websocket.MessageText, []byte(`{"envelope_id":"`+e.ID+`"}`))
		f.mu.Lock()
		dup := f.seen[e.Payload.Event.TS]
		f.seen[e.Payload.Event.TS] = true
		ev := event{e.Payload.Event.Text, e.Payload.Event.TS, e.Payload.Event.Thread, len(e.Payload.Event.Files)}
		if !dup {
			f.got = append(f.got, ev)
		}
		f.mu.Unlock()
		if !dup {
			f.wg.Go(func() { f.on(ev) })
		}
	}
}

func (f *fakeCC) texts() (out []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, e := range f.got {
		out = append(out, e.Text)
	}
	return
}

func Test补充指令(t *testing.T) {
	t.Parallel()
	e := setupEnv(t)
	l := newLocal(e.c, "", "local")
	e.c.Claude, e.c.MuseOn = newClaude(e.c, l), func() bool { return false }
	e.c.Claude.Grace = 50 * time.Millisecond
	srv := httptest.NewServer(l.handler())
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cc := &fakeCC{t: t, base: srv.URL, seen: map[string]bool{}}
	eyes := func(add bool, ts string) {
		m := map[bool]string{true: "reactions.add", false: "reactions.remove"}[add]
		cc.api(m, url.Values{"name": {"eyes"}, "channel": {ch}, "timestamp": {ts}}, "x")
	}
	say := func(ev event, text string) {
		cc.api("chat.postMessage", url.Values{"channel": {ch}, "thread_ts": {ev.Thread}, "text": {text}}, "x")
	}
	busy, first := true, event{}
	var mu sync.Mutex
	cc.on = func(ev event) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.HasPrefix(ev.Text, "/btw") && busy:
			say(ev, "✅ P.S. 已送达。")
		case strings.HasPrefix(ev.Text, "/btw"):
			say(ev, "当前没有正在执行的任务。")
		case first.TS == "":
			first = ev
			eyes(true, ev.TS)
		default:
			eyes(true, ev.TS)
			say(ev, "回应:"+ev.Text)
			eyes(false, ev.TS)
		}
	}
	go cc.run(ctx)
	waitFor(t, "接入", func() bool { _, up := l.up(); return up })
	go e.c.Claude.run(ctx)

	r := e.s.add(user, "<@U0CLAUDE> 长任务", "")
	e.poll()
	waitFor(t, "任务开始", func() bool {
		e.c.Claude.mu.Lock()
		defer e.c.Claude.mu.Unlock()
		return len(e.c.Claude.running[place(ch, r)]) > 0
	})
	e.s.add(user, "<@U0CLAUDE> 执行中补充", r)
	e.poll()
	waitFor(t, "作为补充送达", func() bool { return len(cc.texts()) == 2 })
	if x := cc.texts()[1]; !strings.HasPrefix(x, "/btw ") || !strings.Contains(x, "执行中补充") {
		t.Fatalf("应作为补充指令: %q", x)
	}
	mu.Lock()
	busy = false // 任务恰好结束，但网关还没收到结束信号
	mu.Unlock()
	e.s.add(user, "<@U0CLAUDE> 刚结束就说的话", r)
	e.poll()
	waitFor(t, "没赶上时应改为正常投递并得到回应", func() bool {
		for _, m := range e.s.by(claude, "回应:", r) {
			if strings.Contains(m, "刚结束就说的话") {
				return true
			}
		}
		return false
	})
	cc.wg.Wait()
	for _, m := range e.s.by(claude, "", r) {
		if strings.Contains(m, "P.S.") || strings.Contains(m, "没有正在执行") {
			t.Fatalf("回执漏到频道: %q", m)
		}
	}
}

// cc-connect 会静默丢掉去掉 @ 之后为空的消息，所以只写“@Claude”时要补上说明再交过去。
func Test只点名不写内容也要送达(t *testing.T) {
	t.Parallel()
	e := setupEnv(t)
	l := newLocal(e.c, "", "local")
	e.c.Claude, e.c.MuseOn = newClaude(e.c, l), func() bool { return false }
	srv := httptest.NewServer(l.handler())
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cc := &fakeCC{t: t, base: srv.URL, seen: map[string]bool{}, on: func(event) {}}
	go cc.run(ctx)
	waitFor(t, "接入", func() bool { _, up := l.up(); return up })
	go e.c.Claude.run(ctx)

	e.s.add(user, "<@U0CLAUDE> ", "")
	e.poll()
	waitFor(t, "送达", func() bool { return len(cc.texts()) == 1 })
	x := cc.texts()[0]
	if strings.TrimSpace(strings.ReplaceAll(x, "<@U0CLAUDE>", "")) == "" {
		t.Fatalf("交给 cc-connect 的是空消息，会被丢弃: %q", x)
	}
	if !strings.Contains(x, "用户本人") || !strings.Contains(x, "没有写别的内容") {
		t.Fatalf("应说明是用户在叫它: %q", x)
	}
}
