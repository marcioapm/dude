package slack

import (
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/marciomartins/dude/orchestrator/internal/chat"
)

const cardSectionMax = 3000

// clipCardText bounds the actual Block Kit text. When clipping mrkdwn,
// don't leave a partial escape at the end.
func clipCardText(text string, max int, escaped bool) string {
	if utf8.RuneCountInString(text) <= max {
		return text
	}
	runes := []rune(text)
	prefix := string(runes[:max-1])
	if escaped {
		if at := strings.LastIndexByte(prefix, '&'); at > strings.LastIndexByte(prefix, ';') {
			prefix = prefix[:at]
		}
	}
	return prefix + "…"
}

// cardBlocks is a card as Block Kit: its bold header, its body (Markdown
// as mrkdwn), its titled list with "+N more", its plain lines, its state,
// its context line of facts, and its buttons (a link, or a choice with its
// style and confirm dialog).
func cardBlocks(c chat.Card) []any {
	section := func(text string) any {
		return map[string]any{"type": "section", "text": map[string]any{"type": "mrkdwn", "text": text}}
	}
	var out []any
	// Group complete rendered lines where possible, keeping the normal
	// single section for short lists. An unusually long blocker line is
	// clipped; the button still links to the full work in dude.
	sections := func(lines []string) {
		var group string
		for _, line := range lines {
			line = clipCardText(line, cardSectionMax, true)
			if group != "" && utf8.RuneCountInString(group)+1+utf8.RuneCountInString(line) > cardSectionMax {
				out = append(out, section(group))
				group = ""
			}
			if group != "" {
				group += "\n"
			}
			group += line
		}
		if group != "" {
			out = append(out, section(group))
		}
	}
	if c.Header != "" {
		out = append(out, section("*"+clipCardText(mrkdwnEscape(c.Header), cardSectionMax-2, true)+"*"))
	}
	if body := strings.TrimSpace(c.Body); body != "" {
		out = append(out, section(clipCardText(markdownToMrkdwn(body), cardSectionMax, true)))
	}
	if len(c.List) > 0 {
		var lines []string
		if c.ListHeading != "" {
			lines = append(lines, "*"+mrkdwnEscape(c.ListHeading)+"*")
		}
		for _, item := range c.List {
			lines = append(lines, "• "+mrkdwnEscape(item))
		}
		if c.More > 0 {
			lines = append(lines, fmt.Sprintf("_+%d more_", c.More))
		}
		sections(lines)
	}
	if len(c.Lines) > 0 {
		lines := make([]string, len(c.Lines))
		for i, l := range c.Lines {
			lines[i] = mrkdwnEscape(l)
		}
		sections(lines)
	}
	if c.State != "" {
		out = append(out, section(clipCardText(mrkdwnEscape(c.State), cardSectionMax, true)))
	}
	if len(c.Context) > 0 {
		parts := make([]string, len(c.Context))
		for i, p := range c.Context {
			parts[i] = mrkdwnEscape(p)
		}
		out = append(out, map[string]any{"type": "context", "elements": []any{
			map[string]any{"type": "mrkdwn", "text": clipCardText(strings.Join(parts, " · "), cardSectionMax, true)}}})
	}
	var buttons []any
	for _, b := range c.Buttons {
		// Never truncate an action's identity, credential, or destination.
		if len(buttons) == 25 {
			break
		}
		if b.ID == "" || b.Label == "" || utf8.RuneCountInString(b.ID) > 255 ||
			utf8.RuneCountInString(b.URL) > 3000 || utf8.RuneCountInString(b.Value) > 2000 {
			continue
		}
		btn := map[string]any{"type": "button", "action_id": b.ID, "text": plain(clipCardText(b.Label, 75, false))}
		if b.URL != "" {
			btn["url"] = b.URL
		}
		if b.Value != "" {
			btn["value"] = b.Value
		}
		if b.Style != "" {
			btn["style"] = b.Style
		}
		if f := b.Confirm; f != nil {
			confirm := map[string]any{"title": plain(clipCardText(f.Title, 100, false)), "text": plain(clipCardText(f.Text, 300, false)),
				"confirm": plain(clipCardText(f.Yes, 30, false)), "deny": plain(clipCardText(f.No, 30, false))}
			if b.Style == "danger" {
				confirm["style"] = "danger"
			}
			btn["confirm"] = confirm
		}
		buttons = append(buttons, btn)
	}
	if len(buttons) > 0 {
		out = append(out, map[string]any{"type": "actions", "block_id": "card", "elements": buttons})
	}
	if len(out) == 0 {
		out = append(out, section(" "))
	}
	return out
}

func plain(text string) map[string]any { return map[string]any{"type": "plain_text", "text": text} }

var (
	mdLink    = regexp.MustCompile(`\[([^\]\n]+)\]\((https?://[^)\s]+)\)`)
	mdHeading = regexp.MustCompile(`(?m)^#{1,6}[ \t]+(.+?)[ \t]*#*[ \t]*$`)
	mdBullet  = regexp.MustCompile(`(?m)^([ \t]*)[-*+][ \t]+`)
	mdBold    = regexp.MustCompile(`\*\*([^*\n]+)\*\*|__([^_\n]+)__`)
	mdItalic  = regexp.MustCompile(`(^|[^\w*])\*([^*\n]+)\*`)
	mdStrike  = regexp.MustCompile(`~~([^~\n]+)~~`)
)

// markdownToMrkdwn is Markdown as Slack's mrkdwn, its words escaped as
// mrkdwnEscape escapes them: a link [label](url) as <url|label>, a heading
// and **bold** as *bold*, *italic* as _italic_, ~~strike~~ as ~strike~, a
// list item's marker as a bullet. Code spans and blocks read the same in both.
func markdownToMrkdwn(md string) string {
	s := mrkdwnEscape(md)
	// Placeholders keep what was converted from being read again.
	const bold = "\x00"
	s = mdLink.ReplaceAllStringFunc(s, func(m string) string {
		g := mdLink.FindStringSubmatch(m)
		return "<" + g[2] + "|" + strings.ReplaceAll(g[1], "|", "¦") + ">"
	})
	s = mdHeading.ReplaceAllString(s, bold+"$1"+bold)
	s = mdBullet.ReplaceAllString(s, "$1• ")
	s = mdBold.ReplaceAllString(s, bold+"$1$2"+bold)
	s = mdItalic.ReplaceAllString(s, "${1}_${2}_")
	s = mdStrike.ReplaceAllString(s, "~$1~")
	return strings.ReplaceAll(s, bold, "*")
}
