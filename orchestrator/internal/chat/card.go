package chat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/marciomartins/dude/orchestrator/internal/db"
	"github.com/marciomartins/dude/orchestrator/internal/delivery"
	"github.com/marciomartins/dude/orchestrator/internal/ledger"
)

// A task or epic dude filed from a mention is answered with a card: what
// was filed and why, with Start, Edit in dude and Discard (Start the epic,
// Open in dude and Discard on an epic's). A click comes back as
// cardValuePrefix + verb + ":" + the request's id; the request names what
// it made and the card's message (question_message_id, kept by deliver).
// The card is edited in place as the task moves: started (from here, the
// web or the CLI: the started notice edits it), stopped, discarded.
const (
	cardValuePrefix = "card:"
	cardStart       = "start"
	cardDiscard     = "discard"
	cardStop        = "stop"
	cardStartEpic   = "start_epic"
	// How much of a goal or description a card shows, and how many
	// criteria: the rest is a click away in dude.
	cardBodyMax     = 600
	cardCriteriaMax = 5
	cardItemMax     = 200
	cardEpicTasks   = 10
)

// taskFacts is a task as its card says it.
type taskFacts struct {
	ID, Key, Title, Goal, ProjectKey, ProjectName, Epic string
	OwnerID, OwnerName, Status, Resolution, ClosedBy    string
	Criteria                                            []string
	// Its latest delivery is running or waiting.
	Live bool
	// Who started its delivery last, and when (zero when never).
	StartedBy string
	StartedAt time.Time
}

// cardState is where a task's card stands.
type cardState int

const (
	cardBacklog cardState = iota
	cardStarted
	cardClosed
)

func (f taskFacts) state() cardState {
	switch {
	case f.Resolution != "":
		return cardClosed
	case f.Live || !delivery.NotStarted(f.Status):
		return cardStarted
	}
	return cardBacklog
}

// A card's task columns and joins (t a task, $2 delivery.WorkflowType):
// whether its latest delivery is live, and its owner and closer.
const (
	cardTaskLive   = `EXISTS (SELECT 1 FROM workflow_runs w WHERE w.task_id = t.id AND w.workflow_type = $2 AND w.status IN ('running', 'waiting'))`
	cardTaskPeople = `LEFT JOIN people o ON o.id = ` + delivery.TaskOwnerOf + `
		LEFT JOIN people cb ON cb.id = t.closed_by`
)

// loadTaskFacts reads the task as its card says it.
func loadTaskFacts(ctx context.Context, tx pgx.Tx, taskID string) (taskFacts, error) {
	var f taskFacts
	var raw []byte
	err := tx.QueryRow(ctx, `SELECT t.id, p.key_prefix || '-' || t.number, t.title, t.goal, t.acceptance_criteria, p.key_prefix, p.name,
			COALESCE(e.title, ''), COALESCE(o.id, ''), COALESCE(o.name, ''), t.status::text, COALESCE(t.resolution::text, ''),
			COALESCE(cb.name, ''),
			`+cardTaskLive+`
		FROM tasks t JOIN projects p ON p.id = t.project_id LEFT JOIN epics e ON e.id = t.epic_id
		`+cardTaskPeople+`
		WHERE t.id = $1`, taskID, delivery.WorkflowType).
		Scan(&f.ID, &f.Key, &f.Title, &f.Goal, &raw, &f.ProjectKey, &f.ProjectName, &f.Epic, &f.OwnerID, &f.OwnerName, &f.Status,
			&f.Resolution, &f.ClosedBy, &f.Live)
	if err != nil {
		return f, err
	}
	_ = json.Unmarshal(raw, &f.Criteria)
	f.StartedBy, f.StartedAt, err = startedBy(ctx, tx, []string{taskID})
	return f, err
}

// startedBy is who made the latest start of one of the tasks (its
// task.decider_changed from no decider), by name ("dude" for a start when
// unblocked), and when; the latest delivery's creation when no event says.
func startedBy(ctx context.Context, tx pgx.Tx, taskIDs []string) (string, time.Time, error) {
	var name string
	var at time.Time
	err := tx.QueryRow(ctx, `SELECT COALESCE(pe.name, pk.name, CASE WHEN e.actor_id = 'dude' THEN 'dude' END, ''), e.occurred_at
		FROM events e
		LEFT JOIN people pe ON pe.id = e.actor_id
		LEFT JOIN api_keys k ON k.id = e.actor_id LEFT JOIN people pk ON pk.id = k.person_id
		WHERE e.task_id = ANY($1) AND e.event_type = $2 AND e.payload->'from' = 'null'::jsonb
		ORDER BY e.cursor DESC LIMIT 1`, taskIDs, delivery.EvDeciderChanged).Scan(&name, &at)
	if !db.IsNotFound(err) {
		return name, at, err
	}
	err = tx.QueryRow(ctx, `SELECT created_at FROM workflow_runs WHERE task_id = ANY($1) AND workflow_type = $2
		ORDER BY created_at DESC LIMIT 1`, taskIDs, delivery.WorkflowType).Scan(&at)
	if db.IsNotFound(err) {
		return "", time.Time{}, nil
	}
	return "", at, err
}

