package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
)

// 消息里的图片和文件：下载到本机缓存，正文里写明路径，由 Claude 按需用 Read 打开；
// 没带上的一律在正文里说明是谁发的、文件名和原因。用户当场发来的文件仍由 cc-connect 直接带入。

const (
	fileMax   = 20 << 20  // 单个文件的大小上限
	filesEach = 12        // 一次投递最多取几个
	cacheMax  = 500 << 20 // 缓存总大小
	cacheKeep = 7 * 24 * time.Hour
	fileWait  = 25 * time.Second // 取文件最多让这个话题等多久，到时先送文字
)

type slackFile struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Title    string `json:"title"`
	Mime     string `json:"mimetype"`
	Mode     string `json:"mode"`
	External bool   `json:"is_external"`
	Size     int64  `json:"size"`
	Download string `json:"url_private_download"`
	Private  string `json:"url_private"`
}

func (f slackFile) url() string {
	if f.Download != "" {
		return f.Download
	}
	return f.Private
}

type slackBlock struct {
	Type      string      `json:"type"`
	ImageURL  string      `json:"image_url"`
	Alt       string      `json:"alt_text"`
	File      *slackFile  `json:"slack_file"`
	Accessory *slackBlock `json:"accessory"`
}

// attach 是消息带的一个图片或文件。
type attach struct {
	ID, Name, Mime, URL string
	Size                int64
	Direct              bool   // 直接上传在这条消息里的；用户发的由 cc-connect 带入
	Why                 string // 不用下载就知道取不到的原因
}

func (f attach) key() string { return f.ID + "|" + f.URL }

func (f attach) image() bool { return strings.HasPrefix(f.Mime, "image/") }

func (f attach) kind() string {
	if f.image() {
		return "图片"
	}
	return "文件"
}

// got 是一个文件的下载结果：Path 或 Why 二者有一。
type got struct{ Path, Why string }

// attached 列出一条原始消息里的全部图片和文件，包括转发消息里的和 Block Kit 图片。链接预览图不算。
func attached(raw string) (out []attach) {
	if raw == "" {
		return nil
	}
	var m struct {
		Files  []slackFile  `json:"files"`
		Blocks []slackBlock `json:"blocks"`
		Shared []struct {
			Files    []slackFile  `json:"files"`
			Blocks   []slackBlock `json:"blocks"`
			ImageURL string       `json:"image_url"`
			FromURL  string       `json:"from_url"`
			Fallback string       `json:"fallback"`
		} `json:"attachments"`
	}
	_ = json.Unmarshal([]byte(raw), &m) // 个别字段类型不符时，其余字段照样读出
	seen := map[string]bool{}
	add := func(f attach) {
		k := f.ID
		if k == "" {
			k = f.URL
		}
		if !seen[k] {
			seen[k] = true
			f.Name = showName(f.Name)
			out = append(out, f)
		}
	}
	files := func(fs []slackFile, direct bool) {
		for _, f := range fs {
			a := attach{ID: f.ID, Name: f.Name, Mime: f.Mime, URL: f.url(), Size: f.Size, Direct: direct}
			if a.Name == "" {
				a.Name = f.Title
			}
			switch {
			case f.Mode == "tombstone":
				a.Why = "文件已被删除"
			case f.Mode == "hidden_by_limit":
				a.Why = "文件已被 Slack 隐藏"
			case f.External || f.Mode == "external":
				a.Why = "文件存放在 Slack 以外，网关不下载"
			}
			add(a)
		}
	}
	external := func(name, u string) {
		add(attach{Name: name, Mime: "image/*", URL: u, Why: "图片存放在 Slack 以外，网关不下载"})
	}
	blocks := func(bs []slackBlock) {
		for _, b := range bs {
			if b.Accessory != nil {
				b = *b.Accessory
			}
			switch {
			case b.Type != "image":
			case b.File != nil:
				u := b.File.url()
				add(attach{ID: b.File.ID, Name: b.Alt, Mime: "image/*", URL: u})
			case b.ImageURL != "":
				external(b.Alt, b.ImageURL)
			}
		}
	}
	files(m.Files, true)
	blocks(m.Blocks)
	for _, s := range m.Shared {
		files(s.Files, false)
		if s.FromURL == "" {
			blocks(s.Blocks)
			if s.ImageURL != "" {
				external(s.Fallback, s.ImageURL)
			}
		}
	}
	return
}

