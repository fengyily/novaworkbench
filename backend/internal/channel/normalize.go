package channel

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// TruncateText caps s at max BYTES, cutting on a rune boundary so the stored
// body never contains a broken UTF-8 sequence. A truncated body gets a
// visible marker so the analyst (and the LLM) can tell content was dropped.
func TruncateText(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "\n\n…(消息过长，已截断)…"
}

// StripSlackMention removes the bot's own mention from a Slack message body
// and reports whether it was present. Slack renders a mention as `<@U123>`
// (occasionally `<@U123|name>`). Only the BOT's mention is stripped — other
// users' mentions stay so the requirement keeps its context.
func StripSlackMention(text, botUserID string) (string, bool) {
	if botUserID == "" {
		return strings.TrimSpace(text), false
	}
	mentioned := false
	out := text
	for _, form := range []string{"<@" + botUserID + ">", "<@" + botUserID + "|"} {
		for {
			i := strings.Index(out, form)
			if i < 0 {
				break
			}
			end := i + len(form)
			if strings.HasSuffix(form, "|") {
				// `<@U123|name>` — drop through the closing '>'.
				j := strings.Index(out[end:], ">")
				if j < 0 {
					break
				}
				end += j + 1
			}
			mentioned = true
			out = out[:i] + " " + out[end:]
		}
	}
	if !mentioned {
		return strings.TrimSpace(out), false
	}
	// Removing the mention leaves a double space; collapse runs of spaces
	// (and tabs) so the body the LLM sees reads naturally.
	return strings.TrimSpace(spaceRun.ReplaceAllString(out, " ")), true
}

// spaceRun matches a run of two or more horizontal whitespace characters.
var spaceRun = regexp.MustCompile(`[ \t]{2,}`)

// MaxSlackTS returns the greater of two Slack timestamps ("1712345678.000200").
// They are compared numerically (seconds, then microseconds) because a plain
// string compare would order "999999999.9" above "1000000000.0".
func MaxSlackTS(a, b string) string {
	if a == "" {
		return b
	}
	if b == "" {
		return a
	}
	as, am := splitSlackTS(a)
	bs, bm := splitSlackTS(b)
	switch {
	case bs > as:
		return b
	case bs < as:
		return a
	case bm > am:
		return b
	default:
		return a
	}
}

func splitSlackTS(ts string) (secs int64, micros int64) {
	whole, frac, _ := strings.Cut(ts, ".")
	secs, _ = strconv.ParseInt(whole, 10, 64)
	if frac != "" {
		if len(frac) > 6 {
			frac = frac[:6]
		}
		micros, _ = strconv.ParseInt(frac, 10, 64)
	}
	return secs, micros
}

// SlackTSTime converts a Slack ts into a time.Time (UTC). Unparsable input
// yields the zero time — the field is display-only.
func SlackTSTime(ts string) time.Time {
	secs, micros := splitSlackTS(ts)
	if secs == 0 {
		return time.Time{}
	}
	return time.Unix(secs, micros*int64(time.Microsecond)).UTC()
}

// ParseFeishuContent flattens a Feishu message body into plain text.
// msg_type "text" carries {"text": "..."}; "post" (rich text) carries a
// title plus a matrix of tagged elements. Anything else degrades to the raw
// content string so no information is silently dropped.
func ParseFeishuContent(msgType, content string) string {
	switch msgType {
	case "text":
		var v struct {
			Text string `json:"text"`
		}
		if err := json.Unmarshal([]byte(content), &v); err == nil {
			return strings.TrimSpace(v.Text)
		}
	case "post":
		var v struct {
			Title   string `json:"title"`
			Content [][]struct {
				Tag  string `json:"tag"`
				Text string `json:"text"`
			} `json:"content"`
		}
		if err := json.Unmarshal([]byte(content), &v); err == nil {
			var parts []string
			if strings.TrimSpace(v.Title) != "" {
				parts = append(parts, strings.TrimSpace(v.Title))
			}
			for _, line := range v.Content {
				var segs []string
				for _, el := range line {
					if el.Text != "" {
						segs = append(segs, el.Text)
					}
				}
				if len(segs) > 0 {
					parts = append(parts, strings.Join(segs, ""))
				}
			}
			return strings.TrimSpace(strings.Join(parts, "\n"))
		}
	}
	return strings.TrimSpace(content)
}

// FeishuMentionsBot reports whether a Feishu message mentions the bot, either
// through the structured mentions array (open_id match) or by name in the
// body (some clients only render "@BotName").
func FeishuMentionsBot(mentionOpenIDs []string, text, botUserID, botName string) bool {
	if botUserID != "" {
		for _, id := range mentionOpenIDs {
			if id == botUserID {
				return true
			}
		}
	}
	if botName != "" && strings.Contains(text, "@"+botName) {
		return true
	}
	return false
}

// FeishuCursor renders a millisecond epoch into the SECONDS string the
// im/v1/messages start_time parameter expects. Rounding DOWN keeps the
// window inclusive of the boundary message; the UNIQUE dedup absorbs the
// resulting overlap.
func FeishuCursor(ms int64) string {
	if ms <= 0 {
		return ""
	}
	return strconv.FormatInt(ms/1000, 10)
}
