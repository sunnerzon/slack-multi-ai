package main

import (
	"context"
	"html"
	"net/url"
	"slices"
	"strings"
	"unicode"
)

// cc-connect 对 Slack 会把整轮回答做成一条不断编辑的消息，有时还会把同一段再单独发一次。
// 编辑消息里的 @ 不会通知对方，重复内容也很烦人，所以这里统一改成：只把还没发过的部分作为新消息发出。

// kernel 只保留文字和数字用于比对，并记录每个字符在原文中的结束位置。
func kernel(s string) (k []rune, end []int) {
	for i, r := range []rune(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			k = append(k, unicode.ToLower(r))
			end = append(end, i+1)
		}
	}
	return
}

const minOverlap = 12

// remainder 返回 text 中相对于已发内容 sent 的新增部分。
func remainder(sent, text string) string {
	text = html.UnescapeString(text)
	a, _ := kernel(html.UnescapeString(sent))
	b, end := kernel(text)
	if len(a) == 0 || len(b) == 0 {
		return text
	}
	if len(b) <= len(a) && slices.Equal(a[len(a)-len(b):], b) {
		return "" // 就是刚发过的那段
	}
	n := 0
	for k := min(len(a), len(b)); k > 0; k-- { // 已发内容的结尾 = 新内容的开头
		if (k == len(a) || k >= minOverlap) && slices.Equal(a[len(a)-k:], b[:k]) {
			n = k
			break
		}
	}
	if n == 0 {
		return text
	}
	rest := []rune(text)[end[n-1]:]
	const punct = "。.!！?？:：,，;；…)）】”\""
	for len(rest) > 0 { // 去掉上一段残留的标点和收尾标记，保留新一段自己的开头标记
		if unicode.IsSpace(rest[0]) || strings.ContainsRune(punct, rest[0]) {
			rest = rest[1:]
			continue
		}
		n := 0
		for n < len(rest) && strings.ContainsRune("*_~`", rest[n]) {
			n++
		}
		if n == 0 {
			break
		}
		closing := n == len(rest) || unicode.IsSpace(rest[n]) || strings.ContainsRune(punct, rest[n])
		if strings.HasPrefix(string(rest[:n]), "```") {
			closing = strings.Count(sent, "```")%2 == 1
		}
		if !closing {
			break
		}
		rest = rest[n:]
	}
	return string(rest)
}

// isNotice 是 cc-connect 自己的提示（以表情开头），不参与去重。
func isNotice(t string) bool {
	for _, r := range strings.TrimLeft(t, " *_\n") {
		return r > 0x2000 && !unicode.IsLetter(r) && !unicode.IsDigit(r) && !unicode.IsPunct(r) || r == ':' && strings.Contains(t, "权限请求")
	}
	return false
}

// sentInTurn 是本轮已发到该话题的内容；网关重启后从听到的记录里恢复。
func (a *Claude) sentInTurn(ch, root string) string {
	k := place(ch, root)
	a.mu.Lock()
	t, ok := a.turn[k]
	a.mu.Unlock()
	if ok {
		return t
	}
	j, _ := a.c.DB.job(`dst='claude' AND ch=? AND root=? AND state='sent' ORDER BY sent_at DESC`, ch, root)
	if j == nil {
		return ""
	}
	hs, _ := a.c.heardRows(`SELECT root,ts,who,text,'' FROM heard WHERE ch=? AND root=? AND who='Claude' AND ts>? ORDER BY ts`, ch, root, slackTS(j.SentAt))
	var parts []string
	for _, h := range hs {
		parts = append(parts, h.Text)
	}
	return strings.Join(parts, "\n")
}

func (a *Claude) remember(ch, root, text string) {
	k := place(ch, root)
	old := a.sentInTurn(ch, root)
	a.mu.Lock()
	a.turn[k] = strings.TrimSpace(old + "\n" + a.c.clean(text))
	a.mu.Unlock()
}

// say 发出 Claude 的一段话，自动略去本轮已经发过的部分。
func (l *Local) say(ctx context.Context, q url.Values) map[string]any {
	a := l.c.Claude
	ch, root, text := q.Get("channel"), q.Get("thread_ts"), q.Get("text")
	if a.psReply(ch, root, text) {
		return map[string]any{"ok": true, "channel": ch, "ts": slackTS(now()), "message": map[string]any{"text": text}}
	}
	if isNotice(text) {
		return l.post(ctx, q)
	}
	a.sayMu.Lock() // 同一时刻只处理一段，避免卡片和普通消息并发时漏判重复
	defer a.sayMu.Unlock()
	fresh := remainder(a.sentInTurn(ch, root), l.c.clean(text))
	if strings.TrimSpace(fresh) == "" {
		return map[string]any{"ok": true, "channel": ch, "ts": slackTS(now()), "message": map[string]any{"text": text}}
	}
	if raw := remainder("", text); len([]rune(fresh)) < len([]rune(l.c.clean(raw))) {
		q.Set("text", fresh)
		for _, f := range []string{"blocks", "attachments"} {
			q.Del(f)
		}
	}
	r := l.post(ctx, q)
	if r["ok"] == true {
		a.remember(ch, root, fresh)
		ts, _ := r["ts"].(string)
		a.mu.Lock()
		a.cards[ts] = root
		a.mu.Unlock()
	}
	return r
}
