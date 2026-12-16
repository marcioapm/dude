package slack

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/marciomartins/dude/orchestrator/internal/chat"
)

// cardBlocks is a card as Block Kit: its bold header, its body (Markdown
// as mrkdwn), its titled list with "+N more", its plain lines, its state,
// its context line of facts, and its buttons (a link, or a choice with its
// style and confirm dialog).
func cardBlocks(c chat.Card) []any {
	section := func(text string) any {
		return map[string]any{"type": "section", "text": map[string]any{"type": "mrkdwn", "text": text}}
	}
	var out []any
	if c.Header != "" {
		out = append(out, section("*"+mrkdwnEscape(c.Header)+"*"))
	}
	if body := strings.TrimSpace(c.Body); body != "" {
		out = append(out, section(markdownToMrkdwn(body)))
	}
	if len(c.List) > 0 {
		var b strings.Builder
		if c.ListHeading != "" {
			b.WriteString("*" + mrkdwnEscape(c.ListHeading) + "*\n")
		}
		for _, item := range c.List {
			b.WriteString("• " + mrkdwnEscape(item) + "\n")
		}
		if c.More > 0 {
			fmt.Fprintf(&b, "_+%d more_\n", c.More)
		}
		out = append(out, section(strings.TrimRight(b.String(), "\n")))
	}
	if len(c.Lines) > 0 {
		lines := make([]string, len(c.Lines))
		for i, l := range c.Lines {
			lines[i] = mrkdwnEscape(l)
		}
		out = append(out, section(strings.Join(lines, "\n")))
	}
	if c.State != "" {
		out = append(out, section(mrkdwnEscape(c.State)))
	}
	if len(c.Context) > 0 {
		parts := make([]string, len(c.Context))
		for i, p := range c.Context {
			parts[i] = mrkdwnEscape(p)
		}
		out = append(out, map[string]any{"type": "context", "elements": []any{
			map[string]any{"type": "mrkdwn", "text": strings.Join(parts, " · ")}}})
	}
	var buttons []any
	for _, b := range c.Buttons {
		btn := map[string]any{"type": "button", "action_id": b.ID, "text": map[string]any{"type": "plain_text", "text": b.Label}}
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
			confirm := map[string]any{"title": plain(f.Title), "text": plain(f.Text), "confirm": plain(f.Yes), "deny": plain(f.No)}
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
