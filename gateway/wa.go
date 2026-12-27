package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

// WA 只向 Muse 发送。收到的任何内容都不读取、不保存、不转发。
type WA struct {
	cli      *whatsmeow.Client
	db       *sqlstore.Container
	dir      string
	onAlert  func(string)
	banUntil atomic.Int64
	problem  atomic.Value // 需要人工处理的原因
}

func openWA(ctx context.Context, dir, proxy string) (*WA, error) {
	lg := waLog.Stdout("wa", "WARN", false)
	db, err := sqlstore.New(ctx, "sqlite", "file:"+filepath.Join(dir, "wa.db")+"?_txlock=immediate&_pragma=foreign_keys(1)&_pragma=busy_timeout(30000)&_pragma=journal_mode(WAL)", lg)
	if err != nil {
		return nil, err
	}
	dev, err := db.GetFirstDevice(ctx)
	if err != nil {
		return nil, err
	}
	store.DeviceProps.Os = proto.String("Multi-AI Gateway")
	hc := &http.Client{Timeout: 20 * time.Second}
	if proxy != "" {
		u, err := url.Parse(proxy)
		if err != nil {
			return nil, err
		}
		hc.Transport = &http.Transport{Proxy: http.ProxyURL(u)}
	}
	if v, err := whatsmeow.GetLatestVersion(ctx, hc); err == nil { // 避免因客户端版本过旧被拒
		store.SetWAVersion(*v)
	} else {
		log.Printf("获取 WhatsApp 版本失败，使用内置版本: %v", err)
	}
	w := &WA{cli: whatsmeow.NewClient(dev, lg), db: db, dir: dir}
	w.problem.Store("")
	if proxy != "" {
		if err := w.cli.SetProxyAddress(proxy); err != nil {
			return nil, err
		}
	}
	w.cli.InitialAutoReconnect = true
	w.cli.AddEventHandlerWithSuccessStatus(w.handle)
	return w, nil
}

func (w *WA) close() {
	w.cli.Disconnect()
	_ = w.db.Close()
}

// hasDevice 只读查看是否已扫码关联，不建立任何连接。
func hasDevice(path string) bool {
	if _, err := os.Stat(path); err != nil {
		return false
	}
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout(2000)")
	if err != nil {
		return false
	}
	defer db.Close()
	n := 0
	_ = db.QueryRow(`SELECT COUNT(*) FROM whatsmeow_device`).Scan(&n)
	return n > 0
}

func (w *WA) paired() bool { return w.cli.Store.ID != nil }

// wasaReady: 手机把 Muse 的加密密钥同步过来之前无法发送。
func (w *WA) wasaReady(ctx context.Context) bool {
	if !w.paired() {
		return false
	}
	id, err := w.cli.Store.ChatSettings.GetWASARootSecretID(ctx, types.MuseJID)
	return err == nil && id != ""
}

func (w *WA) Ready() bool {
	return w.paired() && w.cli.IsConnected() && w.cli.IsLoggedIn() && time.Now().Unix() > w.banUntil.Load() && w.wasaReady(context.Background())
}

func (w *WA) NewID() string { return w.cli.GenerateMessageID() }

func (w *WA) Send(ctx context.Context, id, text string) error {
	if !w.Ready() {
		return errors.New("WhatsApp 未就绪")
	}
	_, err := w.cli.SendMessage(ctx, types.MuseJID, &waE2E.Message{Conversation: proto.String(text)}, whatsmeow.SendRequestExtra{ID: id})
	return err
}

func (w *WA) alert(problem, text string) {
	if problem != "" {
		w.problem.Store(problem)
	}
	log.Print(text)
	if w.onAlert != nil {
		go w.onAlert(text)
	}
}

// status 供监控：空串表示正常。
func (w *WA) status() string {
	if p := w.problem.Load().(string); p != "" {
		return p
	}
	switch {
	case !w.paired():
		return "未关联 WhatsApp，需要扫码"
	case !w.cli.IsConnected() || !w.cli.IsLoggedIn():
		return "与 WhatsApp 断开"
	case !w.wasaReady(context.Background()):
		return "等待手机同步 Muse 密钥"
	}
	return ""
}

func (w *WA) handle(evt any) bool {
	switch e := evt.(type) {
	case *events.Connected:
		w.problem.Store("")
	case *events.LoggedOut:
		w.alert("设备已被登出", "WhatsApp 已登出这台设备，需要重新扫码。消息会继续排队，不会丢。")
	case *events.StreamReplaced:
		w.alert("连接被另一处登录顶替", "WhatsApp 连接被另一个程序顶替，请检查是否重复运行。")
	case *events.ClientOutdated:
		w.alert("客户端版本过旧", "WhatsApp 拒绝了当前客户端版本，需要更新程序。")
	case *events.TemporaryBan:
		w.banUntil.Store(time.Now().Add(e.Expire).Unix())
		w.alert("", fmt.Sprintf("WhatsApp 临时限制了这个号码（%s），约 %s 后恢复，期间暂停发送。", e.Code, e.Expire))
	}
	return true
}