// showName 让文件名可以安全地写进正文：单行、不含密钥、不过长，防止用文件名伪造网关的说明。
func showName(n string) string {
	n = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || strings.ContainsRune("\u2028\u2029", r) {
			return ' '
		}
		return r
	}, redact(n))
	if n = clip(strings.Join(strings.Fields(n), " "), 80); n == "" {
		return "未命名"
	}
	return n
}

// diskName 是缓存里的文件名，只留字母、数字和 . _ -，不可能带出目录。
func diskName(f attach) string { return safeName(f.ID, 40) + "-" + safeName(f.Name, 60) }

func safeName(s string, n int) string {
	r := []rune(strings.Trim(strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune("._-", r) {
			return r
		}
		return '_'
	}, s), "._"))
	return string(r[max(0, len(r)-n):]) // 从后面截，保留扩展名
}

var reReadable = regexp.MustCompile(`^(image/(png|jpe?g|gif|webp|svg\+xml|\*)$|text/|application/(pdf|json|xml|csv|javascript|x-(sh|yaml|python|javascript|ndjson))$)`)

// fileURL 只认 Slack 的文件域名：凭据不会发给别处。测试时认假 Slack 的地址。
func (s *Slack) fileURL(u *url.URL) bool {
	if u.User != nil {
		return false
	}
	if u.Scheme == "https" && (u.Host == "files.slack.com" || u.Host == "files.slack.com:443") {
		return true
	}
	b, err := url.Parse(s.Base)
	return err == nil && s.Base != slackAPI && u.Scheme == b.Scheme && u.Host == b.Host
}

var errElsewhere = errors.New("地址不是 Slack 的文件域名")

// download 取回一个文件的内容。错误里不含网址和凭据。
func (s *Slack) download(ctx context.Context, f attach) ([]byte, error) {
	u, err := url.Parse(f.URL)
	if err != nil || !s.fileURL(u) {
		return nil, errElsewhere
	}
	cl := *s.HTTP
	cl.CheckRedirect = func(r *http.Request, via []*http.Request) error {
		if len(via) > 5 || !s.fileURL(r.URL) {
			return errElsewhere // 多半是被转去登录页
		}
		return nil
	}
	for i := 0; ; i++ {
		b, again, err := s.downloadOnce(ctx, &cl, f)
		if err == nil || !again || i >= 2 {
			return b, err
		}
		select {
		case <-ctx.Done():
			return nil, errors.New("下载超时")
		case <-time.After(s.Backoff << i):
		}
	}
}

func (s *Slack) downloadOnce(ctx context.Context, cl *http.Client, f attach) (b []byte, again bool, err error) {
	req, err := http.NewRequestWithContext(ctx, "GET", f.URL, nil)
	if err != nil {
		return nil, false, errElsewhere
	}
	req.Header.Set("Authorization", "Bearer "+s.Token)
	r, err := cl.Do(req)
	switch {
	case errors.Is(err, errElsewhere):
		return nil, false, errors.New("Slack 把下载转到了别的地址，多半是 Slack 应用缺少 files:read 权限")
	case ctx.Err() != nil:
		return nil, false, errors.New("下载超时")
	case err != nil:
		return nil, true, errors.New("网络错误")
	}
	defer r.Body.Close()
	if r.StatusCode != 200 {
		return nil, r.StatusCode == 429 || r.StatusCode >= 500, fmt.Errorf("Slack 返回 HTTP %d", r.StatusCode)
	}
	if r.ContentLength > fileMax {
		return nil, false, errTooBig
	}
	b, err = io.ReadAll(io.LimitReader(r.Body, fileMax+1))
	switch {
	case ctx.Err() != nil:
		return nil, false, errors.New("下载超时")
	case err != nil:
		return nil, true, errors.New("下载中断")
	case len(b) > fileMax:
		return nil, false, errTooBig
	case len(b) == 0:
		return nil, false, errors.New("文件是空的")
	}
	kind := http.DetectContentType(b)
	if f.image() && f.Mime != "image/svg+xml" && strings.HasPrefix(kind, "text/") || strings.HasPrefix(kind, "text/html") && !strings.HasPrefix(f.Mime, "text/") {
		return nil, false, errors.New("Slack 返回的不是文件内容，多半是 Slack 应用缺少 files:read 权限") // 没有权限时会给一个网页
	}
	return b, false, nil
}

