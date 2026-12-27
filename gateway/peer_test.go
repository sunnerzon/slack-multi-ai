package main

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

const (
	atC = "<@U0CLAUDE> "
)

func says(claude bool, cc float64, muse bool, mc float64) string {
	return fmt.Sprintf(`{"why":"理由","claude":{"act":%v,"confidence":%v},"muse":{"act":%v,"confidence":%v}}`, claude, cc, muse, mc)
}

// also 给判断结果加上一项为 true 的标记。
func also(flag, v string) string { return strings.Replace(v, "{", `{"`+flag+`":true,`, 1) }

// drain 判断完所有等着的消息，不派发。
func (e *env) drain() {
	e.t.Helper()
	for end := time.Now().Add(20 * time.Second); e.c.DB.count(`SELECT COUNT(*) FROM inbox WHERE state='judge'`) > 0; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			e.t.Fatal("一直没判断完")
		}
		_, _ = e.c.review(context.Background())
	}
}

func (e *env) to(ts string) (out string) {
	_ = e.c.DB.db.QueryRow(`SELECT COALESCE(group_concat(dst),'') FROM (SELECT dst FROM jobs WHERE ts=? ORDER BY dst)`, ts).Scan(&out)
	return
}

func (e *env) note(ts string) (out string) {
	_ = e.c.DB.db.QueryRow(`SELECT note FROM inbox WHERE ts=?`, ts).Scan(&out)
	return
}

// judged 只有 Claude 的登记、没有派发，用来看去向。
func judged(t *testing.T) *env {
	e := setupEnv(t)
	e.c.Claude = newClaude(e.c, newLocal(e.c, "", ""))
	return e
}

func Test判断材料里有两人手上的任务(t *testing.T) {
	t.Parallel()
	e := judged(t)
	r := e.s.add(user, atC+"修导出接口", "")
	e.s.add(user, at+"写文案", "")
	e.s.add(user, atC+"顺便加测试", r)
	e.poll()
	add := func(dst, ch, text string) {
		ts := slackTS(now())
		if _, err := e.c.DB.db.Exec(`INSERT INTO jobs(dst,ch,root,ts,who,bot,text,state,created) VALUES(?,?,?,?,'Alice',0,?,'done',?)`, dst, ch, ts, ts+dst, text, now()); err != nil {
			t.Fatal(err)
		}
	}
	add(toMuse, "D0MUSE", "只给缪斯的悄悄话")
	add(toClaude, "D0CLAUDE", "只给克劳德的悄悄话")
	_, _ = e.c.DB.db.Exec(`UPDATE jobs SET state='sent' WHERE dst='claude'`)
	got := e.c.tasks(now() + 1)
	for _, want := range []string{"Claude 正在执行（#general）: @Claude 修导出接口 / 最近一条: @Claude 顺便加测试", "Muse 接过（#general）: @Muse 写文案"} {
		if !strings.Contains(got, want) {
			t.Errorf("任务清单缺 %q：\n%s", want, got)
		}
	}
	if strings.Contains(got, "悄悄话") {
		t.Errorf("私聊的任务不该出现：\n%s", got)
	}
}

