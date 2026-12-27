package main

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

var reNum = regexp.MustCompile(`p?\d{10}\.?\d{6}`)

// Test普通频道转给Muse的收发 公开、私有频道各走一遍实时、断线、Muse 断线和重启。
func Test普通频道转给Muse的收发(t *testing.T) {
	t.Parallel()
	for name, private := range map[string]bool{"公开": false, "私有": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e, room, n := setupEnv(t), "C0ROUTE001", 0
			e.s.room(Room{ID: room, Name: "team", Private: private, Member: true})
			var got []string
			expect := func(what string, want ...string) { // 完整轮询几轮，看恰好送达这些
				t.Helper()
				got = nil
				ctx, stop := context.WithCancel(context.Background())
				end := make(chan struct{})
				e.c.scopes, e.c.PollOffline = "groups:read,groups:history", 5*time.Millisecond
				go func() { e.c.runPoller(ctx, func() bool { return false }); close(end) }()
				defer func() { stop(); <-end }()
				e.until(what, func() bool { return !e.m.Ready() || e.m.count() >= n+len(want) })
				time.Sleep(40 * time.Millisecond)
				if e.m.Ready() {
					e.idle()
				}
				e.m.mu.Lock()
				defer e.m.mu.Unlock()
				for _, x := range e.m.sent[n:] {
					if !strings.Contains(x.text, "（"+room+"）") {
						t.Fatalf("%s: 频道不对 %q", what, x.text)
					}
					got = append(got, asked(x.text))
					t.Logf("%s %q", what, reNum.ReplaceAllString(x.text, "TS"))
				}
				n = len(e.m.sent)
				slices.Sort(got) // 没点名的要先判断，先后不固定
				slices.Sort(want)
				eq(t, got, want)
			}
			expect("还没有消息")
			first := e.s.say(room, user, at+"实时", "")
			for range 3 {
				e.c.live(room, first)
			}
			expect("实时，重复推送三次", "实时")
			lost := e.s.say(room, user, at+"连接断开时", "")
			e.s.say(room, user, at+"连接断开时的话题回复", first.TS)
			e.s.say(room, user, "请Muse看没点名的", "")
			e.s.say(room, gpt, "<@U0MUSE> 助手的话", "")
			expect("连接断开，靠核对补上", "连接断开时的话题回复", "连接断开时", "请Muse看没点名的", "助手的话")
			e.c.live(room, lost)
			expect("恢复后又推送一次")
			e.m.mu.Lock()
			e.m.ready = false
			e.m.mu.Unlock()
			e.c.live(room, e.s.say(room, user, at+"Muse 断线时", ""))
			expect("Muse 断线")
			e.s.say(room, user, at+"网关停机时", "")
			for i := range 60 { // 超过一页
				e.s.say(room, human, fmt.Sprint("别人闲聊", i), "")
			}
			e.s.say(room, user, at+"停机时的老话题", first.TS)
			e.open()
			e.m.mu.Lock()
			e.m.ready, e.m.fail = true, 2
			e.m.mu.Unlock()
			expect("重启后补上", "Muse 断线时", "网关停机时", "停机时的老话题")
			e.open()
			for _, m := range []Msg{first, lost} {
				e.c.live(room, m)
			}
			expect("再重启并重复推送")
		})
	}
}