// goalOf is a task's goal as filed, without the thread or channel dude
// quoted under it (withThread).
func goalOf(goal string) string {
	for _, cut := range []string{"\n\n**From the thread:**", "\n\n**From the channel, before the request:**"} {
		if i := strings.Index(goal, cut); i >= 0 {
			goal = goal[:i]
		}
	}
	return strings.TrimSpace(goal)
}

// startedLine is a card's state line once started: by whom and when.
func startedLine(by string, at time.Time) string {
	line := "▶ Started"
	if by != "" {
		line += " by " + by
	}
	if !at.IsZero() {
		line += " · " + at.UTC().Format("15:04") + " UTC"
	}
	return line
}

// closedLine is a card's one line once its task was closed: Discard closes
// as Won't do; a close in dude says its resolution.
func closedLine(resolution, by string) string {
	line := "Discarded"
	if resolution != delivery.ResolutionWontDo {
		line = "Closed as " + strings.ToLower(delivery.ResolutionLabel[resolution])
	}
	if by != "" {
		line += " by " + by
	}
	return line
}

// endedWords are a started task's end, as its card adds it.
var endedWords = map[string]string{"done": "done", "failed": "failed", "aborted": "stopped"}

// endedWord is how a card says a task's end, false while it has not ended.
func endedWord(status string) (string, bool) {
	w, ok := endedWords[status]
	return w, ok && delivery.Ended(status)
}

func cardValue(verb, request string) string { return cardValuePrefix + verb + ":" + request }

// cardReply is a card with its plain words and its "Open in dude" link.
func cardReply(text, page string, c *Card) Reply {
	return Reply{Text: text, LinkURL: page, LinkLabel: "Open in dude", Card: c}
}

// closedCard is a closed task's or epic's card: its one line.
func closedCard(line, page string) Reply { return cardReply(line, page, &Card{State: line}) }

// discardButton is a card's Discard, asking first with title and text.
func discardButton(request, title, text string) CardButton {
	return CardButton{ID: "card_discard", Label: "Discard", Value: cardValue(cardDiscard, request), Style: "danger",
		Confirm: &Confirm{Title: title, Text: text, Yes: "Discard", No: "Cancel"}}
}

// taskCard is the task's card as it stands: in the Backlog, its goal,
// criteria, facts and Start, Edit in dude and Discard; started, its state
// with Open in dude and (while in progress) Stop; closed, one line.
// confidence is the routing's, shown on a new card.
func (s *Service) taskCard(f taskFacts, request, slug string, confidence *float64) Reply {
	page := s.link(slug, "task/"+url.PathEscape(f.ID))
	header := f.Key + " · " + f.Title
	open := CardButton{ID: "card_open", Label: "Open in dude", URL: page}
	switch f.state() {
	case cardClosed:
		return closedCard(closedLine(f.Resolution, f.ClosedBy), page)
	case cardStarted:
		state := startedLine(f.StartedBy, f.StartedAt)
		if w, ok := endedWord(f.Status); ok {
			state += " · " + w
		}
		c := &Card{Header: header, State: state, Buttons: []CardButton{open}}
		if f.Live && !delivery.Ended(f.Status) {
			c.Buttons = append(c.Buttons, CardButton{ID: "card_stop", Label: "Stop", Value: cardValue(cardStop, request), Style: "danger",
				Confirm: &Confirm{Title: "Stop " + f.Key + "?", Text: "Every Run of it stops where it stands; you can pick it up again in dude.",
					Yes: "Stop", No: "Cancel"}})
		}
		return cardReply("Started "+f.Key+" "+f.Title+".", page, c)
	}
	c := &Card{Header: header, Body: clip(goalOf(f.Goal), cardBodyMax)}
	for i, cr := range f.Criteria {
		if i == cardCriteriaMax {
			c.More = len(f.Criteria) - cardCriteriaMax
			break
		}
		c.List = append(c.List, clip(trimmed(cr), cardItemMax))
	}
	if len(c.List) > 0 {
		c.ListHeading = "Done when"
	}
	c.Context = append(c.Context, f.ProjectKey+" "+f.ProjectName)
	if f.Epic != "" {
		c.Context = append(c.Context, "Epic: "+f.Epic)
	}
	if f.OwnerName != "" {
		c.Context = append(c.Context, "Owner: "+f.OwnerName)
	}
	c.Context = append(c.Context, "Backlog")
	if confidence != nil {
		c.Context = append(c.Context, fmt.Sprintf("routed %d%% sure", int(math.Round(*confidence*100))))
	}
	c.Buttons = []CardButton{
		{ID: "card_start", Label: "Start", Value: cardValue(cardStart, request), Style: "primary"},
		{ID: "card_edit", Label: "Edit in dude", URL: page},
		discardButton(request, "Discard "+f.Key+"?", "It is closed as Won't do. You can reopen it in dude."),
	}
	return cardReply(fmt.Sprintf("Filed %s %s in Backlog", f.Key, f.Title), page, c)
}

