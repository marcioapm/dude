package chat_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/marciomartins/dude/orchestrator/internal/chat"
	"github.com/marciomartins/dude/orchestrator/internal/db"
	"github.com/marciomartins/dude/orchestrator/internal/delivery"
	"github.com/marciomartins/dude/orchestrator/internal/fakeslack"
)

// card is a task or epic dude filed from a mention, with its card.
type card struct {
	subject, request, root, ts string
}

// filedTask is a task routed from name's mention in #support, filed with
// three criteria and the given goal: its card.
func (w *world) filedTask(name, goal string, criteria ...string) card {
	w.t.Helper()
	w.model.queue(answer(map[string]any{"route": "task", "confidence": 0.92, "reasoning": "r", "project": "BIL", "epic": "Exports",
		"title": "Fix the export timeout", "goal": goal, "criteria": criteria}))
	root := w.mention(name, "C1", "", "please fix the export timeout")
	return w.cardOf(root, "task")
}

// cardOf is the card dude posted in the thread at root for what it made.
func (w *world) cardOf(root, kind string) card {
	w.t.Helper()
	c := card{root: root}
	if err := w.owner.QueryRow(w.ctx, `SELECT id, result_id, COALESCE(question_message_id, '') FROM chat_requests
		WHERE organization_id = $1 AND thread_id = $2 AND result_kind = $3`, w.org, root, kind).Scan(&c.request, &c.subject, &c.ts); err != nil {
		w.t.Fatal(err)
	}
	if c.ts == "" {
		w.t.Fatal("the card's message was not kept")
	}
	return c
}

// press is name pressing the card's button verb.
func (w *world) press(name string, c card, verb string) {
	w.t.Helper()
	w.click(name, "C1", c.ts, c.root, "card:"+verb+":"+c.request)
}

// cardMessage is the card's message as Slack shows it now.
func (w *world) cardMessage(c card) fakeslack.Message {
	w.t.Helper()
	for _, m := range w.fake.BotMessages() {
		if m.TS == c.ts {
			return m
		}
	}
	w.t.Fatalf("no message %s", c.ts)
	return fakeslack.Message{}
}

// buttons are the card's buttons now, by action id: their value or URL.
func (w *world) buttons(c card) map[string]string {
	w.t.Helper()
	var blocks []map[string]any
	_ = json.Unmarshal(w.cardMessage(c).Blocks, &blocks)
	out := map[string]string{}
	for _, b := range blocks {
		if b["type"] != "actions" {
			continue
		}
		for _, e := range b["elements"].([]any) {
			btn := e.(map[string]any)
			v, _ := btn["value"].(string)
			if u, ok := btn["url"].(string); ok {
				v = u
			}
			out[btn["action_id"].(string)] = v
		}
	}
	return out
}

func (w *world) deliveries(task string) int {
	w.t.Helper()
	return w.count(`SELECT count(*) FROM workflow_runs WHERE task_id = $1`, task)
}

func (w *world) ephemeralsTo(name string) []string {
	var out []string
	for _, e := range w.fake.Ephemerals() {
		if e.User == w.people[name][1] {
			out = append(out, e.Text)
		}
	}
	return out
}

// A task routed from Slack is answered with its card: the key and title,
// the goal (clipped, without the thread quoted under it), "Done when" with
// at most five criteria and "+N more", its project, epic, owner, Backlog
// and how sure the routing was, and Start, Edit in dude and Discard.
func TestChatTaskCardSaysWhatWasFiledWithItsButtons(t *testing.T) {
	w := setup(t)
	long := strings.Repeat("Exports time out on large accounts. ", 40)
	c := w.filedTask("Eli", long, "a", "b", "c", "d", "e", "f", "g")
	m := w.cardMessage(c)
	if m.ThreadTS != c.root || m.Text != "Filed BIL-1 Fix the export timeout in Backlog" {
		t.Fatalf("card %+v", m)
	}
	var blocks []map[string]any
	_ = json.Unmarshal(m.Blocks, &blocks)
	text := func(i int) string { return blocks[i]["text"].(map[string]any)["text"].(string) }
	if len(blocks) != 5 || text(0) != "*BIL-1 · Fix the export timeout*" {
		t.Fatalf("blocks %s", m.Blocks)
	}
	if body := text(1); len([]rune(body)) != 600 || !strings.HasSuffix(body, "…") || strings.Contains(body, "From the thread") {
		t.Errorf("goal %q (%d)", body, len([]rune(body)))
	}
	if got := text(2); got != "*Done when*\n• a\n• b\n• c\n• d\n• e\n_+2 more_" {
		t.Errorf("criteria %q", got)
	}
	ctx := blocks[3]["elements"].([]any)[0].(map[string]any)["text"]
	if ctx != "BIL Billing · Epic: Exports · Owner: Eli · Backlog · routed 92% sure" {
		t.Errorf("context %q", ctx)
	}
	b := w.buttons(c)
	if b["card_start"] != "card:start:"+c.request || b["card_discard"] != "card:discard:"+c.request ||
		b["card_edit"] != "https://dude.example.com/#/o/acme/task/"+c.subject || len(b) != 3 {
		t.Errorf("buttons %v", b)
	}
	// ✅ as before: filing is done.
	if r := w.fake.Reactions("C1", c.root); strings.Join(r, ",") != "white_check_mark" {
		t.Errorf("reactions %v", r)
	}
}

