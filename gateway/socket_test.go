package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// wsHub 是假的 Socket Mode 服务端。
type wsHub struct {
	mu    sync.Mutex
	conn  *websocket.Conn
	conns int
	acks  int
	open  bool
	url   string
}

func (h *wsHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasSuffix(r.URL.Path, "apps.connections.open") {
		h.mu.Lock()
		defer h.mu.Unlock()
		if !h.open {
			w.WriteHeader(503)
			return
		}
		fmt.Fprintf(w, `{"ok":true,"url":%q}`, strings.Replace(h.url, "http", "ws", 1)+"/link")
		return
	}
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	_ = c.Write(r.Context(), websocket.MessageText, []byte(`{"type":"hello"}`))
	h.mu.Lock()
	h.conn, h.conns = c, h.conns+1
	h.mu.Unlock()
	for {
		if _, _, err := c.Read(context.Background()); err != nil {
			return
		}
		h.mu.Lock()
		h.acks++
		h.mu.Unlock()
	}
}

func (h *wsHub) push(ch string, m Msg) {
	b, _ := json.Marshal(m)
	ev := map[string]any{}
	_ = json.Unmarshal(b, &ev)
	ev["type"], ev["channel"] = "message", ch
	b, _ = json.Marshal(map[string]any{"type": "events_api", "envelope_id": "E" + m.TS, "payload": map[string]any{"event": ev}})
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.conn != nil {
		_ = h.conn.Write(context.Background(), websocket.MessageText, b)
	}
}

func (h *wsHub) drop(open bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.open = open
	if h.conn != nil {
		_ = h.conn.CloseNow()
		h.conn = nil
	}
}

func waitFor(t *testing.T, what string, cond func() bool) time.Duration {
	t.Helper()
	t0 := time.Now()
	for time.Since(t0) < 8*time.Second {
		if cond() {
			return time.Since(t0)
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("超时: %s", what)
	return 0
}

func TestWebSocket实时与断线补漏(t *testing.T) {
	t.Parallel()
	e := setupEnv(t)
	diligent(e)
	h := &wsHub{open: true}
	srv := httptest.NewServer(h)
	defer srv.Close()
	h.url = srv.URL
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.c.PollOnline, e.c.PollOffline = time.Hour, 100*time.Millisecond // 在线时不靠轮询
	s := newSocket(&Slack{Token: "xapp", Base: srv.URL + "/", HTTP: http.DefaultClient, Backoff: time.Millisecond}, nil)
	s.OnMsg, s.OnUp, s.Retry = e.c.live, e.c.wake, 10*time.Millisecond
	go s.run(ctx)
	waitFor(t, "连上", s.online)
	var hold atomic.Bool // 为真时停掉离线轮询，用来验证“重连后补漏”
	go e.c.runPoller(ctx, func() bool { return s.online() || hold.Load() })
	go e.c.runReviewer(ctx)
	go e.c.runWorker(ctx)
	time.Sleep(300 * time.Millisecond) // 让启动时的核对结束

	send := func(uid, text, root string, push bool) string {
		ts := e.s.add(uid, text, root)
		if push {
			e.s.mu.Lock()
			m := e.s.msgs[len(e.s.msgs)-1]
			e.s.mu.Unlock()
			h.push(ch, m)
			h.push(ch, m) // Slack 可能重复投递
		}
		return ts
	}
	heardIt := func(ts string) func() bool {
		return func() bool { return e.c.DB.count(`SELECT COUNT(*) FROM jobs WHERE ts=?`, ts) == 1 }
	}
	a := send(user, at+"实时", "", true)
	if d := waitFor(t, "实时收到", heardIt(a)); d > 200*time.Millisecond {
		t.Fatalf("实时延迟 %v", d)
	}
	b := send(user, at+"话题内实时", a, true)
	waitFor(t, "话题消息实时收到", heardIt(b))

	acked := func(n int) func() bool {
		return func() bool { h.mu.Lock(); defer h.mu.Unlock(); return h.acks == n }
	}
	waitFor(t, "重复投递也全部确认", acked(4))
	h.drop(false) // 断线且连不上：轮询顶上
	waitFor(t, "发现断线", func() bool { return !s.online() })
	c1 := send(user, at+"断线期间", "", false)
	waitFor(t, "断线时由轮询收到", heardIt(c1))

	hold.Store(true) // 之后只能靠重连时的核对
	time.Sleep(150 * time.Millisecond)
	d1 := send(user, at+"恢复前漏掉的", "", false)
	h.drop(true)
	waitFor(t, "重连", s.online)
	waitFor(t, "重连后补漏", heardIt(d1))
	f := send(user, at+"重连后实时", "", true)
	waitFor(t, "重连后仍实时", heardIt(f))
	for _, r := range []string{a, c1, d1, f} {
		want := 1
		if r == a {
			want = 2
		}
		waitFor(t, "Muse 回复 "+r, func() bool { return len(e.s.relayed(r)) == want })
	}
	time.Sleep(100 * time.Millisecond)
	if e.m.count() != 5 {
		t.Fatalf("应各通知一次，共 5 次，实际 %d", e.m.count())
	}
	waitFor(t, "重连后的投递全部确认", acked(6))
}