// epicTaskFacts is one of an epic's tasks as its card says it.
type epicTaskFacts struct {
	ID, Key, Title, Status, Resolution, OwnerID, OwnerName, ClosedBy string
	Live                                                             bool
	AutoStartHow                                                     string
	// Its open blockers, by key.
	Blockers []string
}

func (t epicTaskFacts) facts() taskFacts {
	return taskFacts{ID: t.ID, Status: t.Status, Resolution: t.Resolution, Live: t.Live}
}

// epicFacts is an epic as its card says it.
type epicFacts struct {
	ID, Title, Description, ProjectKey string
	Tasks                              []epicTaskFacts
	StartedBy                          string
	StartedAt                          time.Time
}

// loadEpicFacts reads the epic and its tasks (not archived), by number.
func loadEpicFacts(ctx context.Context, tx pgx.Tx, epicID string) (epicFacts, error) {
	var f epicFacts
	if err := tx.QueryRow(ctx, `SELECT e.id, e.title, COALESCE(e.description, ''), p.key_prefix FROM epics e
		JOIN projects p ON p.id = e.project_id WHERE e.id = $1`, epicID).Scan(&f.ID, &f.Title, &f.Description, &f.ProjectKey); err != nil {
		return f, err
	}
	rows, err := tx.Query(ctx, `SELECT t.id, p.key_prefix || '-' || t.number, t.title, t.status::text, COALESCE(t.resolution::text, ''),
			COALESCE(o.id, ''), COALESCE(o.name, ''), COALESCE(cb.name, ''),
			`+cardTaskLive+`,
			COALESCE((SELECT a.how FROM task_auto_starts a WHERE a.task_id = t.id), ''),
			ARRAY(SELECT b.key FROM task_blocked_by(t.id) b ORDER BY b.key)
		FROM tasks t JOIN projects p ON p.id = t.project_id
		`+cardTaskPeople+`
		WHERE t.epic_id = $1 AND t.archived_at IS NULL ORDER BY t.number`, epicID, delivery.WorkflowType)
	if err != nil {
		return f, err
	}
	if f.Tasks, err = pgx.CollectRows(rows, pgx.RowToStructByPos[epicTaskFacts]); err != nil {
		return f, err
	}
	f.StartedBy, f.StartedAt, err = startedBy(ctx, tx, db.NonNil(taskIDs(f.Tasks)))
	return f, err
}

func taskIDs(tasks []epicTaskFacts) []string {
	var ids []string
	for _, t := range tasks {
		ids = append(ids, t.ID)
	}
	return ids
}

func (f epicFacts) state() cardState {
	closed, started := 0, false
	for _, t := range f.Tasks {
		switch t.facts().state() {
		case cardClosed:
			closed++
		case cardStarted:
			started = true
		}
		started = started || t.AutoStartHow != ""
	}
	switch {
	case len(f.Tasks) > 0 && closed == len(f.Tasks):
		return cardClosed
	case started:
		return cardStarted
	}
	return cardBacklog
}