func TestChatCardSerializedPayloadBounds(t *testing.T) {
	w := setup(t)
	heavy := strings.Repeat("&<>", 66) + "&&"
	check := func(c card, epic bool) string {
		t.Helper()
		var blocks []map[string]any
		if err := json.Unmarshal(w.cardMessage(c).Blocks, &blocks); err != nil {
			t.Fatal(err)
		}
		var text []string
		checkText := func(v any, max int) string {
			s := v.(map[string]any)["text"].(string)
			if n := len([]rune(s)); n < 1 || n > max {
				t.Errorf("text length %d outside [1,%d]", n, max)
			}
			return s
		}
		if len(blocks) > 50 {
			t.Fatalf("%d blocks", len(blocks))
		}
		for _, b := range blocks {
			switch b["type"] {
			case "section":
				text = append(text, checkText(b["text"], 3000))
			case "context":
				es := b["elements"].([]any)
				if len(es) > 10 {
					t.Errorf("%d context elements", len(es))
				}
				for _, e := range es {
					checkText(e, 3000)
				}
			case "actions":
				es := b["elements"].([]any)
				if len(es) > 25 {
					t.Errorf("%d action elements", len(es))
				}
				for _, e := range es {
					btn := e.(map[string]any)
					checkText(btn["text"], 75)
					for key, max := range map[string]int{"action_id": 255, "value": 2000, "url": 3000} {
						if s, ok := btn[key].(string); ok && len([]rune(s)) > max {
							t.Errorf("%s exceeds %d", key, max)
						}
					}
					if f, ok := btn["confirm"].(map[string]any); ok {
						for key, max := range map[string]int{"title": 100, "text": 300, "confirm": 30, "deny": 30} {
							checkText(f[key], max)
						}
						if epic && (f["title"].(map[string]any)["type"] != "plain_text" || checkText(f["title"], 100) != "Discard this epic?") {
							t.Errorf("epic confirmation: %v", f)
						}
					}
				}
			}
		}
		return strings.Join(text, "\n")
	}
	task := w.filedTask("Eli", strings.Repeat("&", 600), heavy, heavy, heavy, heavy, heavy)
	if got := check(task, false); strings.Count(got, "• &amp;&lt;&gt;") != 5 {
		t.Error("not all five criteria survived escaping")
	}

	tasks := []map[string]any{{"ref": "t1", "title": "Waiting on many tasks", "goal": "g"}}
	title := heavy
	w.model.queue(answer(map[string]any{"route": "epic", "confidence": 0.9, "project": "BIL",
		"new_epic": map[string]any{"title": title, "tasks": tasks}}))
	root := w.mention("Eli", "C1", "", "open an epic")
	epic := w.cardOf(root, "epic")
	// Later relation changes are not limited by the intake's epic task cap.
	w.exec(`INSERT INTO tasks (id, organization_id, project_id, number, title, status)
		SELECT 'wi_card_bound_' || i, $1, $2, i, 'Blocker', 'received' FROM generate_series(1000, 1600) i`, w.org, w.project)
	w.exec(`INSERT INTO task_relations (organization_id, from_task_id, to_task_id, kind, created_by_person)
		SELECT $1, 'wi_card_bound_' || i, t.id, 'blocks', $3 FROM generate_series(1000, 1600) i CROSS JOIN tasks t WHERE t.epic_id = $2`,
		w.org, epic.subject, w.people["Eli"][0])
	if got := check(epic, true); !strings.Contains(got, strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(title)) {
		t.Error("full epic title missing")
	}
	// Start refreshes the same card with the new list of blockers.
	w.press("Eli", epic, "start_epic")
	if got := check(epic, true); !strings.Contains(got, "Waiting on many tasks — starts after BIL-1000") || !strings.Contains(got, "…") {
		t.Error("long epic blocker line lost its useful prefix")
	}
	if w.buttons(epic)["card_open"] == "" {
		t.Error("full epic link missing")
	}
}

// Start by the task's owner starts its delivery as the web's Start does,
// once however often it is pressed, and edits the card in place: who
// started it, when, Open in dude and Stop.
func TestChatTaskCardStartByTheOwnerStartsOnceAndEditsTheCard(t *testing.T) {
	w := setup(t)
	c := w.filedTask("Eli", "Exports time out.", "fast")
	posted := len(w.fake.BotMessages())
	w.press("Eli", c, "start")
	if n := w.deliveries(c.subject); n != 1 {
		t.Fatalf("%d deliveries", n)
	}
	if who := w.one(`SELECT actor_id FROM events WHERE task_id = $1 AND event_type = 'task.decider_changed'`, c.subject); who != w.people["Eli"][0] {
		t.Errorf("started as %q", who)
	}
	m := w.cardMessage(c)
	if !strings.Contains(string(m.Blocks), "▶ Started by Eli · ") || !strings.Contains(string(m.Blocks), " UTC") {
		t.Errorf("card %s", m.Blocks)
	}
	b := w.buttons(c)
	if b["card_stop"] != "card:stop:"+c.request || b["card_open"] != "https://dude.example.com/#/o/acme/task/"+c.subject || len(b) != 2 {
		t.Errorf("buttons %v", b)
	}
	// A double click: nothing starts twice, nothing is said, the card stands.
	updates := len(w.fake.Updates())
	w.press("Eli", c, "start")
	if n := w.deliveries(c.subject); n != 1 || len(w.ephemeralsTo("Eli")) != 0 || len(w.fake.BotMessages()) != posted {
		t.Fatalf("%d deliveries; told %q; %d posts", n, w.ephemeralsTo("Eli"), len(w.fake.BotMessages()))
	}
	if len(w.fake.Updates()) != updates+1 || !strings.Contains(string(w.cardMessage(c).Blocks), "Started by Eli") {
		t.Errorf("updates %d", len(w.fake.Updates()))
	}
	// Slack's retry of one click (the same action) is handled once.
	raw, _ := json.Marshal(fakeslack.Click("T1", "C1", c.ts, c.root, "U2", "card:stop:"+c.request))
	body := []byte(url.Values{"payload": {string(raw)}}.Encode())
	for range 2 {
		req, _ := fakeslack.SignedRequest("http://x/", signingSecret, "application/x-www-form-urlencoded", body, time.Now())
		if _, err := w.svc.Receive(w.ctx, "slack", true, req.Header, body); err != nil {
			t.Fatal(err)
		}
	}
	w.sweep()
	// Its delivery has not moved it yet: Stop's own refusal, once.
	if got := w.ephemeralsTo("Eli"); len(got) != 1 || !strings.Contains(got[0], "only a task in progress can be stopped") {
		t.Errorf("a stop of a task not in progress yet said %q", got)
	}
	if n := w.count(`SELECT count(*) FROM events WHERE task_id = $1 AND event_type = 'task.stopped'`, c.subject); n != 0 {
		t.Errorf("%d stops", n)
	}
}

// An admin may press the owner's buttons; another member is told
// privately only the owner or an admin can, and nothing changes.
func TestChatTaskCardButtonsAreTheOwnersOrAnAdmins(t *testing.T) {
	w := setup(t)
	mine := w.filedTask("Márcia", "Exports time out.")
	for _, verb := range []string{"start", "discard"} {
		w.press("Eli", mine, verb)
	}
	if n := w.deliveries(mine.subject); n != 0 || w.one(`SELECT COALESCE(resolution::text, '') FROM tasks WHERE id = $1`, mine.subject) != "" {
		t.Fatalf("Eli changed Márcia's task: %d deliveries", n)
	}
	if got := w.ephemeralsTo("Eli"); len(got) != 2 || got[0] != "Only Márcia, the owner, or an admin can start this." ||
		got[1] != "Only Márcia, the owner, or an admin can discard this." {
		t.Fatalf("Eli was told %q", got)
	}
	if len(w.fake.Updates()) != 0 {
		t.Errorf("the card was edited: %+v", w.fake.Updates())
	}
	// Márcia is an admin: Eli's task is hers to start.
	elis := w.filedTask("Eli", "Exports time out.")
	w.press("Márcia", elis, "start")
	if n := w.deliveries(elis.subject); n != 1 || !strings.Contains(string(w.cardMessage(elis).Blocks), "Started by Márcia") {
		t.Fatalf("the admin's start: %d deliveries, %s", n, w.cardMessage(elis).Blocks)
	}
	// Someone dude does not know is refused too.
	w.clickAs("U9", "C1", elis.ts, elis.root, "card:stop:"+elis.request)
	if got := w.fake.Ephemerals(); !strings.Contains(got[len(got)-1].Text, "Only Eli, the owner, or an admin can stop this.") {
		t.Errorf("Zed was told %+v", got[len(got)-1])
	}
}