func Test用户没点名时按语境分派(t *testing.T) {
	t.Parallel()
	for _, x := range []struct {
		name, thread, text, reply, want string
		asked                           bool
	}{
		{"简短答复直接给刚说话的 Claude", "Gpt,Claude", "同意", "", "claude", false},
		{"简短答复直接给刚说话的 Muse", "Claude,Muse", "可以。", "", "muse", false},
		{"只有 Claude 的话题直接给它", "Claude", "把列表按日期排一下", "", "claude", false},
		{"Claude 的话题里换成 Muse 的事", "Claude", "海报颜色换一下", says(false, 0.9, true, 0.9), "muse", true},
		{"Muse 的话题里换成 Claude 的事", "Muse", "看看磁盘还剩多少", says(true, 0.9, false, 0.9), "claude", true},
		{"多人话题里不再默认给刚说话的", "Muse,Claude", "第三段再展开", says(false, 0.9, true, 0.9), "muse", true},
		{"Claude 说过话但在跟 Gpt 说", "Claude,Gpt", "先核对第二张表", says(false, 0.95, false, 0.95), "", true},
		{"两人都要动手", "Claude,Gpt", "接口和文案今天都定稿", says(true, 0.9, true, 0.9), "claude,muse", true},
		{"新话题看不出给谁归 Claude", "", "弄一下", says(false, 0.5, false, 0.5), "claude", true},
		{"倾向 Muse 就给 Muse", "", "晚饭前给我", says(false, 0.9, true, 0.6), "muse", true},
		{"倾向 Muse 又没把握就归 Claude", "", "弄一下", says(false, 0.9, true, 0.4), "claude", true},
		{"没把握地说不用回应也归 Claude", "Claude,Gpt", "这段说明太长了", says(false, 0.7, false, 0.9), "claude", true},
		{"面向全体的已直接给 Claude 就不再硬塞给 Muse", "Claude", "你们先休息", says(true, 0.9, false, 0.9), "claude", true},
		{"对全体说的两人都给", "Claude,Gpt", "都想想标题怎么起", also("all", says(true, 0.9, false, 0.9)), "claude,muse", true},
		{"对全体说的不看平时归谁", "", "每个人都报一下进度", also("all", says(false, 0.9, false, 0.9)), "claude,muse", true},
		{"对全体说的 Claude 已直接收到，Muse 也要有", "Claude,Gpt", "你们都看看这份方案", also("all", says(true, 0.9, false, 0.9)), "claude,muse", true},
		{"接 Muse 的话又没把握就给 Muse", "Claude,Muse", "留下三个备选", says(false, 0.5, true, 0.5), "muse", true},
		{"接 Muse 的话但也像 Claude 的事就都给", "Claude,Muse", "汇总成一张表", says(true, 0.5, false, 0.5), "claude,muse", true},
		{"接 Muse 的话但明确不归它", "Claude,Muse", "汇总成一张表", says(false, 0.5, false, 0.9), "claude", true},
		{"用户自己去找 Muse 谈", "Claude,Muse", "这个我晚点当面问 Muse", says(false, 0.95, false, 0.95), "", true},
		{"新话题明确不用回应", "", "今天天气不错", says(false, 0.9, false, 0.9), "", true},
	} {
		t.Run(x.name, func(t *testing.T) {
			t.Parallel()
			e := judged(t)
			var in string
			e.judge = func(s string) string { in = s; return x.reply }
			root := ""
			if x.thread != "" {
				root = e.s.add(human, "话题", "")
				for _, w := range strings.Split(x.thread, ",") {
					e.s.add(map[string]string{"Claude": claude, "Muse": me, "Gpt": gpt}[w], w+" 说的", root)
				}
				e.poll()
				_, _ = e.c.DB.db.Exec(`UPDATE inbox SET state='done', need=''`)
			}
			ts := e.s.add(user, x.text, root)
			e.poll()
			e.drain()
			if got := e.to(ts); got != x.want || (in != "") != x.asked {
				t.Fatalf("派给 %q，期望 %q；用了判断=%v，期望 %v", got, x.want, in != "", x.asked)
			}
			if x.asked && root != "" && !strings.Contains(in, "最后说话的是 "+x.thread[strings.LastIndex(x.thread, ",")+1:]) {
				t.Errorf("材料里没写刚才是谁在说话:\n%s", in)
			}
			if x.asked && x.want == "" && !strings.Contains(e.note(ts), "没有叫醒 Claude") {
				t.Errorf("没记下原因: %q", e.note(ts))
			}
		})
	}
}

func Test用户没点名且判断故障时给Claude(t *testing.T) {
	t.Parallel()
	e := judged(t)
	e.jfail = 2
	e.judge = func(string) string { return says(false, 0.5, false, 0.5) }
	ts := e.s.add(user, "弄一下", "")
	e.poll()
	e.drain()
	if got := e.to(ts); got != toClaude {
		t.Fatalf("派给 %q", got)
	}
}