// epicCard is the epic's card as it stands: in the Backlog, a line per task
// (ready to start, or after its blockers) with Start the epic, Open in dude
// and Discard; started, its state and where each task is; discarded, one line.
func (s *Service) epicCard(f epicFacts, request, slug string) Reply {
	page := s.link(slug, "epic/"+url.PathEscape(f.ID))
	state := f.state()
	if state == cardClosed {
		by := ""
		for _, t := range f.Tasks {
			by = firstNonEmpty(by, t.ClosedBy)
		}
		return closedCard(closedLine(delivery.ResolutionWontDo, by), page)
	}
	open := CardButton{ID: "card_open", Label: "Open in dude", URL: page}
	c := &Card{Header: fmt.Sprintf("%s › %s · %d %s", f.ProjectKey, f.Title, len(f.Tasks), plural(len(f.Tasks), "task", "tasks"))}
	for i, t := range f.Tasks {
		if i == cardEpicTasks {
			c.Lines = append(c.Lines, fmt.Sprintf("+%d more", len(f.Tasks)-cardEpicTasks))
			break
		}
		c.Lines = append(c.Lines, t.Key+" "+clip(t.Title, 120)+" — "+epicTaskWords(t, state))
	}
	if state == cardStarted {
		c.State = startedLine(f.StartedBy, f.StartedAt)
		c.Buttons = []CardButton{open}
		return cardReply(fmt.Sprintf("Started the epic %s › %s.", f.ProjectKey, f.Title), page, c)
	}
	c.Body = clip(strings.TrimSpace(f.Description), cardBodyMax)
	c.Buttons = []CardButton{
		{ID: "card_start_epic", Label: "Start the epic", Value: cardValue(cardStartEpic, request), Style: "primary"},
		open,
		discardButton(request, "Discard this epic?", "Every task of it not started yet is closed as Won't do. You can reopen them in dude."),
	}
	return cardReply(fmt.Sprintf("Opened epic %s › %s with %d tasks in Backlog", f.ProjectKey, f.Title, len(f.Tasks)), page, c)
}

// epicTaskWords is where one of an epic's tasks stands, on its card.
func epicTaskWords(t epicTaskFacts, epic cardState) string {
	f := t.facts()
	switch f.state() {
	case cardClosed:
		return "closed"
	case cardStarted:
		if w, ok := endedWord(t.Status); ok {
			return w
		}
		return "started"
	}
	if len(t.Blockers) == 0 {
		return "ready to start"
	}
	if epic == cardStarted || t.AutoStartHow != "" {
		return "starts after " + strings.Join(t.Blockers, ", ")
	}
	return "after " + strings.Join(t.Blockers, ", ")
}

// cardRef is a request whose reply is a card: what it made, and where.
type cardRef struct {
	Request, Kind, Subject, Conversation, Message string
}

// matchesCardLocation checks the coordinates of the original bot reply.
// A top-level DM reply is itself the root; all other replies get the
// original mention's thread, including a top-level mention in a channel.
func (r cardRef) matchesCardLocation(m Mention, in Interaction) bool {
	return r.Message != "" && r.Message == in.MessageID && m.ThreadID != "" &&
		r.Conversation == in.ConversationID && firstNonEmpty(threadOf(m), r.Message) == in.ThreadID
}

// errCardRefused rolls a click's transaction back once its refusal is known.
var errCardRefused = errors.New("the card's action was refused")

// staleCard is the reply to a click dude can't resolve: most often a card
// whose request was let go after requestsKept. Every card with an action
// button also has an "Edit in dude" or "Open in dude" link (taskCard,
// epicCard), which never stops working.
var staleCard = fmt.Sprintf(`This card's buttons stop working after %d days. Use its "Edit in dude" or "Open in dude" link to open it in dude.`,
	int(requestsKept.Hours()/24))

