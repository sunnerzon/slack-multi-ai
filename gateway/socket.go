package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"time"

	"github.com/coder/websocket"
)

// Socket 是一个 Slack 应用的 Socket Mode 连接，Claude 应用和 Muse 应用各一条。
// 不能与 cc-connect 共用同一个应用：Slack 会把事件随机分给其中一条连接。
type Socket struct {
	Name    string // 日志里区分是哪条，Claude 应用的为空
	API     *Slack // Token 为 xapp-
	Dial    *http.Client
	OnMsg   func(ch string, m Msg)
	OnOther func([]byte)
	OnUp    func() // 每次连上后补一遍断线期间的消息
	Ping    time.Duration
	Retry   time.Duration
	up      chan struct{} // 有元素表示在线
}

func newSocket(api *Slack, dial *http.Client) *Socket {
	return &Socket{API: api, Dial: dial, Ping: 20 * time.Second, Retry: time.Second, up: make(chan struct{}, 1)}
}

func (s *Socket) online() bool { return s != nil && len(s.up) == 1 }

func (s *Socket) run(ctx context.Context) {
	fails := 0
	for ctx.Err() == nil {
		t0 := time.Now()
		err := s.session(ctx)
		select {
		case <-s.up:
		default:
		}
		if ctx.Err() != nil {
			return
		}
		if time.Since(t0) > time.Minute || err == nil {
			fails = 0
		} else {
			fails++
		}
		if err != nil && fails <= 1 { // 持续失败时不刷屏
			log.Printf("%sSlack WebSocket 断开，重连中（期间改用轮询）: %v", s.Name, err)
		}
		sleep(ctx, s.Retry*time.Duration(min(1<<min(fails, 5), 30)))
	}
}

// session 维持一条连接；Slack 要求换连接时返回 nil。
func (s *Socket) session(ctx context.Context) error {
	d, err := s.API.call(ctx, "apps.connections.open", url.Values{})
	if err != nil {
		return err
	}
	dctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	conn, _, err := websocket.Dial(dctx, d.URL, &websocket.DialOptions{HTTPClient: s.Dial})
	cancel()
	if err != nil {
		return err
	}
	defer conn.CloseNow()
	conn.SetReadLimit(4 << 20)
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	go func() { // 主动探活：网络悄悄断掉时尽快发现
		for {
			sleep(ctx, s.Ping)
			if ctx.Err() != nil {
				return
			}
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
			return err
		}
		var e struct {
			Type     string `json:"type"`
			Envelope string `json:"envelope_id"`
			Payload  struct {
				Event json.RawMessage `json:"event"`
			} `json:"payload"`
		}
		if json.Unmarshal(b, &e) != nil {
			continue
		}
		switch e.Type {
		case "hello":
			select {
			case s.up <- struct{}{}:
			default:
			}
			log.Print(s.Name + "Slack WebSocket 已连接，实时接收中")
			go s.OnUp()
		case "disconnect":
			return nil
		case "events_api":
			var ev struct{ Type, Channel string }
			var m Msg
			if json.Unmarshal(e.Payload.Event, &ev) == nil && ev.Type == "message" && ev.Channel != "" && json.Unmarshal(e.Payload.Event, &m) == nil {
				s.OnMsg(ev.Channel, m) // 正常是先落盘再确认；落盘失败也会确认，由 live 重试，再不行靠核对历史补上
			}
		default: // 斜杠命令、按钮等原样转给 cc-connect
			if s.OnOther != nil && e.Envelope != "" {
				s.OnOther(b)
			}
		}
		if e.Envelope != "" {
			if err := conn.Write(ctx, websocket.MessageText, fmt.Appendf(nil, `{"envelope_id":%q}`, e.Envelope)); err != nil {
				return err
			}
		}
	}
}
