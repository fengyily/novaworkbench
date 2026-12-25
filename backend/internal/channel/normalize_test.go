package channel

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestStripSlackMention(t *testing.T) {
	cases := []struct {
		name        string
		text        string
		bot         string
		wantText    string
		wantMention bool
	}{
		{"plain", "hello world", "U1", "hello world", false},
		{"mention", "<@U1> 给登录页加忘记密码入口", "U1", "给登录页加忘记密码入口", true},
		{"mention with name", "<@U1|nova> 修个 bug", "U1", "修个 bug", true},
		{"other user kept", "<@U2> 你好 <@U1> 干活", "U1", "<@U2> 你好 干活", true},
		{"no bot id", "<@U1> hi", "", "<@U1> hi", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, mentioned := StripSlackMention(tc.text, tc.bot)
			if mentioned != tc.wantMention {
				t.Fatalf("mentioned = %v, want %v", mentioned, tc.wantMention)
			}
			if got != tc.wantText {
				t.Fatalf("text = %q, want %q", got, tc.wantText)
			}
		})
	}
}

func TestMaxSlackTS(t *testing.T) {
	if got := MaxSlackTS("999999999.900000", "1000000000.000100"); got != "1000000000.000100" {
		t.Fatalf("numeric compare failed, got %q", got)
	}
	if got := MaxSlackTS("", "5.1"); got != "5.1" {
		t.Fatalf("empty a, got %q", got)
	}
	if got := MaxSlackTS("5.2", ""); got != "5.2" {
		t.Fatalf("empty b, got %q", got)
	}
	if got := MaxSlackTS("10.000200", "10.000100"); got != "10.000200" {
		t.Fatalf("micro compare failed, got %q", got)
	}
}

func TestSlackTSTime(t *testing.T) {
	ts := SlackTSTime("1700000000.000500")
	if ts.Unix() != 1700000000 {
		t.Fatalf("unix = %d", ts.Unix())
	}
	if !SlackTSTime("garbage").IsZero() {
		t.Fatal("unparsable ts should be zero")
	}
}

func TestTruncateText(t *testing.T) {
	if got := TruncateText("abc", 10); got != "abc" {
		t.Fatalf("short text changed: %q", got)
	}
	long := strings.Repeat("汉", 100) // 300 bytes
	got := TruncateText(long, 32)
	if !utf8.ValidString(got) {
		t.Fatal("truncation broke a rune")
	}
	if !strings.Contains(got, "已截断") {
		t.Fatal("missing truncation marker")
	}
	if len(got) > 32+64 {
		t.Fatalf("truncated text too long: %d bytes", len(got))
	}
}

func TestParseFeishuContent(t *testing.T) {
	if got := ParseFeishuContent("text", `{"text":"你好"}`); got != "你好" {
		t.Fatalf("text type: %q", got)
	}
	post := `{"title":"标题","content":[[{"tag":"text","text":"第一段"}],[{"tag":"text","text":"第二段"}]]}`
	if got := ParseFeishuContent("post", post); got != "标题\n第一段\n第二段" {
		t.Fatalf("post type: %q", got)
	}
	if got := ParseFeishuContent("image", `{"image_key":"x"}`); got != `{"image_key":"x"}` {
		t.Fatalf("unknown type should degrade to raw: %q", got)
	}
}

func TestFeishuMentionsBot(t *testing.T) {
	if !FeishuMentionsBot([]string{"ou_1"}, "", "ou_1", "") {
		t.Fatal("open_id match should count")
	}
	if !FeishuMentionsBot(nil, "@NovaBot 干活", "", "NovaBot") {
		t.Fatal("name match should count")
	}
	if FeishuMentionsBot([]string{"ou_2"}, "hello", "ou_1", "NovaBot") {
		t.Fatal("unrelated message must not count")
	}
}

func TestFeishuCursor(t *testing.T) {
	if got := FeishuCursor(1700000000123); got != "1700000000" {
		t.Fatalf("cursor = %q", got)
	}
	if got := FeishuCursor(0); got != "" {
		t.Fatalf("zero should yield empty cursor, got %q", got)
	}
}