// cardClick is a click on a card's Start, Stop, Discard or Start the epic.
// Only the task's owner (every task's an epic click acts on) or an admin
// may: anyone else is told privately and nothing changes. A refusal (the
// start's own words) is said privately too, the card unchanged. A click on
// what moved already (a double click, a start from dude) changes nothing
// and shows the card as it stands: a retried click is deduplicated by its
// delivery, and clicks of one thread are handled one at a time.
func (s *Service) cardClick(ctx context.Context, d claimed, p Provider, in Interaction) error {
	verb, reqID, _ := strings.Cut(strings.TrimPrefix(in.Value, cardValuePrefix), ":")
	providerID := p.Info().ID
	var (
		inst      Installation
		installed bool
		ref       cardRef
		who       asker
		refusal   string
		started   bool
		refused   error
		closures  []delivery.Closed
		// An epic's Discard: the tasks to close, each in its own
		// transaction once this one has checked the click.
		discard []epicTaskFacts
	)
	private := func(text string) error {
		s.noteFailure(ctx, d.Org, providerID, p.PostEphemeral(ctx, inst, in.ConversationID, in.ThreadID, in.User.ID, Reply{Text: text}))
		return nil
	}
	err := s.DB.InOrg(ctx, d.Org, func(tx pgx.Tx) error {
		var err error
		if inst, installed, err = loadInstallation(ctx, tx, providerID); err != nil || !installed || inst.WorkspaceID != in.WorkspaceID {
			installed = false
			return err
		}
		var mention Mention
		err = tx.QueryRow(ctx, `SELECT id, result_kind, result_id, conversation_id, COALESCE(question_message_id, ''), mention FROM chat_requests
			WHERE organization_id = current_organization_id() AND id = $1 AND provider = $2 AND external_workspace_id = $3
			  AND conversation_id = $4 AND result_kind IN ('task', 'epic')`,
			reqID, providerID, in.WorkspaceID, in.ConversationID).Scan(&ref.Request, &ref.Kind, &ref.Subject, &ref.Conversation, &ref.Message, &mention)
		if err != nil && !db.IsNotFound(err) {
			return err
		}
		known := map[string]bool{cardStart: ref.Kind == "task", cardDiscard: true, cardStop: ref.Kind == "task", cardStartEpic: ref.Kind == "epic"}
		if err != nil || !known[verb] || !ref.matchesCardLocation(mention, in) {
			refusal = staleCard
			return errCardRefused
		}
		if who, err = whoIs(ctx, tx, providerID, in.WorkspaceID, in.User.ID); err != nil {
			return err
		}
		current, admin, err := personRole(ctx, tx, who.Person)
		if err != nil {
			return err
		}
		if !current {
			who.Person = ""
		}
		if ref.Kind == "task" {
			started, closures, refusal, err = s.taskAction(ctx, tx, d.Org, ref.Subject, verb, who, admin)
		} else {
			started, discard, refusal, err = s.epicAction(ctx, tx, d.Org, ref.Subject, verb, who, admin)
		}
		if err != nil {
			if words, ok := actionRefusal(err); ok {
				refusal, refused = words, err
				return errCardRefused
			}
			return err
		}
		if refusal != "" {
			return errCardRefused
		}
		return nil
	})
	if errors.Is(err, errCardRefused) {
		if refused != nil && delivery.StartRefusalReason(refused) != "" && ref.Kind == "task" {
			// Recorded as the web's refused start is (task.start_refused).
			_ = s.DB.InOrg(ctx, d.Org, func(tx pgx.Tx) error {
				return delivery.RecordRefusalTx(ctx, tx, d.Org, ref.Subject, "deliver", "person", who.Person, refused)
			})
		}
		return private(refusal)
	}
	if err != nil || !installed {
		return err
	}
	var failed []string
	if len(discard) > 0 {
		var tried int
		closures, failed, tried = s.discardEach(ctx, d.Org, discard, who)
		if len(failed) > 0 {
			// Said once, before the card's edit, which a retry may repeat.
			_ = private(fmt.Sprintf("Discarded %d of %d. Couldn't discard %s.", len(closures), tried, strings.Join(failed, "; ")))
		}
	}
	if (started || len(closures) > 0) && s.RunStarted != nil {
		s.RunStarted()
	}
	// What moved is committed: the card's edit is tried again on a
	// transient failure (the click again, which now changes nothing), and
	// a card that is gone is let be.
	err = s.updateCard(ctx, d.Org, p, inst, ref, who.Slug)
	if transient, _ := IsTransient(err); transient && d.Attempts+1 < MaxAttempts {
		return err
	}
	if err != nil {
		s.log().Warn("a chat card was not updated", "provider", providerID, "request", ref.Request, "event", d.ID, "error", err)
	}
	return nil
}

// actionRefusal is a start's, stop's or close's own refusal, in its words,
// to say privately; false for any other error.
func actionRefusal(err error) (string, bool) {
	var (
		source   delivery.SourceRefusal
		life     delivery.LifecycleRefusal
		notIn    delivery.NotInProgressError
		auto     delivery.AutoStartRefusal
		missing  delivery.TaskNotFound
		policy   delivery.PolicyError
		agentRef delivery.Refusal
	)
	switch {
	case delivery.StartRefusalReason(err) != "", errors.As(err, &source), errors.As(err, &life), errors.As(err, &notIn),
		errors.As(err, &auto), errors.As(err, &missing), errors.As(err, &policy):
		return err.Error(), true
	case errors.As(err, &agentRef):
		return agentRef.Msg, true
	}
	return "", false
}