var errTooBig = fmt.Errorf("超过 %dMB 上限", fileMax>>20)

// grab 取一个文件。keep=false 时只确认能取到，不留在磁盘上。
func (c *Core) grab(ctx context.Context, ch string, f attach, keep bool) got {
	if f.Why != "" {
		return got{Why: f.Why}
	}
	key := f
	if f.URL == "" && f.ID != "" { // 有些消息只给文件编号
		if d, err := c.Slack.call(ctx, "files.info", url.Values{"file": {f.ID}}); err == nil {
			f.URL, f.Size = d.File.url(), d.File.Size
			if d.File.Mime != "" {
				f.Mime = d.File.Mime
			}
		}
	}
	switch {
	case f.URL == "":
		return got{Why: "Slack 没有给出下载地址"}
	case f.Size > fileMax:
		return got{Why: errTooBig.Error()}
	case keep && !reReadable.MatchString(f.Mime):
		return got{Why: "不支持这种类型"}
	}
	dir := filepath.Join(c.Files, safeName(ch, 40))
	path := filepath.Join(dir, diskName(key))
	if keep {
		if st, err := os.Lstat(path); err == nil && st.Mode().IsRegular() && st.Size() > 0 && f.ID != "" {
			_ = os.Chtimes(path, time.Now(), time.Now()) // 还在用，晚点再清
			return got{Path: path}
		}
	}
	b, err := c.Slack.download(ctx, f)
	if err == nil && keep {
		if err = save(dir, path, b); err != nil {
			log.Printf("保存文件失败: %v", err)
			err = errors.New("本机保存失败")
		}
	}
	if err != nil {
		log.Printf("取文件 %s 失败: %v", showName(f.ID), err)
		return got{Why: err.Error()}
	}
	if !keep {
		return got{}
	}
	return got{Path: path}
}

func save(dir, path string, b []byte) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	t, err := os.CreateTemp(dir, ".part-*") // 权限 600
	if err != nil {
		return err
	}
	defer os.Remove(t.Name())
	_, err = t.Write(b)
	if err = errors.Join(err, t.Close()); err != nil {
		return err
	}
	return os.Rename(t.Name(), path)
}

// tidyFiles 清理缓存：7 天没用到的删掉，总量超限时从最旧的删起。
func (c *Core) tidyFiles(limit int64) {
	type item struct {
		path string
		at   time.Time
		size int64
	}
	var all []item
	if c.Files == "" {
		return
	}
	_ = filepath.WalkDir(c.Files, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			if st, err := d.Info(); err == nil {
				all = append(all, item{p, st.ModTime(), st.Size()})
			}
		}
		return nil
	})
	slices.SortFunc(all, func(a, b item) int { return b.at.Compare(a.at) })
	var sum int64
	for _, x := range all {
		if sum += x.size; sum > limit || time.Since(x.at) > cacheKeep {
			_ = os.Remove(x.path)
		}
	}
}

// ---------- 投递前的准备 ----------

// prep 是一条待投递消息的文件准备情况。
type prep struct {
	at    time.Time
	done  bool
	files map[string]got
}

