package main

import "testing"

func Test只发新增部分(t *testing.T) {
	t.Parallel()
	a, b := "两份清单已经核对，我先整理一下，然后把差异列出来。", "**结果**：全部通过，@Gpt 请验收"
	for _, x := range [][4]string{
		{"首次", "", a, a},
		{"同一段再发一次", a, a, ""},
		{"卡片追加", a, a + "\n\n" + b, b},
		{"卡片追加无换行", a, a + b, b},
		{"结尾只剩最后一段", a + "\n" + b, b, ""},
		{"全新内容", a, b, b},
		{"开头恰好相同几个字", "看完了，好", "好的，下一步是部署", "好的，下一步是部署"},
		{"短答复不被误删", "正在检查是否完成部署", "完成", "完成"},
		{"长答复重发全文", a + "\n" + b, a + b + "\n1. 还有一条", "1. 还有一条"},
		{"加粗收尾", "*标题*", "*标题*\n\n正文", "正文"},
		{"转义字符", "A &amp; B 对比完成，结论见下", "A & B 对比完成，结论见下\n- 用 B", "- 用 B"},
		{"代码块保留", a, a + "\n```\nls\n```", "```\nls\n```"},
	} {
		if got := remainder(x[1], x[2]); got != x[3] {
			t.Errorf("%s: 得到 %q，期望 %q", x[0], got, x[3])
		}
	}
	for s, want := range map[string]bool{"✅ 已允许，继续执行...": true, "⚠️ *权限请求*": true, "📬 消息已收到": true, "好的": false, "*结果*": false, "1. 第一": false, "“引用”": false, "`ls`": false, "<@U1> 请看": false} {
		if isNotice(s) != want {
			t.Errorf("isNotice(%q) 应为 %v", s, want)
		}
	}
}