// onlyOwner is the refusal of a click by someone who is neither the owner
// nor an admin.
func onlyOwner(owner, verb string) string {
	who := "the owner"
	if f := strings.Fields(owner); len(f) > 0 {
		who = f[0] + ", the owner,"
	}
	return fmt.Sprintf("Only %s or an admin can %s this.", who, verb)
}

var cardVerbWords = map[string]string{cardStart: "start", cardDiscard: "discard", cardStop: "stop", cardStartEpic: "start"}

// writer and actor are who a card's click acts as: the person.
func (a asker) writer() delivery.Writer {
	return delivery.Writer{ActorType: "person", ActorID: a.Person, Person: a.Person, Name: a.Name}
}

func (a asker) actor() delivery.Actor {
	return delivery.Actor{ActorType: "person", ActorID: a.Person, Person: a.Person, Name: a.Name}
}

// errNoStarter is a card's start with no Starter configured.
var errNoStarter = errors.New("chat: no starter to start a task with")

// startTx starts the task as the web's Deliver does (LoadDelivery, StartTx).
func (s *Service) startTx(ctx context.Context, tx pgx.Tx, org, taskID string, who asker) error {
	if _, err := delivery.LoadDelivery(ctx, tx, taskID); err != nil {
		return err
	}
	_, err := delivery.StartTx(ctx, tx, s.Starter, delivery.StartInput{Org: org, TaskID: taskID, How: delivery.HowDeliver, Writer: who.writer()})
	return err
}

// taskAction does a task card's click in tx: Start as the web's Start
// does (StartTx, Deliver), Discard as its Close (Won't do), Stop as its
// Stop. A task that moved already is left as it is.
func (s *Service) taskAction(ctx context.Context, tx pgx.Tx, org, taskID, verb string, who asker, admin bool) (bool, []delivery.Closed, string, error) {
	f, err := loadTaskFacts(ctx, tx, taskID)
	if db.IsNotFound(err) {
		return false, nil, "That task is gone.", nil
	}
	if err != nil {
		return false, nil, "", err
	}
	if who.Person == "" || (!admin && f.OwnerID != who.Person) {
		return false, nil, onlyOwner(f.OwnerName, cardVerbWords[verb]), nil
	}
	switch verb {
	case cardStart:
		if f.state() != cardBacklog {
			return false, nil, "", nil
		}
		if s.Starter == nil {
			return false, nil, "", errNoStarter
		}
		err := s.startTx(ctx, tx, org, taskID, who)
		return err == nil, nil, "", err
	case cardDiscard:
		switch f.state() {
		case cardClosed:
			return false, nil, "", nil
		case cardStarted:
			return false, nil, f.Key + " has started: Stop it instead, or close it in dude.", nil
		}
		closed, err := delivery.CloseTx(ctx, tx, org, delivery.CloseInput{TaskID: taskID, Resolution: delivery.ResolutionWontDo, Actor: who.actor()})
		return false, []delivery.Closed{closed}, "", err
	case cardStop:
		switch {
		case f.state() == cardBacklog:
			return false, nil, f.Key + " hasn't started: there is nothing to stop.", nil
		case f.state() == cardClosed || delivery.Ended(f.Status):
			// Stopped or ended already: the card shows it.
			return false, nil, "", nil
		}
		why := "a person stopped the task"
		stopped, decider, err := delivery.StopTaskTx(ctx, tx, org, taskID, "", why, "stop", "person", who.Person, false)
		if err != nil {
			return false, nil, "", err
		}
		_, err = ledger.Append(ctx, tx, ledger.Event{Type: "task.stopped", OrganizationID: org, ProjectID: stopped.ProjectID, TaskID: taskID,
			ActorType: "person", ActorID: who.Person, Source: ledger.SourceOrchestrator, CorrelationID: taskID,
			Payload: map[string]any{"by": who.Person, "note": "", "runIds": db.NonNil(stopped.All()), "decider": decider}})
		return false, nil, "", err
	}
	return false, nil, "", nil
}