func TestChatCardWithMissingSavedMessageDoesNotAct(t *testing.T) {
	w := setup(t)
	first := w.filedTask("Eli", "First task.")
	second := w.filedTask("Eli", "Second task.")
	w.exec(`UPDATE chat_requests SET question_message_id = NULL WHERE id = $1`, second.request)
	w.press("Eli", second, "start")
	if w.deliveries(second.subject) != 0 || len(w.fake.Updates()) != 0 {
		t.Fatal("an unresolved card changed state or was edited")
	}
	w.exec(`UPDATE chat_requests SET question_message_id = $2 WHERE id = $1`, second.request, second.ts)
	w.press("Eli", second, "start")
	if w.deliveries(second.subject) != 1 || w.deliveries(first.subject) != 0 || w.buttons(first)["card_start"] == "" || w.buttons(second)["card_stop"] == "" {
		t.Fatal("Start did not act on and edit only the second card")
	}
	for _, u := range w.fake.Updates() {
		if u.TS != second.ts {
			t.Fatalf("edited the wrong message: %s", u.TS)
		}
	}
}

// A start the rule refuses (blocked) is said privately in its own words;
// the card is unchanged and the refusal recorded as the web's.
func TestChatTaskCardStartRefusalIsSaidPrivately(t *testing.T) {
	w := setup(t)
	c := w.filedTask("Eli", "Exports time out.")
	blocker := "wi_blocker_" + w.org
	w.exec(`INSERT INTO tasks (id, organization_id, project_id, number, title, status) VALUES ($1, $2, $3, 40, 'Index readings', 'received')`,
		blocker, w.org, w.project)
	w.exec(`INSERT INTO task_relations (organization_id, from_task_id, to_task_id, kind, created_by_person) VALUES ($1, $2, $3, 'blocks', $4)`,
		w.org, blocker, c.subject, w.people["Eli"][0])
	w.press("Eli", c, "start")
	if n := w.deliveries(c.subject); n != 0 {
		t.Fatalf("%d deliveries", n)
	}
	got := w.ephemeralsTo("Eli")
	if len(got) != 1 || !strings.Contains(got[0], "BIL-40") {
		t.Fatalf("Eli was told %q", got)
	}
	if len(w.fake.Updates()) != 0 {
		t.Errorf("the card was edited")
	}
	if n := w.count(`SELECT count(*) FROM events WHERE task_id = $1 AND event_type = 'task.start_refused' AND payload->>'reason' = 'blocked'`,
		c.subject); n != 1 {
		t.Errorf("%d refusals recorded", n)
	}
}

// Discard closes the task as a person's Close does (Won't do), never a
// delete, and the card becomes one line with no buttons; again, nothing.
func TestChatTaskCardDiscardClosesItAndTheCardSaysWho(t *testing.T) {
	w := setup(t)
	c := w.filedTask("Eli", "Exports time out.")
	w.press("Eli", c, "discard")
	w.press("Eli", c, "discard")
	if r := w.one(`SELECT resolution::text || ' ' || status::text || ' ' || closed_by FROM tasks WHERE id = $1`, c.subject); r != "wont_do aborted "+w.people["Eli"][0] {
		t.Fatalf("task %q", r)
	}
	if n := w.count(`SELECT count(*) FROM events WHERE task_id = $1 AND event_type = 'task.closed'`, c.subject); n != 1 {
		t.Errorf("%d closes", n)
	}
	m := w.cardMessage(c)
	if m.Text != "Discarded by Eli" || strings.Contains(string(m.Blocks), "actions") || len(w.ephemeralsTo("Eli")) != 0 {
		t.Fatalf("card %+v; told %q", m, w.ephemeralsTo("Eli"))
	}
	// Start on a discarded card: the start's own refusal, privately.
	w.press("Eli", c, "start")
	if got := w.ephemeralsTo("Eli"); w.deliveries(c.subject) != 0 || len(got) != 0 {
		t.Errorf("a discarded task: told %q", got)
	}
}

// Stop on a started card stops it as the web's Stop does; a refusal
// (nothing in progress) is said privately.
func TestChatTaskCardStopStopsTheTask(t *testing.T) {
	w := setup(t)
	c := w.filedTask("Eli", "Exports time out.")
	w.press("Eli", c, "stop")
	if got := w.ephemeralsTo("Eli"); len(got) != 1 || got[0] != "BIL-1 hasn't started: there is nothing to stop." {
		t.Fatalf("told %q", got)
	}
	w.press("Eli", c, "start")
	w.move(c.subject, "running", "implementing")
	// A stale Discard action cannot close an already started task.
	updates := len(w.fake.Updates())
	w.press("Eli", c, "discard")
	if len(w.fake.Updates()) != updates || w.one(`SELECT COALESCE(resolution::text, '') FROM tasks WHERE id = $1`, c.subject) != "" {
		t.Fatal("Discard changed an already started task")
	}
	w.press("Márcia", c, "stop")
	if s := w.one(`SELECT status::text FROM tasks WHERE id = $1`, c.subject); s != "aborted" {
		t.Fatalf("status %s", s)
	}
	if n := w.count(`SELECT count(*) FROM events WHERE task_id = $1 AND event_type = 'task.stopped' AND actor_id = $2`, c.subject,
		w.people["Márcia"][0]); n != 1 {
		t.Errorf("%d stops recorded", n)
	}
	b := w.buttons(c)
	if _, ok := b["card_stop"]; ok || !strings.Contains(string(w.cardMessage(c).Blocks), "stopped") {
		t.Errorf("card %s", w.cardMessage(c).Blocks)
	}
}

