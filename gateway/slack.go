package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type Slack struct {
	Token, Base string
	HTTP        *http.Client
	Backoff     time.Duration
}

type Msg struct {
	TS       string          `json:"ts"`
	ThreadTS string          `json:"thread_ts"`
	User     string          `json:"user"`
	BotID    string          `json:"bot_id"`
	Subtype  string          `json:"subtype"`
	Text     string          `json:"text"`
	Latest   string          `json:"latest_reply"`
	Username string          `json:"username"`
	Files    []any           `json:"files"`
	Blocks   json.RawMessage `json:"blocks,omitempty"`
	Profile  struct {
		Name string `json:"name"`
	} `json:"bot_profile"`
	Raw json.RawMessage `json:"-"` // 原始内容，转给 cc-connect 时保留附件等字段
}

func (m *Msg) UnmarshalJSON(b []byte) error {
	type plain Msg
	if err := json.Unmarshal(b, (*plain)(m)); err != nil {
		return err
	}
	m.Raw = append(json.RawMessage(nil), b...)
	return nil
}

// mark 是第一个内容块的编号。网关自己发的每条都带一个随机编号，靠它认出来，不看文字。
func (m Msg) mark() string {
	var bs []struct {
		ID string `json:"block_id"`
	}
	if json.Unmarshal(m.Blocks, &bs) != nil || len(bs) == 0 {
		return ""
	}
	return bs[0].ID
}

type slackResp struct {
	OK       bool            `json:"ok"`
	Error    string          `json:"error"`
	UserID   string          `json:"user_id"`
	User     string          `json:"user"`
	URL      string          `json:"url"`
	TeamID   string          `json:"team_id"`
	TS       string          `json:"ts"`
	Messages []Msg           `json:"messages"`
	Channels []Room          `json:"channels"`
	File     slackFile       `json:"file"`
	Channel  json.RawMessage `json:"channel"` // 查频道时是对象，发消息时是字符串
	Meta     struct {
		Next string `json:"next_cursor"`
	} `json:"response_metadata"`
	Scopes string `json:"-"`
}

// Room 是频道信息。是不是私有只看 Private：新的私有频道 ID 也以 C 开头。
type Room struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Member   bool   `json:"is_member"`
	Private  bool   `json:"is_private"`
	IM       bool   `json:"is_im"`
	MPIM     bool   `json:"is_mpim"`
	Archived bool   `json:"is_archived"`
	User     string `json:"user"` // 私聊的对方
	Team     string `json:"context_team_id"`
}

type SlackError string

func (e SlackError) Error() string { return string(e) }

func (s *Slack) call(ctx context.Context, method string, q url.Values) (*slackResp, error) {
	var last error
	for i := 0; i < 4; i++ {
		wait := s.Backoff << i
		req, _ := http.NewRequestWithContext(ctx, "POST", s.Base+method, strings.NewReader(q.Encode()))
		req.Header.Set("Authorization", "Bearer "+s.Token)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r, err := s.HTTP.Do(req)
		if err == nil {
			b, rerr := io.ReadAll(io.LimitReader(r.Body, 16<<20))
			r.Body.Close()
			if r.StatusCode == 429 {
				if n, _ := strconv.Atoi(r.Header.Get("Retry-After")); n > 0 {
					wait = time.Duration(n) * time.Second
				}
				err = fmt.Errorf("限流")
			} else if r.StatusCode >= 500 {
				err = fmt.Errorf("HTTP %d", r.StatusCode)
			} else if rerr != nil {
				err = rerr
			} else {
				d := &slackResp{}
				if err = json.Unmarshal(b, d); err == nil {
					d.Scopes = r.Header.Get("X-Oauth-Scopes")
					if !d.OK {
						return d, SlackError(d.Error)
					}
					return d, nil
				}
			}
		}
		last = err
		if method == "chat.postMessage" && (r == nil || r.StatusCode != 429) {
			return nil, fmt.Errorf("slack %s: %w", method, err) // 可能已发出，不盲目重试；由上层核对话题后再补发
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(wait):
		}
	}
	return nil, fmt.Errorf("slack %s: %w", method, last)
}

var (
	reSecret  = regexp.MustCompile(`\b(?:xox[a-z]-|xapp-|sk-|ghp_|gho_|github_pat_|AKIA)[\w-]{8,}`)
	reNotify  = regexp.MustCompile(`<!(channel|here|everyone|subteam)`)
	reBold    = regexp.MustCompile(`\*\*(.+?)\*\*`)
	reHead    = regexp.MustCompile(`(?m)^#{1,6}\s+(.+)$`)
	reLink    = regexp.MustCompile(`\[([^\]\n]+)\]\((https?://[^)\s]+)\)`)
	reMention = regexp.MustCompile(`<@([UW][A-Z0-9]+)(?:\|[^>]*)?>`)
)

func redact(t string) string { return reSecret.ReplaceAllString(t, "[已隐藏的密钥]") }

// toSlack 把 Muse 的文字转成 Slack 格式，并把 @名字 变成真正的提及。
func toSlack(t string, names map[string]string) string {
	t = reNotify.ReplaceAllString(redact(t), "<\u200b!$1")
	t = reBold.ReplaceAllString(t, "*$1*")
	t = reHead.ReplaceAllString(t, "*$1*")
	t = reLink.ReplaceAllString(t, "<$2|$1>")
	return mention(t, names)
}

// mention 把 @名字 变成真正的提及。
func mention(t string, names map[string]string) string {
	for id, n := range names {
		re := regexp.MustCompile(`(?i)(^|[^\w<])@` + regexp.QuoteMeta(n) + `($|[^A-Za-z0-9_])`)
		t = re.ReplaceAllString(t, "${1}<@"+id+">${2}")
	}
	return t
}

func chunks(t string, n int) (out []string) {
	r := []rune(t)
	for len(r) > n {
		cut := n
		for i := n; i > n/2; i-- {
			if r[i] == '\n' {
				cut = i
				break
			}
		}
		out, r = append(out, string(r[:cut])), r[cut:]
	}
	return append(out, string(r))
}

// postTS 发一条消息，返回它的时间戳。mark 不为空时作为内容块的编号带上，样子和普通文字一样。
func (s *Slack) postTS(ctx context.Context, ch, root, text, mark string) (string, error) {
	q := url.Values{"channel": {ch}, "text": {text}, "unfurl_links": {"false"}}
	if root != "" {
		q.Set("thread_ts", root)
	}
	if mark != "" {
		var blocks []map[string]any
		for _, t := range chunks(text, 2900) { // 一个内容块最多 3000 字
			blocks = append(blocks, map[string]any{"type": "section", "text": map[string]any{"type": "mrkdwn", "text": t}})
		}
		blocks[0]["block_id"] = mark
		b, _ := json.Marshal(blocks)
		q.Set("blocks", string(b))
	}
	d, err := s.call(ctx, "chat.postMessage", q)
	if err != nil {
		return "", err
	}
	return d.TS, nil
}

// pages 逐页取消息，fn 返回 false 时停止。
func (s *Slack) pages(ctx context.Context, method string, q url.Values, fn func([]Msg) bool) error {
	for {
		d, err := s.call(ctx, method, q)
		if err != nil {
			return err
		}
		if !fn(d.Messages) || d.Meta.Next == "" {
			return nil
		}
		q.Set("cursor", d.Meta.Next)
	}
}