// epicAction does an epic card's click in tx. Start the epic starts every
// task not started with no open blocker now (StartTx, Deliver) and sets
// every other to start when unblocked (Deliver), atomically; Discard only
// checks here and returns the tasks to close (discardEach closes each in a
// transaction of its own). Each task it acts on must be the person's,
// unless they are an admin.
func (s *Service) epicAction(ctx context.Context, tx pgx.Tx, org, epicID, verb string, who asker, admin bool) (bool, []epicTaskFacts, string, error) {
	f, err := loadEpicFacts(ctx, tx, epicID)
	if db.IsNotFound(err) {
		return false, nil, "That epic is gone.", nil
	}
	if err != nil {
		return false, nil, "", err
	}
	var todo []epicTaskFacts
	for _, t := range f.Tasks {
		if t.facts().state() == cardBacklog && !t.Live {
			todo = append(todo, t)
		}
	}
	// The tasks it would act on; once none is left, every task: a click
	// on an epic that moved already is still only theirs to make.
	mine := todo
	if len(mine) == 0 {
		mine = f.Tasks
	}
	for _, t := range mine {
		if who.Person == "" || (!admin && t.OwnerID != who.Person) {
			return false, nil, onlyOwner(t.OwnerName, cardVerbWords[verb]), nil
		}
	}
	if who.Person == "" {
		return false, nil, onlyOwner("", cardVerbWords[verb]), nil
	}
	switch verb {
	case cardStartEpic:
		if s.Starter == nil {
			return false, nil, "", errNoStarter
		}
		started := false
		// Every task it acts on locked first, each delivery then task row
		// (LockEscalationTx, the web's order), by id: StartTx may take a
		// shared lock after a task's row (HoldBranchTx's repository row), so
		// no other task's row is waited for while holding one.
		ids := taskIDs(todo)
		slices.Sort(ids)
		for _, id := range ids {
			if _, _, err := delivery.LockEscalationTx(ctx, tx, id); err != nil {
				return false, nil, "", err
			}
		}
		// Those that can start now first: the rest wait on them.
		for _, t := range todo {
			if len(t.Blockers) > 0 {
				continue
			}
			if err := s.startTx(ctx, tx, org, t.ID, who); err != nil {
				return false, nil, "", err
			}
			started = true
		}
		for _, t := range todo {
			if len(t.Blockers) == 0 || t.AutoStartHow == delivery.HowDeliver {
				continue
			}
			if err := delivery.SetAutoStartTx(ctx, tx, org, t.ID, delivery.HowDeliver, who.writer()); err != nil {
				return false, nil, "", err
			}
		}
		return started, nil, "", nil
	case cardDiscard:
		// Not here: one CloseTx per transaction (discardEach), so no
		// transaction holds the org's task_relations lock (closeTx) while
		// it waits for another task's row, which a web Close holds before
		// that lock.
		return false, todo, "", nil
	}
	return false, nil, "", nil
}

// discardEach closes each of an epic's tasks as Won't do, in the order
// given (by number, as loadEpicFacts reads them), each in a transaction
// of its own (discardOne). One that is not closed does not stop the
// others. It returns what was closed, why each other was not ("KEY:
// reason"), and how many it tried (a task closed meanwhile by someone else
// is not counted).
func (s *Service) discardEach(ctx context.Context, org string, tasks []epicTaskFacts, who asker) ([]delivery.Closed, []string, int) {
	var (
		closed []delivery.Closed
		failed []string
		tried  int
	)
	for _, t := range tasks {
		var (
			out     delivery.Closed
			refusal string
			skip    bool
		)
		var err error
		if s.beforeDiscard != nil {
			err = s.beforeDiscard(ctx, t.ID)
		}
		if err == nil {
			out, skip, refusal, err = s.discardOne(ctx, org, t.ID, who)
		}
		if skip && err == nil {
			continue
		}
		tried++
		switch {
		case err == nil:
			closed = append(closed, out)
			continue
		case !errors.Is(err, errCardRefused):
			s.log().Warn("an epic card's Discard did not close a task", "task", t.ID, "error", err)
			refusal = "something went wrong, try again"
		}
		failed = append(failed, t.Key+": "+spliced(refusal))
	}
	return closed, failed, tried
}