// recentMsgs 把话题里此前的消息分成要写进正文的最近 15 条和更早的；Claude 自己的话它本来就知道。
func recentMsgs(before []heard) (older, shown []heard) {
	hs := slices.DeleteFunc(slices.Clone(before), func(h heard) bool { return h.Who == "Claude" })
	n := max(0, len(hs)-15)
	return hs[:n], hs[n:]
}

// ready 报告这条消息带的和话题里此前的文件是否都已取好（或已放弃）。没取好时在后台取，只有这个话题等着，不影响别的话题。
func (a *Claude) ready(ctx context.Context, j *Job) bool {
	a.mu.Lock()
	p := a.prep[j.ID]
	done := p != nil && p.done
	a.mu.Unlock()
	if p != nil {
		return done
	}
	own, after := attached(j.Raw), a.c.DB.get("seen:"+place(j.Ch, j.Root))
	if len(own) == 0 && !a.c.fromSlack(j, after) {
		before, err := a.c.threadBefore(ctx, j, after)
		if err != nil {
			return true // 出错由 compose 报告并重试
		}
		if _, shown := recentMsgs(before); !slices.ContainsFunc(shown, func(h heard) bool { return len(h.Files) > 0 }) {
			return true
		}
	}
	p = &prep{at: time.Now(), files: map[string]got{}}
	a.mu.Lock()
	a.prep[j.ID] = p
	a.mu.Unlock()
	go func() {
		ctx, cancel := context.WithTimeout(ctx, a.Wait)
		defer cancel()
		res := a.gather(ctx, j, own, after)
		a.mu.Lock()
		p.files, p.done = res, true
		a.mu.Unlock()
		a.kick()
	}()
	return false
}

// gather 取回文件：先取这条消息自己的，再从新到旧取话题里此前的，超出数量的不取。
func (a *Claude) gather(ctx context.Context, j *Job, own []attach, after string) map[string]got {
	type task struct {
		f    attach
		keep bool
	}
	var todo []task
	for _, f := range own {
		todo = append(todo, task{f, j.Bot || !f.Direct})
	}
	if before, err := a.c.threadBefore(ctx, j, after); err == nil {
		_, shown := recentMsgs(before)
		for _, h := range slices.Backward(shown) {
			for _, f := range h.Files {
				todo = append(todo, task{f, true})
			}
		}
	}
	res, n := map[string]got{}, 0
	var mu sync.Mutex
	var wg sync.WaitGroup
	slot := make(chan struct{}, 4)
	for _, t := range todo {
		k := t.f.key()
		mu.Lock()
		_, dup := res[k]
		if !dup {
			res[k] = got{Why: "下载超时"}
			if t.f.Why == "" {
				n++
			}
			if n > filesEach && t.f.Why == "" {
				res[k] = got{Why: fmt.Sprintf("一次最多带 %d 个", filesEach)}
				dup = true
			}
		}
		mu.Unlock()
		if dup {
			continue
		}
		wg.Go(func() {
			slot <- struct{}{}
			defer func() { <-slot }()
			g := a.c.grab(ctx, j.Ch, t.f, t.keep)
			mu.Lock()
			res[k] = g
			mu.Unlock()
		})
	}
	wg.Wait()
	return res
}

func (a *Claude) drop(id int64) {
	a.mu.Lock()
	delete(a.prep, id)
	a.mu.Unlock()
}

// fileLines 写出一条消息所带文件的位置，或没带上的原因。
func (a *Claude) fileLines(j *Job, who string, fs []attach, native bool) (out []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, f := range fs {
		g := got{Why: "没来得及下载"}
		if p := a.prep[j.ID]; p != nil && p.done {
			if x, ok := p.files[f.key()]; ok {
				g = x
			}
		}
		head := fmt.Sprintf("[%s发的%s %s]", who, f.kind(), f.Name)
		switch {
		case g.Path != "":
			out = append(out, head+" 用 Read 打开查看："+g.Path)
		case native && f.Direct && g.Why != "":
			out = append(out, head+" 可能没有带上，原因："+g.Why)
		case g.Why != "":
			out = append(out, head+" 没有带上，原因："+g.Why)
		}
	}
	return
}
