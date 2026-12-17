package slack_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/marciomartins/dude/orchestrator/internal/chat"
)

// postedCard posts c as a reply and is its blocks as Slack got them.
func postedCard(t *testing.T, c chat.Card) []map[string]any {
	t.Helper()
	fake, p, inst := world(t)
	root := fake.Post("C1", "", "U1", "@dude file it")
	if _, err := p.PostReply(context.Background(), inst, "C1", root, chat.Reply{Text: "Filed ABS-1 x in Backlog", Card: &c}); err != nil {
		t.Fatal(err)
	}
	var blocks []map[string]any
	if err := json.Unmarshal(fake.BotMessages()[0].Blocks, &blocks); err != nil {
		t.Fatal(err)
	}
	return blocks
}

func textOf(b map[string]any) string {
	if t, ok := b["text"].(map[string]any); ok {
		return t["text"].(string)
	}
	return ""
}

// A task card is a bold header, its goal as mrkdwn, "Done when" with the
// criteria bulleted and "+N more", a context line of facts, and its
// buttons: Start (primary), Edit in dude (a link) and Discard (danger,
// with a confirm dialog). What the card says is escaped once.
func TestACardIsHeaderBodyCriteriaContextAndButtons(t *testing.T) {
	blocks := postedCard(t, chat.Card{
		Header:      "ABS-58 · Filter <rows> & more",
		Body:        "## Why\nPeople **need** to [filter](https://x.example/a) the *list*.\n- one\n- two <!here>",
		ListHeading: "Done when",
		List:        []string{"rows filter by name", "a <b> & c"},
		More:        3,
		Context:     []string{"ABS Abs", "Epic: Lists", "Owner: Márcia", "Backlog", "routed 92% sure"},
		Buttons: []chat.CardButton{
			{ID: "card_start", Label: "Start", Value: "card:start:chr_1", Style: "primary"},
			{ID: "card_edit", Label: "Edit in dude", URL: "https://dude.example.com/#/o/acme/task/t1"},
			{ID: "card_discard", Label: "Discard", Value: "card:discard:chr_1", Style: "danger",
				Confirm: &chat.Confirm{Title: "Discard ABS-58?", Text: "Closed as Won't do.", Yes: "Discard", No: "Cancel"}},
		},
	})
	if len(blocks) != 5 {
		t.Fatalf("%d blocks: %v", len(blocks), blocks)
	}
	if got := textOf(blocks[0]); got != "*ABS-58 · Filter &lt;rows&gt; &amp; more*" {
		t.Errorf("header %q", got)
	}
	if got := textOf(blocks[1]); got != "*Why*\nPeople *need* to <https://x.example/a|filter> the _list_.\n• one\n• two &lt;!here&gt;" {
		t.Errorf("body %q", got)
	}
	if got := textOf(blocks[2]); got != "*Done when*\n• rows filter by name\n• a &lt;b&gt; &amp; c\n_+3 more_" {
		t.Errorf("criteria %q", got)
	}
	ctx := blocks[3]["elements"].([]any)[0].(map[string]any)["text"]
	if blocks[3]["type"] != "context" || ctx != "ABS Abs · Epic: Lists · Owner: Márcia · Backlog · routed 92% sure" {
		t.Errorf("context %v", blocks[3])
	}
	buttons := blocks[4]["elements"].([]any)
	if blocks[4]["type"] != "actions" || len(buttons) != 3 {
		t.Fatalf("buttons %v", blocks[4])
	}
	start, edit, discard := buttons[0].(map[string]any), buttons[1].(map[string]any), buttons[2].(map[string]any)
	if start["action_id"] != "card_start" || start["value"] != "card:start:chr_1" || start["style"] != "primary" || start["url"] != nil {
		t.Errorf("start %v", start)
	}
	if edit["url"] != "https://dude.example.com/#/o/acme/task/t1" || edit["value"] != nil || edit["style"] != nil {
		t.Errorf("edit %v", edit)
	}
	confirm, _ := discard["confirm"].(map[string]any)
	if discard["style"] != "danger" || discard["value"] != "card:discard:chr_1" || confirm == nil ||
		confirm["title"].(map[string]any)["text"] != "Discard ABS-58?" || confirm["confirm"].(map[string]any)["text"] != "Discard" ||
		confirm["deny"].(map[string]any)["text"] != "Cancel" || confirm["style"] != "danger" {
		t.Errorf("discard %v", discard)
	}
}