// discardOne closes one of an epic's tasks as Won't do in a transaction of
// its own, checked again there on current data (still not started, still
// the person's unless they are an admin). skip is a task closed meanwhile;
// a refusal is errCardRefused, with its words.
func (s *Service) discardOne(ctx context.Context, org, taskID string, who asker) (out delivery.Closed, skip bool, refusal string, err error) {
	err = s.DB.InOrg(ctx, org, func(tx pgx.Tx) error {
		if _, err := loadTaskFacts(ctx, tx, taskID); db.IsNotFound(err) {
			refusal = "that task is gone"
			return errCardRefused
		} else if err != nil {
			return err
		}
		// Locked as CloseTx locks it (its Chat, its delivery, its row:
		// StopAllTx), so what is checked is what is closed.
		if _, err := delivery.LockLiveWorkTx(ctx, tx, taskID); err != nil {
			return err
		}
		if _, _, err := delivery.LockEscalationTx(ctx, tx, taskID); err != nil {
			return err
		}
		f, err := loadTaskFacts(ctx, tx, taskID)
		if err != nil {
			return err
		}
		// As cardClick checks it: a person removed since owns nothing.
		current, admin, err := personRole(ctx, tx, who.Person)
		if err != nil {
			return err
		}
		if !current || (!admin && f.OwnerID != who.Person) {
			refusal = onlyOwner(f.OwnerName, cardVerbWords[cardDiscard])
			return errCardRefused
		}
		switch f.state() {
		case cardClosed:
			skip = true
			return nil
		case cardStarted:
			refusal = "it has started, so Stop it instead or close it in dude"
			return errCardRefused
		}
		out, err = delivery.CloseTx(ctx, tx, org, delivery.CloseInput{TaskID: taskID, Resolution: delivery.ResolutionWontDo, Actor: who.actor()})
		if words, ok := actionRefusal(err); ok {
			refusal = words
			return errCardRefused
		}
		return err
	})
	return out, skip, refusal, err
}

// personRole says whether person is, now, a member of the organization
// (not removed) and whether an admin of it. A click is a person's only
// while they are current: cardClick and discardEach's re-check both ask.
func personRole(ctx context.Context, tx pgx.Tx, person string) (current, admin bool, err error) {
	if person == "" {
		return false, false, nil
	}
	err = tx.QueryRow(ctx, `SELECT role = 'admin' FROM people WHERE id = $1 AND removed_at IS NULL`, person).Scan(&admin)
	if db.IsNotFound(err) {
		return false, false, nil
	}
	return err == nil, admin, err
}

// spliced is a refusal's words to say after a colon: its first letter
// lowered when it begins a sentence ("Only Eli…" is "only Eli…"), a key or
// acronym ("BIL-2 …") left as it is.
func spliced(refusal string) string {
	refusal = strings.TrimRight(strings.TrimSpace(refusal), ".")
	first, size := utf8.DecodeRuneInString(refusal)
	next, _ := utf8.DecodeRuneInString(refusal[size:])
	if !unicode.IsUpper(first) || !unicode.IsLower(next) {
		return refusal
	}
	return string(unicode.ToLower(first)) + refusal[size:]
}

// updateCard edits the card to say where its task or epic stands now.
func (s *Service) updateCard(ctx context.Context, org string, p Provider, inst Installation, ref cardRef, slug string) error {
	if ref.Message == "" {
		return nil
	}
	var reply Reply
	if err := s.DB.InOrg(ctx, org, func(tx pgx.Tx) error {
		if ref.Kind == "epic" {
			f, err := loadEpicFacts(ctx, tx, ref.Subject)
			reply = s.epicCard(f, ref.Request, slug)
			return err
		}
		f, err := loadTaskFacts(ctx, tx, ref.Subject)
		reply = s.taskCard(f, ref.Request, slug, nil)
		return err
	}); err != nil {
		return err
	}
	err := p.UpdateReply(ctx, inst, ref.Conversation, ref.Message, reply)
	if err != nil {
		s.noteFailure(ctx, org, inst.Provider, err)
	}
	return err
}

// taskCardOf finds the posted card, or an unfinished card post for this
// task. A plain link reply and a terminally failed card are neither.
func taskCardOf(ctx context.Context, tx pgx.Tx, provider, workspace, taskID string) (ref cardRef, pending bool, err error) {
	ref = cardRef{Kind: "task", Subject: taskID}
	err = tx.QueryRow(ctx, `SELECT id, conversation_id, COALESCE(question_message_id, '') FROM chat_requests
		WHERE organization_id = current_organization_id() AND result_kind = 'task' AND result_id = $1
		  AND provider = $2 AND external_workspace_id = $3
		  AND (NULLIF(question_message_id, '') IS NOT NULL OR (replied_at IS NULL AND EXISTS (
		    SELECT 1 FROM jsonb_array_elements(effects) e WHERE e->>'kind' = 'reply' AND e ? 'card'
		      AND e->>'done' IS DISTINCT FROM 'true')))
		ORDER BY (NULLIF(question_message_id, '') IS NOT NULL) DESC, created_at DESC LIMIT 1`,
		taskID, provider, workspace).Scan(&ref.Request, &ref.Conversation, &ref.Message)
	if db.IsNotFound(err) {
		return ref, false, nil
	}
	return ref, err == nil && ref.Message == "", err
}