// Started from the web (or the CLI, or by itself once unblocked): its
// started notice edits the card instead of posting in the thread.
func TestChatTaskCardStartedElsewhereIsEditedNotRepliedTo(t *testing.T) {
	w := setup(t)
	c := w.filedTask("Eli", "Exports time out.")
	posted := len(w.fake.BotMessages())
	if err := w.svc.DB.InOrg(w.ctx, w.org, func(tx pgx.Tx) error {
		_, err := delivery.StartTx(w.ctx, tx, w.svc.Starter, delivery.StartInput{Org: w.org, TaskID: c.subject, How: delivery.HowDeliver,
			Writer: delivery.Writer{ActorType: "person", ActorID: w.people["Márcia"][0], Person: w.people["Márcia"][0]}})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	w.move(c.subject, "running", "implementing")
	w.postNotices()
	if len(w.fake.BotMessages()) != posted {
		t.Fatalf("a reply was posted: %q", w.threadNotices("C1", c.root))
	}
	u := w.fake.Updates()
	if len(u) != 1 || u[0].TS != c.ts || !strings.Contains(string(u[0].Blocks), "▶ Started by Márcia") {
		t.Fatalf("updates %+v", u)
	}
	if n := w.count(`SELECT count(*) FROM chat_notices WHERE task_id = $1 AND kind = 'started' AND posted_at IS NOT NULL AND message_id = $2`,
		c.subject, c.ts); n != 1 {
		t.Errorf("the notice is not settled on the card")
	}
	// Its later notices are replies, as before.
	w.prOpened(c.subject)
	w.postNotices()
	if got := w.fake.BotMessages(); len(got) != posted+1 || got[posted].Text != "Opened a pull request for BIL-1 Fix the export timeout." {
		t.Errorf("the thread got %+v", got)
	}
}

// A card Slack no longer has (deleted) is given up quietly; a transient
// failure is tried again with the notices' backoff.
func TestChatTaskCardEditRetriesTransientlyAndGivesUpOnAGoneCard(t *testing.T) {
	w := setup(t)
	c := w.filedTask("Eli", "Exports time out.")
	w.move(c.subject, "running", "implementing")
	w.fake.FailNext("chat.update", "ratelimited")
	w.postNotices()
	if n := w.count(`SELECT count(*) FROM chat_notices WHERE task_id = $1 AND attempts = 1 AND posted_at IS NULL AND gave_up_at IS NULL
		AND next_attempt_at > now()`, c.subject); n != 1 {
		t.Fatalf("not waiting to try again")
	}
	w.exec(`UPDATE chat_notices SET next_attempt_at = now() WHERE task_id = $1`, c.subject)
	w.fake.FailNext("chat.update", "message_not_found")
	w.postNotices()
	if n := w.count(`SELECT count(*) FROM chat_notices WHERE task_id = $1 AND gave_up_at IS NOT NULL AND last_error LIKE '%message_not_found%'`,
		c.subject); n != 1 {
		t.Fatalf("not given up")
	}
	if n := w.count(`SELECT count(*) FROM events WHERE task_id = $1 AND payload->>'about' = 'thread_notice_failed'`, c.subject); n != 0 ||
		len(w.threadNotices("C1", c.root)) != 0 {
		t.Errorf("a gone card was not let be quietly")
	}
}

func TestChatTaskCardPendingPostConvergesWithoutStartedReply(t *testing.T) {
	w := setup(t)
	task, root, _ := w.unpostedCardTask("ratelimited")
	w.postNotices()
	if len(w.fake.BotMessages()) != 0 || len(w.fake.Updates()) != 0 ||
		w.count(`SELECT count(*) FROM chat_notices WHERE task_id = $1 AND attempts = 0 AND posted_at IS NULL AND next_attempt_at > now()`, task) != 1 {
		t.Fatal("pending card was treated as a plain reply")
	}
	w.due()
	w.once()
	c := w.cardOf(root, "task")
	w.exec(`UPDATE chat_notices SET next_attempt_at = now() WHERE task_id = $1`, task)
	w.postNotices()
	if got := w.fake.BotMessages(); len(got) != 1 || got[0].TS != c.ts || !strings.Contains(string(got[0].Blocks), "▶ Started by Márcia") {
		t.Fatalf("card did not converge: %+v", got)
	}
}

// unpostedCardTask is a task filed from Eli's mention whose card post
// failed once with code, then started from outside Slack (the web) and
// moved to running: its task, root and request.
func (w *world) unpostedCardTask(code string) (task, root, request string) {
	w.t.Helper()
	w.model.queue(answer(map[string]any{"route": "task", "confidence": 0.92, "reasoning": "r", "project": "BIL", "epic": "Exports",
		"title": "Fix the export timeout", "goal": "g"}))
	w.fake.FailNext("chat.postMessage", code)
	root, _ = w.receive("Eli", "C1", "", "please fix the export timeout")
	w.once()
	if err := w.owner.QueryRow(w.ctx, `SELECT id, result_id FROM chat_requests WHERE thread_id = $1 AND question_message_id IS NULL`, root).
		Scan(&request, &task); err != nil {
		w.t.Fatal(err)
	}
	if err := w.svc.DB.InOrg(w.ctx, w.org, func(tx pgx.Tx) error {
		_, err := delivery.StartTx(w.ctx, tx, w.svc.Starter, delivery.StartInput{Org: w.org, TaskID: task, How: delivery.HowDeliver,
			Writer: delivery.Writer{ActorType: "person", ActorID: w.people["Márcia"][0], Person: w.people["Márcia"][0]}})
		return err
	}); err != nil {
		w.t.Fatal(err)
	}
	w.move(task, "running", "implementing")
	return task, root, request
}

// A card post still retrying holds the started notice back, but only for
// the notice window: past it the notice is posted as a plain reply even
// though the card was never posted.
func TestChatTaskCardExpiredPendingPostFallsBack(t *testing.T) {
	w := setup(t)
	task, root, request := w.unpostedCardTask("ratelimited")
	pending := func() bool {
		return w.count(`SELECT count(*) FROM chat_requests WHERE id = $1 AND question_message_id IS NULL AND replied_at IS NULL
			AND EXISTS (SELECT 1 FROM jsonb_array_elements(effects) e WHERE e->>'kind' = 'reply' AND e ? 'card'
			  AND e->>'done' IS DISTINCT FROM 'true')`, request) == 1
	}
	if !pending() {
		t.Fatal("the card post is not pending")
	}
	// Fresh: the notice waits for the card, without spending an attempt.
	w.postNotices()
	if got := w.threadNotices("C1", root); len(got) != 0 {
		t.Fatalf("a fresh notice did not wait: %q", got)
	}
	if n := w.count(`SELECT count(*) FROM chat_notices WHERE task_id = $1 AND kind = 'started' AND attempts = 0 AND posted_at IS NULL
		AND gave_up_at IS NULL AND next_attempt_at > now()`, task); n != 1 {
		t.Fatal("the fresh notice is not waiting")
	}
	// Past the notice window, the card post still unfinished: a plain reply.
	w.exec(`UPDATE chat_notices SET created_at = now() - interval '7 hours', next_attempt_at = now() WHERE task_id = $1`, task)
	w.postNotices()
	if got := w.threadNotices("C1", root); len(got) != 1 || got[0] != "Started BIL-1 Fix the export timeout." {
		t.Fatalf("fallback replies: %q", got)
	}
	if !pending() {
		t.Error("the card post was finished meanwhile")
	}
	if n := w.count(`SELECT count(*) FROM chat_notices WHERE task_id = $1 AND kind = 'started' AND posted_at IS NOT NULL`, task); n != 1 {
		t.Error("the expired notice is not settled")
	}
}

// A card post Slack refused for good does not hold the started notice:
// it is posted as a plain reply at once.
func TestChatTaskCardFailedPostFallsBack(t *testing.T) {
	w := setup(t)
	task, root, request := w.unpostedCardTask("invalid_blocks")
	if n := w.count(`SELECT count(*) FROM chat_requests WHERE id = $1 AND question_message_id IS NULL AND replied_at IS NOT NULL
		AND effects->0->>'kind' = 'reply' AND effects->0->>'done' = 'true' AND effects->0->>'failed' LIKE '%invalid_blocks%'`, request); n != 1 {
		t.Fatal("the card post did not fail for good")
	}
	w.postNotices()
	if got := w.threadNotices("C1", root); len(got) != 1 || got[0] != "Started BIL-1 Fix the export timeout." {
		t.Fatalf("fallback replies: %q", got)
	}
	if n := w.count(`SELECT count(*) FROM chat_notices WHERE task_id = $1 AND kind = 'started' AND posted_at IS NOT NULL`, task); n != 1 {
		t.Error("the notice is not settled")
	}
	if u := w.fake.Updates(); len(u) != 0 || w.fake.Calls("chat.update") != 0 {
		t.Errorf("a card edit was attempted: %d calls, %+v", w.fake.Calls("chat.update"), u)
	}
}

func TestChatTaskCardPermanentEditFailureUsesNoticeAudit(t *testing.T) {
	w := setup(t)
	c := w.filedTask("Eli", "Exports time out.")
	w.move(c.subject, "running", "implementing")
	w.fake.FailNext("chat.update", "invalid_blocks")
	w.postNotices()
	if n := w.count(`SELECT count(*) FROM events WHERE task_id = $1 AND payload->>'about' = 'thread_notice_failed'`, c.subject); n != 1 {
		t.Fatalf("%d audit events", n)
	}
}

// filedEpic is an epic routed from name's mention: Measure (ready), then
// Batch and Stream after it.
func (w *world) filedEpic(name string) card {
	w.t.Helper()
	tasks := []map[string]any{
		{"ref": "t1", "title": "Measure export time", "goal": "g", "blocked_by": []string{}},
		{"ref": "t2", "title": "Batch the readings query", "goal": "g", "blocked_by": []string{"t1"}},
		{"ref": "t3", "title": "Stream the response", "goal": "g", "blocked_by": []string{"t1", "t2"}},
	}
	w.model.queue(answer(map[string]any{"route": "epic", "confidence": 0.88, "reasoning": "r", "project": "BIL",
		"new_epic": map[string]any{"title": "CSV exports", "description": "Make exports **fast**.", "tasks": tasks}}))
	root := w.mention(name, "C1", "", "open an epic for fast CSV exports")
	return w.cardOf(root, "epic")
}

// An epic's card: its project, title and size, its description, a line
// per task (ready, or after what), and Start the epic, Open in dude and
// Discard.
func TestChatEpicCardListsItsTasksInOrder(t *testing.T) {
	w := setup(t)
	c := w.filedEpic("Eli")
	m := w.cardMessage(c)
	for _, want := range []string{"*BIL › CSV exports · 3 tasks*", "Make exports *fast*.",
		"BIL-1 Measure export time — ready to start\nBIL-2 Batch the readings query — after BIL-1\nBIL-3 Stream the response — after BIL-1, BIL-2"} {
		if !strings.Contains(string(m.Blocks), strings.ReplaceAll(want, "\n", `\n`)) {
			t.Errorf("no %q in %s", want, m.Blocks)
		}
	}
	b := w.buttons(c)
	if b["card_start_epic"] != "card:start_epic:"+c.request || b["card_open"] != "https://dude.example.com/#/o/acme/epic/"+c.subject ||
		b["card_discard"] != "card:discard:"+c.request {
		t.Errorf("buttons %v", b)
	}
}

// Start the epic starts every task with no open blocker now and sets the
// rest to start when unblocked, once; the card says so. Another member
// may not.
func TestChatEpicCardStartStartsTheUnblockedAndAutoStartsTheRest(t *testing.T) {
	w := setup(t)
	c := w.filedEpic("Eli")
	w.press("Gus", c, "start_epic")
	w.click("Márcia", "C1", c.ts, c.root, "card:nonsense:"+c.request)
	if n := w.count(`SELECT count(*) FROM workflow_runs WHERE task_id IN (SELECT id FROM tasks WHERE epic_id = $1)`, c.subject); n != 0 {
		t.Fatalf("%d deliveries before the owner pressed", n)
	}
	w.press("Eli", c, "start_epic")
	w.press("Eli", c, "start_epic")
	started := w.one(`SELECT string_agg(t.title, ',' ORDER BY t.number) FROM tasks t WHERE t.epic_id = $1
		AND EXISTS (SELECT 1 FROM workflow_runs r WHERE r.task_id = t.id)`, c.subject)
	auto := w.one(`SELECT string_agg(t.title || ':' || a.how || ':' || (a.set_by_person = $2)::text, ',' ORDER BY t.number)
		FROM tasks t JOIN task_auto_starts a ON a.task_id = t.id WHERE t.epic_id = $1`, c.subject, w.people["Eli"][0])
	if started != "Measure export time" || auto != "Batch the readings query:deliver:true,Stream the response:deliver:true" {
		t.Fatalf("started %q, set to start %q", started, auto)
	}
	if n := w.count(`SELECT count(*) FROM workflow_runs WHERE task_id IN (SELECT id FROM tasks WHERE epic_id = $1)`, c.subject); n != 1 {
		t.Errorf("%d deliveries", n)
	}
	blocks := string(w.cardMessage(c).Blocks)
	if !strings.Contains(blocks, "▶ Started by Eli") || !strings.Contains(blocks, "BIL-1 Measure export time — started") ||
		!strings.Contains(blocks, "BIL-2 Batch the readings query — starts after BIL-1") || strings.Contains(blocks, "card:start_epic") {
		t.Errorf("card %s", blocks)
	}
	if got := w.ephemeralsTo("Eli"); len(got) != 0 {
		t.Errorf("Eli was told %q", got)
	}
}

func TestChatEpicStartReplacesTalkButKeepsDeliver(t *testing.T) {
	w := setup(t)
	c := w.filedEpic("Eli")
	w.exec(`INSERT INTO task_auto_starts (task_id, organization_id, how, set_by_person)
		SELECT id, organization_id, CASE WHEN number = 2 THEN 'deliver' ELSE 'talk' END, $2
		FROM tasks WHERE epic_id = $1 AND number IN (2, 3)`, c.subject, w.people["Eli"][0])
	generation := func(number int) string {
		return w.one(`SELECT a.generation::text FROM task_auto_starts a JOIN tasks t ON t.id = a.task_id WHERE t.epic_id = $1 AND number = $2`, c.subject, number)
	}
	keep, replace := generation(2), generation(3)
	w.press("Gus", c, "start_epic")
	if generation(2) != keep || generation(3) != replace || len(w.fake.Updates()) != 0 ||
		w.count(`SELECT count(*) FROM workflow_runs r JOIN tasks t ON t.id = r.task_id WHERE t.epic_id = $1`, c.subject) != 0 {
		t.Fatal("non-owner changed the epic")
	}
	w.press("Márcia", c, "start_epic")
	if generation(2) != keep || generation(3) == replace ||
		w.count(`SELECT count(*) FROM task_auto_starts a JOIN tasks t ON t.id = a.task_id
			WHERE t.epic_id = $1 AND a.how = 'deliver' AND a.set_by_person = $2 AND t.number = 3`, c.subject, w.people["Márcia"][0]) != 1 ||
		w.count(`SELECT count(*) FROM workflow_runs r JOIN tasks t ON t.id = r.task_id WHERE t.epic_id = $1 AND number = 1`, c.subject) != 1 {
		t.Fatal("admin Start should keep Deliver, replace Talk, and start the ready task")
	}
}

func TestChatEpicStartRollsBackOnUnstartableDependent(t *testing.T) {
	w := setup(t)
	c := w.filedEpic("Eli")
	w.exec(`INSERT INTO tasks (id, organization_id, project_id, number, title, status) VALUES ('wi_never', $1, $2, 40, 'Never merges', 'done')`, w.org, w.project)
	w.exec(`INSERT INTO task_relations (organization_id, from_task_id, to_task_id, kind, created_by_person)
		SELECT $1, 'wi_never', id, 'blocks', $3 FROM tasks WHERE epic_id = $2 AND number = 3`, w.org, c.subject, w.people["Eli"][0])
	w.press("Eli", c, "start_epic")
	if got := w.ephemeralsTo("Eli"); len(got) != 1 || !strings.Contains(got[0], "BIL-40") {
		t.Fatalf("expected blocker refusal, got %q", got)
	}
	if n := w.count(`SELECT count(*) FROM tasks t WHERE t.epic_id = $1 AND (
		EXISTS (SELECT 1 FROM workflow_runs r WHERE r.task_id = t.id) OR
		EXISTS (SELECT 1 FROM task_auto_starts a WHERE a.task_id = t.id) OR
		EXISTS (SELECT 1 FROM events e WHERE e.task_id = t.id AND event_type IN ('task.auto_start_set', 'task.decider_changed')))`, c.subject); n != 0 || len(w.fake.Updates()) != 0 {
		t.Fatalf("refusal left changes to %d tasks or edited the card", n)
	}
}

// Discard on an epic's card closes each task not started as Won't do.
func TestChatEpicCardDiscardClosesItsTasks(t *testing.T) {
	w := setup(t)
	c := w.filedEpic("Márcia")
	w.press("Eli", c, "discard")
	if n := w.count(`SELECT count(*) FROM tasks WHERE epic_id = $1 AND resolution IS NOT NULL`, c.subject); n != 0 {
		t.Fatalf("another member closed %d", n)
	}
	if got := w.ephemeralsTo("Eli"); len(got) != 1 || got[0] != "Only Márcia, the owner, or an admin can discard this." || len(w.fake.Updates()) != 0 {
		t.Errorf("Eli was told %q; %d card edits", got, len(w.fake.Updates()))
	}
	w.press("Márcia", c, "discard")
	if n := w.count(`SELECT count(*) FROM tasks WHERE epic_id = $1 AND resolution = 'wont_do' AND status = 'aborted'`, c.subject); n != 3 {
		t.Fatalf("%d closed", n)
	}
	if n := w.count(`SELECT count(*) FROM events e JOIN tasks t ON t.id = e.task_id WHERE t.epic_id = $1 AND e.event_type = 'task.closed'
		AND e.actor_id = $2`, c.subject, w.people["Márcia"][0]); n != 3 {
		t.Errorf("%d task.closed events", n)
	}
	if m := w.cardMessage(c); m.Text != "Discarded by Márcia" || strings.Contains(string(m.Blocks), "actions") {
		t.Errorf("card %+v", m)
	}
	if got := w.ephemeralsTo("Márcia"); len(got) != 0 {
		t.Errorf("Márcia was told %q", got)
	}
}

// epicTask is the id of the epic's task numbered n.
func (w *world) epicTask(c card, n int) string {
	w.t.Helper()
	return w.one(`SELECT id FROM tasks WHERE epic_id = $1 AND number = $2`, c.subject, n)
}

// Discard closes each task in its own transaction: one that started
// between the click and its close is said, once, in its refusal's words;
// the others are closed, and the card shows where each stands.
func TestChatEpicCardDiscardSaysWhatItCouldNotClose(t *testing.T) {
	w := setup(t)
	c := w.filedEpic("Márcia")
	second := w.epicTask(c, 2)
	w.svc.SetBeforeDiscard(func(ctx context.Context, task string) error {
		if task != second {
			return nil
		}
		return w.svc.DB.InOrg(ctx, w.org, func(tx pgx.Tx) error {
			_, err := delivery.SetTaskStatusTx(ctx, tx, w.org, w.project, task, "", "running", "implementing")
			return err
		})
	})
	w.press("Márcia", c, "discard")
	if r := w.one(`SELECT string_agg(number || ':' || status::text || ':' || COALESCE(resolution::text, ''), ',' ORDER BY number)
		FROM tasks WHERE epic_id = $1`, c.subject); r != "1:aborted:wont_do,2:running:,3:aborted:wont_do" {
		t.Fatalf("tasks %s", r)
	}
	if r := w.one(`SELECT string_agg(t.number::text, ',' ORDER BY t.number) FROM events e JOIN tasks t ON t.id = e.task_id
		WHERE t.epic_id = $1 AND e.event_type = 'task.closed'`, c.subject); r != "1,3" {
		t.Errorf("task.closed on %q", r)
	}
	want := "Discarded 2 of 3. Couldn't discard BIL-2: it has started, so Stop it instead or close it in dude."
	if got := w.ephemeralsTo("Márcia"); len(got) != 1 || got[0] != want {
		t.Errorf("Márcia was told %q", got)
	}
	blocks := string(w.cardMessage(c).Blocks)
	for _, line := range []string{"BIL-1 Measure export time — closed", "BIL-2 Batch the readings query — started", "BIL-3 Stream the response — closed"} {
		if !strings.Contains(blocks, line) {
			t.Errorf("no %q in %s", line, blocks)
		}
	}
	if b := w.buttons(c); b["card_discard"] != "" || b["card_start_epic"] != "" || b["card_open"] == "" {
		t.Errorf("buttons %v", b)
	}
}

// beforeSecond runs fn (on the owner's connection) before the epic's
// Discard closes its second task, and only then.
func (w *world) beforeSecond(c card, fn func(ctx context.Context) error) {
	second := w.epicTask(c, 2)
	w.svc.SetBeforeDiscard(func(ctx context.Context, task string) error {
		if task != second {
			return nil
		}
		return fn(ctx)
	})
}

// epicTasks is each of the epic's tasks as number:status:resolution.
func (w *world) epicTasks(c card) string {
	w.t.Helper()
	return w.one(`SELECT string_agg(number || ':' || status::text || ':' || COALESCE(resolution::text, ''), ',' ORDER BY number)
		FROM tasks WHERE epic_id = $1`, c.subject)
}

// discardRefused checks the epic's tasks ended as want (number:status:
// resolution) and name was told once, in said.
func (w *world) discardRefused(c card, name, want, said string) {
	w.t.Helper()
	if r := w.epicTasks(c); r != want {
		w.t.Fatalf("tasks %s, want %s", r, want)
	}
	if got := w.ephemeralsTo(name); len(got) != 1 || got[0] != said {
		w.t.Errorf("%s was told %q", name, got)
	}
}

// Discard checks each task again in its own transaction: one given to
// someone else meanwhile is not the clicker's to close.
func TestChatEpicCardDiscardRefusesATaskReassignedMeanwhile(t *testing.T) {
	w := setup(t)
	c := w.filedEpic("Márcia")
	w.exec(`UPDATE people SET role = 'member' WHERE id = $1`, w.people["Márcia"][0])
	before := strings.Split(w.epicTasks(c), ",")[1]
	w.beforeSecond(c, func(ctx context.Context) error {
		_, err := w.owner.Exec(ctx, `UPDATE task_people SET person_id = $2 WHERE task_id = $1`, w.epicTask(c, 2), w.people["Eli"][0])
		return err
	})
	w.press("Márcia", c, "discard")
	w.discardRefused(c, "Márcia", "1:aborted:wont_do,"+before+",3:aborted:wont_do",
		"Discarded 2 of 3. Couldn't discard BIL-2: only Eli, the owner, or an admin can discard this.")
}

// An admin who is not the owner, demoted before the second task's close,
// may no longer close what is not theirs: the second and third are left.
func TestChatEpicCardDiscardRefusesAnAdminDemotedMeanwhile(t *testing.T) {
	w := setup(t)
	c := w.filedEpic("Eli")
	before := strings.Split(w.epicTasks(c), ",")
	w.beforeSecond(c, func(ctx context.Context) error {
		_, err := w.owner.Exec(ctx, `UPDATE people SET role = 'member' WHERE id = $1`, w.people["Márcia"][0])
		return err
	})
	w.press("Márcia", c, "discard")
	w.discardRefused(c, "Márcia", "1:aborted:wont_do,"+before[1]+","+before[2],
		"Discarded 1 of 3. Couldn't discard BIL-2: only Eli, the owner, or an admin can discard this; "+
			"BIL-3: only Eli, the owner, or an admin can discard this.")
}

// The owner, removed from the organization before the second task's
// close, owns nothing now (the task has no current owner to name).
func TestChatEpicCardDiscardRefusesAnOwnerRemovedMeanwhile(t *testing.T) {
	w := setup(t)
	c := w.filedEpic("Eli")
	before := strings.Split(w.epicTasks(c), ",")
	w.beforeSecond(c, func(ctx context.Context) error {
		_, err := w.owner.Exec(ctx, `UPDATE people SET removed_at = now() WHERE id = $1`, w.people["Eli"][0])
		return err
	})
	w.press("Eli", c, "discard")
	w.discardRefused(c, "Eli", "1:aborted:wont_do,"+before[1]+","+before[2],
		"Discarded 1 of 3. Couldn't discard BIL-2: only the owner or an admin can discard this; "+
			"BIL-3: only the owner or an admin can discard this.")
}

// A task someone else closed meanwhile is skipped, not refused: nothing is
// said, and the card, every task closed, says who discarded the first.
func TestChatEpicCardDiscardSkipsATaskClosedMeanwhile(t *testing.T) {
	w := setup(t)
	c := w.filedEpic("Márcia")
	w.beforeSecond(c, func(ctx context.Context) error {
		return w.svc.DB.InOrg(ctx, w.org, func(tx pgx.Tx) error {
			_, err := delivery.CloseTx(ctx, tx, w.org, delivery.CloseInput{TaskID: w.epicTask(c, 2), Resolution: delivery.ResolutionWontDo,
				Actor: delivery.Actor{ActorType: "person", ActorID: w.people["Eli"][0], Person: w.people["Eli"][0], Name: "Eli"}})
			return err
		})
	})
	w.press("Márcia", c, "discard")
	if r := w.one(`SELECT string_agg(number || ':' || status::text || ':' || COALESCE(resolution::text, '') || ':' || COALESCE(closed_by, ''), ',' ORDER BY number)
		FROM tasks WHERE epic_id = $1`, c.subject); r != fmt.Sprintf("1:aborted:wont_do:%[1]s,2:aborted:wont_do:%[2]s,3:aborted:wont_do:%[1]s",
		w.people["Márcia"][0], w.people["Eli"][0]) {
		t.Fatalf("tasks %s", r)
	}
	if got := w.fake.Ephemerals(); len(got) != 0 {
		t.Errorf("told %+v", got)
	}
	if m := w.cardMessage(c); m.Text != "Discarded by Márcia" || strings.Contains(string(m.Blocks), "actions") {
		t.Errorf("card %+v", m)
	}
}

// waitSwept is the sweep's error, or the test's failure if it does not
// finish within 30 seconds (a hang, not a slow machine).
func waitSwept(t *testing.T, swept <-chan error) {
	t.Helper()
	select {
	case err := <-swept:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the sweep did not finish in 30s")
	}
}

// A web Close of one of the epic's tasks, holding its locks before the
// org's task_relations lock, while the epic's Discard runs: the Discard
// closed the task before it in a transaction of its own and committed, so
// it waits for the web's holding nothing the web needs. Neither is a
// deadlock victim, and every task ends closed.
func TestChatEpicCardDiscardWaitsForAWebCloseWithoutDeadlock(t *testing.T) {
	w := setup(t)
	c := w.filedEpic("Márcia")
	second := w.epicTask(c, 2)
	conn, err := pgx.Connect(w.ctx, w.owner.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(w.ctx)
	var web pgx.Tx
	swept := make(chan error, 1)
	if err := db.InOrgOn(w.ctx, conn, w.org, func(tx pgx.Tx) error {
		web = tx
		// What CloseTx locks before the task_relations lock (StopAllTx).
		if _, err := delivery.LockLiveWorkTx(w.ctx, tx, second); err != nil {
			return err
		}
		if _, _, err := delivery.LockEscalationTx(w.ctx, tx, second); err != nil {
			return err
		}
		raw, _ := json.Marshal(fakeslack.Click("T1", "C1", c.ts, c.root, w.people["Márcia"][1], "card:discard:"+c.request))
		body := []byte(url.Values{"payload": {string(raw)}}.Encode())
		req, _ := fakeslack.SignedRequest("http://x/", signingSecret, "application/x-www-form-urlencoded", body, time.Now())
		if _, err := w.svc.Receive(w.ctx, "slack", true, req.Header, body); err != nil {
			return err
		}
		go func() {
			_, err := w.svc.Sweep(w.ctx)
			w.svc.Wait()
			swept <- err
		}()
		// The Discard waits on the web's locks.
		deadline := time.Now().Add(10 * time.Second)
		for {
			var n int
			if err := w.owner.QueryRow(w.ctx, `SELECT count(*) FROM pg_stat_activity WHERE $1::int = ANY (pg_blocking_pids(pid))`,
				conn.PgConn().PID()).Scan(&n); err != nil {
				return err
			}
			if n > 0 {
				break
			}
			if time.Now().After(deadline) {
				return fmt.Errorf("the Discard never waited on the web's Close")
			}
			time.Sleep(10 * time.Millisecond)
		}
		if _, err := delivery.CloseTx(w.ctx, web, w.org, delivery.CloseInput{TaskID: second, Resolution: delivery.ResolutionWontDo,
			Actor: delivery.Actor{ActorType: "person", ActorID: w.people["Eli"][0], Person: w.people["Eli"][0], Name: "Eli"}}); err != nil {
			return fmt.Errorf("the web's Close: %w", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	waitSwept(t, swept)
	// Handled at its first attempt: no retry of a deadlock victim.
	if r := w.one(`SELECT string_agg(number || ':' || COALESCE(resolution::text, '') || ':' || COALESCE(closed_by, ''), ',' ORDER BY number)
		FROM tasks WHERE epic_id = $1`, c.subject); r != fmt.Sprintf("1:wont_do:%[1]s,2:wont_do:%[2]s,3:wont_do:%[1]s", w.people["Márcia"][0], w.people["Eli"][0]) {
		t.Fatalf("tasks %s", r)
	}
	if got := w.ephemeralsTo("Márcia"); len(got) != 0 {
		t.Errorf("Márcia was told %q", got)
	}
}

// Start the epic holds a repository's row once it starts a task that took
// over a branch there (HoldBranchTx); a web Start of another of its tasks
// holds that task's delivery and row and then wants the same repository.
// Start the epic locks every task it acts on first, before any such lock:
// it waits for the web's holding no lock the web needs. Neither is a
// deadlock victim, and the epic starts at its first attempt.
func TestChatEpicCardStartWaitsForAWebStartWithoutDeadlock(t *testing.T) {
	w := setup(t)
	c := w.filedEpic("Eli")
	first, second := w.epicTask(c, 1), w.epicTask(c, 2)
	w.exec(`INSERT INTO repositories (id, organization_id, project_id, name, url) VALUES ('repo_epic', $1, $2, 'example', 'https://github.com/acme/example')`,
		w.org, w.project)
	w.exec(`INSERT INTO task_sources (task_id, organization_id, repository_id, kind, head_branch, base_branch, mode)
		VALUES ($1, $2, 'repo_epic', 'branch', 'feature/measure', 'main', 'continue')`, first, w.org)
	conn, err := pgx.Connect(w.ctx, w.owner.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(w.ctx)
	swept := make(chan error, 1)
	if err := db.InOrgOn(w.ctx, conn, w.org, func(tx pgx.Tx) error {
		// A web Start of the second task: its delivery and row (StartTx's
		// order), then, below, its source's repository (HoldBranchTx).
		if _, _, err := delivery.LockEscalationTx(w.ctx, tx, second); err != nil {
			return err
		}
		raw, _ := json.Marshal(fakeslack.Click("T1", "C1", c.ts, c.root, w.people["Eli"][1], "card:start_epic:"+c.request))
		body := []byte(url.Values{"payload": {string(raw)}}.Encode())
		req, _ := fakeslack.SignedRequest("http://x/", signingSecret, "application/x-www-form-urlencoded", body, time.Now())
		if _, err := w.svc.Receive(w.ctx, "slack", true, req.Header, body); err != nil {
			return err
		}
		go func() {
			_, err := w.svc.Sweep(w.ctx)
			w.svc.Wait()
			swept <- err
		}()
		deadline := time.Now().Add(10 * time.Second)
		for {
			var n int
			if err := w.owner.QueryRow(w.ctx, `SELECT count(*) FROM pg_stat_activity WHERE $1::int = ANY (pg_blocking_pids(pid))`,
				conn.PgConn().PID()).Scan(&n); err != nil {
				return err
			}
			if n > 0 {
				break
			}
			if time.Now().After(deadline) {
				return fmt.Errorf("Start the epic never waited on the web's Start")
			}
			time.Sleep(10 * time.Millisecond)
		}
		if _, err := delivery.HolderUnderLockTx(w.ctx, tx, "repo_epic", "feature/other", second, ""); err != nil {
			return fmt.Errorf("the web's repository lock: %w", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	waitSwept(t, swept)
	if n := w.count(`SELECT count(*) FROM workflow_runs WHERE task_id = $1`, first); n != 1 {
		t.Errorf("%d deliveries of the ready task after the first attempt", n)
	}
	if n := w.count(`SELECT count(*) FROM task_auto_starts WHERE task_id = $1`, second); n != 1 {
		t.Errorf("the blocked task is not set to start")
	}
}

// A card whose request was let go (requestsKept) says why its buttons do
// nothing and where to go instead; so does any click dude can't resolve.
func TestChatCardPastItsRequestSaysItsButtonsExpired(t *testing.T) {
	w := setup(t)
	c := w.filedTask("Eli", "Exports time out.")
	if chat.RequestsKeptDays != 30 {
		t.Fatalf("requestsKept is %d days", chat.RequestsKeptDays)
	}
	want := `This card's buttons stop working after 30 days. Use its "Edit in dude" or "Open in dude" link to open it in dude.`
	w.click("Eli", "C1", c.ts, c.root, "card:nonsense:"+c.request)
	w.exec(`DELETE FROM chat_requests WHERE id = $1`, c.request)
	w.press("Eli", c, "start")
	if got := w.ephemeralsTo("Eli"); len(got) != 2 || got[0] != want || got[1] != want {
		t.Fatalf("Eli was told %q", got)
	}
	if w.deliveries(c.subject) != 0 || len(w.fake.Updates()) != 0 {
		t.Error("an expired card acted or was edited")
	}
}