// An epic card's task lines are plain lines, escaped; a started card's
// state line stands where its facts were.
func TestACardsLinesAndStateAreEscapedLines(t *testing.T) {
	blocks := postedCard(t, chat.Card{Header: "ABS › Lists · 2 tasks", Lines: []string{"ABS-1 A <b> — ready to start", "ABS-2 B — after ABS-1"},
		State: "▶ Started by Márcia · 14:05 UTC", Buttons: []chat.CardButton{{ID: "card_open", Label: "Open in dude", URL: "https://x/e"}}})
	if len(blocks) != 4 {
		t.Fatalf("%d blocks: %v", len(blocks), blocks)
	}
	if got := textOf(blocks[1]); got != "ABS-1 A &lt;b&gt; — ready to start\nABS-2 B — after ABS-1" {
		t.Errorf("lines %q", got)
	}
	if got := textOf(blocks[2]); got != "▶ Started by Márcia · 14:05 UTC" {
		t.Errorf("state %q", got)
	}
	if b := blocks[3]["elements"].([]any)[0].(map[string]any); b["url"] != "https://x/e" {
		t.Errorf("open %v", b)
	}
}

// A card with only its state (discarded) is that one line, no buttons;
// chat.update replaces a card with it.
func TestACardUpdatesToOneLine(t *testing.T) {
	fake, p, inst := world(t)
	ctx := context.Background()
	root := fake.Post("C1", "", "U1", "@dude file it")
	card := &chat.Card{Header: "ABS-1 · x", Buttons: []chat.CardButton{{ID: "card_start", Label: "Start", Value: "card:start:r"}}}
	ts, err := p.PostReply(ctx, inst, "C1", root, chat.Reply{Text: "Filed", Card: card})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.UpdateReply(ctx, inst, "C1", ts, chat.Reply{Text: "Discarded by Márcia", Card: &chat.Card{State: "Discarded by Márcia"}}); err != nil {
		t.Fatal(err)
	}
	u := fake.Updates()
	if len(u) != 1 || u[0].Text != "Discarded by Márcia" || strings.Contains(string(u[0].Blocks), "actions") ||
		!strings.Contains(string(u[0].Blocks), "Discarded by Márcia") {
		t.Fatalf("updates %+v", u)
	}
}

// A line whose escaping alone takes it past a section's limit is clipped
// on its escaped text, never inside an entity: within the limit, its last
// whole entity kept and a partial one dropped before the ellipsis.
func TestACardLineClipsOnItsEscapedTextAndKeepsEntitiesWhole(t *testing.T) {
	const limit = 3000
	for _, tc := range []struct {
		name, line, suffix string
	}{
		// 601 runes, 3005 once escaped: clipped after the 599th whole &amp;.
		{"ampersands", strings.Repeat("&", 601), "&amp;…"},
		// limit-3 runes ending in &: its &amp; would end past the limit.
		{"trailing ampersand", strings.Repeat("x", limit-4) + "&", "x…"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			blocks := postedCard(t, chat.Card{Lines: []string{tc.line}})
			got := textOf(blocks[0])
			if n := utf8.RuneCountInString(got); n > limit {
				t.Fatalf("%d runes, over %d", n, limit)
			}
			if !strings.HasSuffix(got, tc.suffix) {
				t.Errorf("ends %q, not %q", got[max(0, len(got)-12):], tc.suffix)
			}
			body := strings.TrimSuffix(got, "…")
			if strings.Count(body, "&") != strings.Count(body, "&amp;") {
				t.Errorf("a partial entity in %q", got[max(0, len(got)-12):])
			}
		})
	}
}
