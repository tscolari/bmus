package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Task states (campaign_tasks.state, #180).
const (
	TaskWorking   = "working"
	TaskReviewing = "reviewing"
	TaskTriage    = "triage"
	TaskFixing    = "fixing"
	TaskLanding   = "landing"
	TaskStalled   = "stalled"
	// TaskQueued is a retry waiting for a slot (TakeTaskSlot, #203).
	TaskQueued  = "queued"
	TaskLanded  = "landed"
	TaskDropped = "dropped"
)

// holdingStates are the task states that hold one of the campaign's
// max_in_flight slots (#203, stage 4 plan section 4): a stalled task frees
// its slot, and a queued, landed or dropped one holds none.
var holdingStates = []string{TaskWorking, TaskReviewing, TaskTriage, TaskFixing, TaskLanding}

// holdingSQL is holdingStates as an SQL list, for state IN (...).
var holdingSQL = "'" + strings.Join(holdingStates, "', '") + "'"

// TaskHolds reports whether a task in state holds a slot.
func TaskHolds(state string) bool {
	for _, h := range holdingStates {
		if state == h {
			return true
		}
	}
	return false
}

// LogKindCampaign is the ship's log kind of a task's entries (SetTask).
const LogKindCampaign = "campaign"

// TaskOrder is an order of a task that ended or split, as settleFamily
// hands it to the task hook: Task is the order's task, State the state it
// is in.
type TaskOrder struct {
	Task  string
	Order string
	State string
}

// TaskHook is told, in tx, of each order with a task that ended or split
// (#180): the bridge sends the order's task workflow a wake in the same
// transaction (dbos.WithSendTransaction). An error rolls back the change
// that ended the order. It runs holding the store's write slot: it must
// not call a Store write method (it would wait forever).
type TaskHook func(tx *sql.Tx, o TaskOrder) error

// SetTaskHook makes every transaction that ends or splits an order with a
// task call fn (settleFamily), nil for none. Set it before the store's
// writers start.
func (s *Store) SetTaskHook(fn TaskHook) {
	if fn == nil {
		s.taskHook.Store(nil)
		return
	}
	s.taskHook.Store(&fn)
}

// CampaignTask is a row of the campaign_tasks table (#180): one tracker
// item a campaign takes to a pushed branch.
type CampaignTask struct {
	CampaignID string
	Ref        string
	WorkflowID string
	State      string
	Round      int
	MaxRounds  int
	Branch     string
	// Implementer is round 1's assignee; Head the latest done work order
	// and HeadCommit its commit; ReviewBase the commit round 1 started
	// from.
	Implementer string
	Head        string
	HeadCommit  string
	ReviewBase  string
	OpenOrder   string
	OpenHail    string
	// Why is the stall's reason, or the land's error.
	Why      string
	LandedAt *time.Time
	// Title is the issue's title, one line of at most 200 bytes, and
	// PickedBy the pick hail that chose the task, PickedByRun for the
	// captain's refs or PickedByRanked for a pick: ranked campaign's rank
	// order: both are written at insert (InsertTask).
	// DropRequested is why a discard asked the task to drop
	// (RequestTaskDrop). SetTask writes none of these, nor CreatedAt.
	Title         string
	PickedBy      string
	DropRequested string
	CreatedAt     time.Time
}

const taskCols = `campaign_id, ref, workflow_id, state, round, max_rounds, branch, implementer, head, head_commit, review_base,
	open_order, open_hail, why, landed_at, title, picked_by, drop_requested, created_at`

func scanTask(row interface{ Scan(...any) error }) (CampaignTask, error) {
	var (
		t               CampaignTask
		landed, created sql.NullTime
	)
	err := row.Scan(&t.CampaignID, &t.Ref, &t.WorkflowID, &t.State, &t.Round, &t.MaxRounds, &t.Branch, &t.Implementer, &t.Head,
		&t.HeadCommit, &t.ReviewBase, &t.OpenOrder, &t.OpenHail, &t.Why, &landed, &t.Title, &t.PickedBy, &t.DropRequested, &created)
	if landed.Valid {
		t.LandedAt = &landed.Time
	}
	if created.Valid {
		t.CreatedAt = created.Time
	}
	return t, err
}

// GetTask returns campaign campaignID's task for ref, or sql.ErrNoRows.
func (s *Store) GetTask(ctx context.Context, campaignID, ref string) (CampaignTask, error) {
	return scanTask(s.db.QueryRowContext(ctx, `SELECT `+taskCols+` FROM campaign_tasks WHERE campaign_id = ? AND ref = ?`,
		campaignID, ref))
}

// sameTask reports whether a and b hold the same values in the columns
// SetTask writes.
func sameTask(a, b CampaignTask) bool {
	landed := (a.LandedAt == nil) == (b.LandedAt == nil) && (a.LandedAt == nil || a.LandedAt.Equal(*b.LandedAt))
	for _, t := range []*CampaignTask{&a, &b} {
		t.LandedAt, t.WorkflowID, t.Title, t.PickedBy, t.DropRequested, t.CreatedAt = nil, "", "", "", "", time.Time{}
	}
	return landed && a == b
}

// SetTask writes task t's row, found by its CampaignID and Ref, and
// appends entry, in one transaction (#180): every column but the
// workflow id and the columns written at insert or by a discard (title,
// picked_by, drop_requested and created_at, #203) takes t's value. entry is logged with kind LogKindCampaign
// and its payload gains campaign, ref and round, as written;
// entry.OrderID names the order concerned, if any. An entry with no text
// is not logged (#184: the stall's hail id joins the row after the stall
// was logged). A row that already
// holds t's values is left alone and nothing is logged, so a re-run of
// the step that moved the task writes nothing. It reports whether it
// wrote. A missing task returns sql.ErrNoRows. The task workflow must be
// the row's only writer: a second writer's changes would be overwritten.
func (s *Store) SetTask(ctx context.Context, t CampaignTask, entry LogEntry) (wrote bool, err error) {
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		cur, err := scanTask(tx.QueryRowContext(ctx, `SELECT `+taskCols+` FROM campaign_tasks WHERE campaign_id = ? AND ref = ?`,
			t.CampaignID, t.Ref))
		if err != nil {
			return err
		}
		if sameTask(cur, t) {
			return nil
		}
		var landed any
		if t.LandedAt != nil {
			landed = t.LandedAt.UTC()
		}
		if _, err := tx.ExecContext(ctx, `UPDATE campaign_tasks SET state = ?, round = ?, max_rounds = ?, branch = ?, implementer = ?,
			head = ?, head_commit = ?, review_base = ?, open_order = ?, open_hail = ?, why = ?, landed_at = ?
			WHERE campaign_id = ? AND ref = ?`,
			t.State, t.Round, t.MaxRounds, t.Branch, t.Implementer, t.Head, t.HeadCommit, t.ReviewBase, t.OpenOrder, t.OpenHail,
			t.Why, landed, t.CampaignID, t.Ref); err != nil {
			return err
		}
		wrote = true
		if entry.Text == "" {
			return nil
		}
		entry.Kind = LogKindCampaign
		for _, f := range []struct {
			key   string
			value any
		}{{"campaign", t.CampaignID}, {"ref", t.Ref}, {"round", t.Round}} {
			if entry.Payload, err = withField(entry.Payload, f.key, f.value); err != nil {
				return err
			}
		}
		_, err = s.appendLog(ctx, tx, entry)
		return err
	})
	return wrote, err
}

// EligibleReviewers returns the crew members who may review task now, in
// id order (#180): those of division neither dismissed nor in sickbay
// who never claimed a work order in the task (task_workers). Being busy,
// or standing orders being off, doesn't count against one. An empty
// division has none.
func (s *Store) EligibleReviewers(ctx context.Context, task, division string) ([]string, error) {
	if division == "" {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM crew c WHERE division = ? AND status NOT IN (?, ?)
		AND NOT EXISTS (SELECT 1 FROM task_workers w WHERE w.task = ? AND w.crew_id = c.id) ORDER BY id`,
		division, CrewDismissed, CrewSickbay, task)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// TaskWorkflowID is the id of campaign campaignID's task workflow for
// tracker ref ref, campaign/<id>/task/<ref>: an order's Task and the
// task's workflow_id.
func TaskWorkflowID(campaignID, ref string) string {
	return "campaign/" + campaignID + "/task/" + ref
}

// ParseTaskID splits a task workflow id (TaskWorkflowID) into its
// campaign and ref. ok is false for an id of another shape.
func ParseTaskID(task string) (campaignID, ref string, ok bool) {
	rest, ok := strings.CutPrefix(task, "campaign/")
	if !ok {
		return "", "", false
	}
	campaignID, ref, ok = strings.Cut(rest, "/task/")
	if !ok || campaignID == "" || ref == "" {
		return "", "", false
	}
	return campaignID, ref, true
}

// CampaignOrderText names order o of a campaign task for a refusal (#182):
// "ORD-0005 is campaign C-0001's work on o/r#12", or "review of" for a
// review. A task id of another shape is named whole.
func CampaignOrderText(o Order) string {
	what := "work on"
	if o.Kind == OrderKindReview {
		what = "review of"
	}
	campaignID, ref, ok := ParseTaskID(o.Task)
	if !ok {
		return fmt.Sprintf("%s is the %s task %s", o.ID, what, o.Task)
	}
	return fmt.Sprintf("%s is campaign %s's %s %s", o.ID, campaignID, what, ref)
}

// ErrReviewBarred is returned, wrapped in a ReviewBarredError, by
// RouteOrder for a review routed to a crew member who worked on its task
// (#182).
var ErrReviewBarred = errors.New("review barred")

// ReviewBarredError is RouteOrder's refusal of review Order to Crew, who
// claimed a work order in its task (task_workers). Ref is the task's
// tracker ref.
type ReviewBarredError struct {
	Order, Ref, Crew string
}

func (e *ReviewBarredError) Error() string {
	return fmt.Sprintf("%s reviews task %s, which %s worked on", e.Order, e.Ref, e.Crew)
}

// Is makes errors.Is(err, ErrReviewBarred) true.
func (e *ReviewBarredError) Is(target error) bool { return target == ErrReviewBarred }

// reviewBarred returns a ReviewBarredError when order o is a review and
// crewID is in its task's task_workers, read in tx; nil otherwise. The
// ref is the task's row's, else the one its id names, else the id.
func reviewBarred(ctx context.Context, tx *sql.Tx, o Order, crewID string) error {
	if o.Kind != OrderKindReview || crewID == "" {
		return nil
	}
	var worked int
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM task_workers WHERE task = ? AND crew_id = ?)`,
		o.Task, crewID).Scan(&worked); err != nil || worked == 0 {
		return err
	}
	ref := o.Task
	if _, r, ok := ParseTaskID(o.Task); ok {
		ref = r
	}
	err := tx.QueryRowContext(ctx, `SELECT ref FROM campaign_tasks WHERE workflow_id = ?`, o.Task).Scan(&ref)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return &ReviewBarredError{Order: o.ID, Ref: ref, Crew: crewID}
}

// TaskHead is the head of a task that hasn't landed or been dropped: the
// latest done work order, whose bmus/<Head> branch the land pushes.
type TaskHead struct {
	Ref  string
	Repo string
	Head string
}

// OpenTaskHeads returns the head of every task that has one and hasn't
// landed or been dropped (#182), by head: jettison keeps their branches.
// A task's open work order counts as a head too (#184): the task holds it
// as its open order from its creation until check-head makes it the
// head, so its branch is kept between the order's end and that step.
func (s *Store) OpenTaskHeads(ctx context.Context) ([]TaskHead, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT t.ref, c.repo, t.head FROM campaign_tasks t JOIN campaigns c ON c.id = t.campaign_id
		WHERE t.head <> '' AND t.state NOT IN (?, ?)
		UNION SELECT t.ref, c.repo, t.open_order FROM campaign_tasks t JOIN campaigns c ON c.id = t.campaign_id
		JOIN orders o ON o.id = t.open_order
		WHERE o.kind = ? AND t.state NOT IN (?, ?)
		ORDER BY 3, 1`, TaskLanded, TaskDropped, OrderKindWork, TaskLanded, TaskDropped)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TaskHead
	for rows.Next() {
		var h TaskHead
		if err := rows.Scan(&h.Ref, &h.Repo, &h.Head); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// Campaign states (campaigns.state, #180).
const (
	CampaignRunning  = "running"
	CampaignBelaying = "belaying"
	CampaignEnded    = "ended"
)

// Campaign is a row of the campaigns table (#180).
type Campaign struct {
	ID    string
	State string
	Land  string
	Repo  string
	// BaseRef is where round 1's work starts.
	BaseRef string
	// Division and Assignee are where round 1's work order goes: to
	// Assignee when set, else to Division's pool.
	Division       string
	Assignee       string
	ReviewDivision string
	MaxRounds      int
	CreatedAt      time.Time
	EndedAt        *time.Time
	// Query is what the campaign works through as JSON: the captain's
	// refs or a tracker query (bridge.CampaignQuery, #205). Stage 3's run
	// still writes "" for its one issue.
	// MaxInFlight bounds the tasks holding or waiting for a slot, Pick is
	// how intake picks (PickCommand or PickRanked), and Generation the
	// campaign workflow that runs it (CampaignWorkflowID). OpenHail is
	// the open campaign_pick, and Intake the last pass's summary as JSON
	// (SetCampaignIntake). InsertCampaign writes Query, MaxInFlight and
	// Pick; the others start as 1, "" and {}.
	Query       string
	MaxInFlight int
	Pick        string
	Generation  int
	OpenHail    string
	Intake      string
}

// Pick modes (campaigns.pick, #203): Command picks from the ready issues,
// or the bridge starts them in rank order.
const (
	PickCommand = "command"
	PickRanked  = "ranked"
)

// PickedByRun is the picked_by of a task the captain named (#203): a
// pick hail's id names Command's pick.
const PickedByRun = "run"

// PickedByRanked is the picked_by of a task a pick: ranked campaign
// started in rank order, with no hail (#206, decision 2).
const PickedByRanked = "ranked"

// Campaign defaults and bounds (#203): max_in_flight runs from 1 to
// MaxInFlightLimit.
const (
	DefaultMaxInFlight = 2
	MaxInFlightLimit   = 10
)

const campaignCols = `id, state, land, repo, base_ref, division, assignee, review_division, max_rounds, created_at, ended_at,
	query, max_in_flight, pick, generation, open_hail, intake`

func scanCampaign(row interface{ Scan(...any) error }) (Campaign, error) {
	var (
		c     Campaign
		ended sql.NullTime
	)
	err := row.Scan(&c.ID, &c.State, &c.Land, &c.Repo, &c.BaseRef, &c.Division, &c.Assignee, &c.ReviewDivision, &c.MaxRounds,
		&c.CreatedAt, &ended, &c.Query, &c.MaxInFlight, &c.Pick, &c.Generation, &c.OpenHail, &c.Intake)
	if ended.Valid {
		c.EndedAt = &ended.Time
	}
	return c, err
}

// GetCampaign returns campaign id, or sql.ErrNoRows.
func (s *Store) GetCampaign(ctx context.Context, id string) (Campaign, error) {
	return scanCampaign(s.db.QueryRowContext(ctx, `SELECT `+campaignCols+` FROM campaigns WHERE id = ?`, id))
}

// OpenCampaigns returns the campaigns that haven't ended (running or
// belaying), by id: the bridge starts the workflow of each at startup
// (#184).
func (s *Store) OpenCampaigns(ctx context.Context) ([]Campaign, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+campaignCols+` FROM campaigns WHERE state <> ? ORDER BY id`, CampaignEnded)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Campaign
	for rows.Next() {
		c, err := scanCampaign(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// CampaignTasks returns campaign id's tasks, by ref.
func (s *Store) CampaignTasks(ctx context.Context, id string) ([]CampaignTask, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+taskCols+` FROM campaign_tasks WHERE campaign_id = ? ORDER BY ref`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CampaignTask
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// EndCampaign sets campaign id ended, with ended_at now, and appends
// entry with kind LogKindCampaign and the campaign in its payload, in one
// transaction (#184). A campaign already ended is left alone and nothing
// is logged, so a re-run of the step writes nothing. It reports whether
// it wrote; a missing campaign returns sql.ErrNoRows.
func (s *Store) EndCampaign(ctx context.Context, id string, entry LogEntry) (bool, error) {
	wrote := false
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var state string
		if err := tx.QueryRowContext(ctx, `SELECT state FROM campaigns WHERE id = ?`, id).Scan(&state); err != nil {
			return err
		}
		if state == CampaignEnded {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `UPDATE campaigns SET state = ?, ended_at = ? WHERE id = ?`,
			CampaignEnded, time.Now().UTC(), id); err != nil {
			return err
		}
		wrote = true
		entry.Kind = LogKindCampaign
		var err error
		if entry.Payload, err = withField(entry.Payload, "campaign", id); err != nil {
			return err
		}
		_, err = s.appendLog(ctx, tx, entry)
		return err
	})
	return wrote, err
}

// TaskOrderIDs returns the orders of task (its workflow id) of kind,
// every kind when kind is "", in creation order.
func (s *Store) TaskOrderIDs(ctx context.Context, task, kind string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM orders WHERE task = ? AND (? = '' OR kind = ?) ORDER BY rowid`,
		task, kind, kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// OpenTaskError is InsertTask's refusal of a tracker item already in an
// open task (campaign_tasks_open): Campaign holds it.
type OpenTaskError struct {
	Ref, Campaign string
}

func (e *OpenTaskError) Error() string {
	return fmt.Sprintf("%s is already in campaign %s's open task", e.Ref, e.Campaign)
}

// BranchTakenError is InsertTask's refusal of a land branch that an open
// task on the same repo already holds, in this campaign or another.
type BranchTakenError struct {
	Branch, Repo, Campaign, Ref string
}

func (e *BranchTakenError) Error() string {
	return fmt.Sprintf("branch %s on repo %s is campaign %s's, whose task %s is open", e.Branch, e.Repo, e.Campaign, e.Ref)
}

// ErrCampaignID is InsertCampaign's refusal of a campaign whose id isn't
// the next one (NextCampaignID): another campaign took it meanwhile.
var ErrCampaignID = errors.New("campaign id taken")

// ErrCampaignEnded is BelayCampaign's and InsertTask's refusal of a
// campaign that ended.
var ErrCampaignEnded = errors.New("campaign ended")

// campaignIDFormat is a campaign's id: C-0001.
const campaignIDFormat = "C-%04d"

// NextCampaignID is the id the next campaign inserted takes (#186):
// C-0001 for the first. Campaigns are never deleted, so the ids count up.
func (s *Store) NextCampaignID(ctx context.Context) (string, error) {
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM campaigns`).Scan(&n); err != nil {
		return "", err
	}
	return fmt.Sprintf(campaignIDFormat, n+1), nil
}

// OpenTaskOf returns the campaign whose task for tracker item ref hasn't
// landed or been dropped, "" when none has.
func (s *Store) OpenTaskOf(ctx context.Context, ref string) (string, error) {
	return openTaskOf(ctx, s.db, ref)
}

func openTaskOf(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, ref string) (string, error) {
	var id string
	err := db.QueryRowContext(ctx, `SELECT campaign_id FROM campaign_tasks WHERE ref = ? AND state NOT IN (?, ?)`,
		ref, TaskLanded, TaskDropped).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// ErrNoSlot is InsertTask's refusal of a task when the campaign's holding
// and queued tasks already reach its max_in_flight (#203).
var ErrNoSlot = errors.New("no free slot")

// ErrCampaignBelaying is InsertTask's refusal of a task in a campaign
// being belayed (#203).
var ErrCampaignBelaying = errors.New("campaign belaying")

// ErrTaskState is the refusal of a task state a call can't write or move
// from (InsertTask, TakeTaskSlot).
var ErrTaskState = errors.New("task state")

// maxTaskTitle bounds a task's title in bytes (InsertTask).
const maxTaskTitle = 200

// taskTitle is title as a task stores it: one line, each run of spaces,
// control or format characters made one space, cut to maxTaskTitle bytes
// at a character's start.
func taskTitle(title string) string {
	title = strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return ' '
		}
		return r
	}, title)), " ")
	if len(title) <= maxTaskTitle {
		return title
	}
	cut := maxTaskTitle
	for cut > 0 && !utf8.RuneStart(title[cut]) {
		cut--
	}
	return strings.TrimRight(title[:cut], " ")
}

// logField is a field logCampaign adds to an entry's payload.
type logField struct {
	key   string
	value any
}

// logCampaign appends entry in tx with kind LogKindCampaign and fields
// added to its payload.
func (s *Store) logCampaign(ctx context.Context, tx *sql.Tx, entry LogEntry, fields ...logField) error {
	entry.Kind = LogKindCampaign
	var err error
	for _, f := range fields {
		if entry.Payload, err = withField(entry.Payload, f.key, f.value); err != nil {
			return err
		}
	}
	_, err = s.appendLog(ctx, tx, entry)
	return err
}

// InsertCampaign inserts campaign c, running, in generation 1, and appends
// entry with kind LogKindCampaign and the campaign in its payload, in one
// transaction (#186, #203). c.ID must be the next campaign id
// (NextCampaignID), else ErrCampaignID. A MaxInFlight of 0 takes
// DefaultMaxInFlight and an empty Pick PickCommand; a MaxInFlight outside
// 1 to MaxInFlightLimit, or another pick, is refused. Its tasks go in with
// InsertTask.
func (s *Store) InsertCampaign(ctx context.Context, c Campaign, entry LogEntry) error {
	return s.withTx(ctx, func(tx *sql.Tx) error {
		if err := insertCampaignRow(ctx, tx, c); err != nil {
			return err
		}
		return s.logCampaign(ctx, tx, entry, logField{"campaign", c.ID})
	})
}

// InsertCampaignWithTask inserts campaign c as InsertCampaign does and its
// one task t as InsertTask does, with the one entry, whose payload gains
// campaign and ref, in one transaction: stage 3's single-issue run
// (#186), where a refused task leaves no campaign behind. t's CampaignID
// is c's.
func (s *Store) InsertCampaignWithTask(ctx context.Context, c Campaign, t CampaignTask, entry LogEntry) error {
	return s.withTx(ctx, func(tx *sql.Tx) error {
		if err := insertCampaignRow(ctx, tx, c); err != nil {
			return err
		}
		t.CampaignID = c.ID
		if _, err := insertTaskRow(ctx, tx, t); err != nil {
			return err
		}
		return s.logCampaign(ctx, tx, entry, logField{"campaign", c.ID}, logField{"ref", t.Ref})
	})
}

func insertCampaignRow(ctx context.Context, tx *sql.Tx, c Campaign) error {
	next, err := nextID(ctx, tx, "campaigns", campaignIDFormat)
	if err != nil {
		return err
	}
	if c.ID != next {
		return fmt.Errorf("%s (the next is %s): %w", c.ID, next, ErrCampaignID)
	}
	if c.MaxInFlight == 0 {
		c.MaxInFlight = DefaultMaxInFlight
	}
	if c.MaxInFlight < 1 || c.MaxInFlight > MaxInFlightLimit {
		return fmt.Errorf("campaign %s: max_in_flight %d is outside 1 to %d", c.ID, c.MaxInFlight, MaxInFlightLimit)
	}
	switch c.Pick {
	case "":
		c.Pick = PickCommand
	case PickCommand, PickRanked:
	default:
		return fmt.Errorf("campaign %s: pick %q is neither %s nor %s", c.ID, c.Pick, PickCommand, PickRanked)
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO campaigns (id, state, land, repo, base_ref, division, assignee,
		review_division, max_rounds, created_at, query, max_in_flight, pick) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		c.ID, CampaignRunning, c.Land, c.Repo, c.BaseRef, c.Division, c.Assignee, c.ReviewDivision, c.MaxRounds,
		time.Now().UTC(), c.Query, c.MaxInFlight, c.Pick)
	return err
}

// InsertTask inserts task t of campaign t.CampaignID and appends entry
// with kind LogKindCampaign, in one transaction (#203). The task takes the
// task workflow's id (TaskWorkflowID), round 1, created_at now and its
// title as one line of at most 200 bytes; a MaxRounds of 0 takes the
// campaign's. Its Ref, Branch, Title and PickedBy are the caller's. The
// entry's payload gains campaign and ref.
//
// A task in state "" or working needs a slot: the campaign's holding and
// queued tasks, counted in this transaction, below its max_in_flight,
// else ErrNoSlot. Counting queued tasks keeps a new task from taking the
// slot a retry waits for. A ref already in an open task is an
// *OpenTaskError, and a branch an open task on the same repo holds a
// *BranchTakenError. A task in state dropped, with its reason in Why,
// needs no slot and goes in with none of those checks: it keeps the ref
// out of the campaign from then on. Any other state is ErrTaskState.
//
// A campaign that ended is ErrCampaignEnded, one being belayed
// ErrCampaignBelaying, and a missing one sql.ErrNoRows. A campaign that
// already has a task for the ref is left alone and nothing is logged, so
// a re-run of the step that inserted it writes nothing. It reports whether
// it wrote.
func (s *Store) InsertTask(ctx context.Context, t CampaignTask, entry LogEntry) (bool, error) {
	wrote := false
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var err error
		if wrote, err = insertTaskRow(ctx, tx, t); err != nil || !wrote {
			return err
		}
		return s.logCampaign(ctx, tx, entry, logField{"campaign", t.CampaignID}, logField{"ref", t.Ref})
	})
	return wrote, err
}

func insertTaskRow(ctx context.Context, tx *sql.Tx, t CampaignTask) (bool, error) {
	var (
		state, repo            string
		maxInFlight, maxRounds int
	)
	if err := tx.QueryRowContext(ctx, `SELECT state, repo, max_in_flight, max_rounds FROM campaigns WHERE id = ?`,
		t.CampaignID).Scan(&state, &repo, &maxInFlight, &maxRounds); err != nil {
		return false, err
	}
	if t.MaxRounds == 0 {
		t.MaxRounds = maxRounds
	}
	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM campaign_tasks WHERE campaign_id = ? AND ref = ?)`,
		t.CampaignID, t.Ref).Scan(&exists); err != nil {
		return false, err
	}
	if exists == 1 {
		return false, nil
	}
	switch state {
	case CampaignEnded:
		return false, fmt.Errorf("campaign %s has ended: %w", t.CampaignID, ErrCampaignEnded)
	case CampaignBelaying:
		return false, fmt.Errorf("campaign %s is being belayed: %w", t.CampaignID, ErrCampaignBelaying)
	}
	switch t.State {
	case "", TaskWorking:
		t.State, t.Why = TaskWorking, ""
		other, err := openTaskOf(ctx, tx, t.Ref)
		if err != nil {
			return false, err
		}
		if other != "" {
			return false, &OpenTaskError{Ref: t.Ref, Campaign: other}
		}
		var held, heldRef string
		err = tx.QueryRowContext(ctx, `SELECT t.campaign_id, t.ref FROM campaign_tasks t JOIN campaigns c ON c.id = t.campaign_id
			WHERE c.repo = ? AND t.branch = ? AND t.state NOT IN (?, ?) LIMIT 1`, repo, t.Branch, TaskLanded, TaskDropped).
			Scan(&held, &heldRef)
		switch {
		case err == nil:
			return false, &BranchTakenError{Branch: t.Branch, Repo: repo, Campaign: held, Ref: heldRef}
		case !errors.Is(err, sql.ErrNoRows):
			return false, err
		}
		var holding, queued int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FILTER (WHERE state IN (`+holdingSQL+`)),
			COUNT(*) FILTER (WHERE state = ?) FROM campaign_tasks WHERE campaign_id = ?`, TaskQueued, t.CampaignID).
			Scan(&holding, &queued); err != nil {
			return false, err
		}
		if holding+queued >= maxInFlight {
			return false, fmt.Errorf("campaign %s has %d in flight and %d queued of %d: %w", t.CampaignID, holding, queued,
				maxInFlight, ErrNoSlot)
		}
	case TaskDropped:
	default:
		return false, fmt.Errorf("task %s inserted %s: %w", t.Ref, t.State, ErrTaskState)
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO campaign_tasks (campaign_id, ref, workflow_id, state, round, max_rounds,
		branch, why, title, picked_by, created_at) VALUES (?, ?, ?, ?, 1, ?, ?, ?, ?, ?, ?)`,
		t.CampaignID, t.Ref, TaskWorkflowID(t.CampaignID, t.Ref), t.State, t.MaxRounds, t.Branch, t.Why, taskTitle(t.Title),
		t.PickedBy, time.Now().UTC())
	return err == nil, err
}

// TakeTaskSlot takes a slot for the retry of campaign campaignID's task
// ref, stalled or queued, in one transaction (#203, stage 4 plan section
// 4): with the campaign's holding tasks below its max_in_flight, counted
// in this transaction, the task moves to state, which must be a holding
// one, and nothing is logged. Queued tasks don't count, so the first
// retry to come takes the slot. With no slot free a stalled task is set
// queued, logged once as "o/r#12 waits for a slot to retry (2 of 2 in
// flight)", and a queued one is left as it is. A task already holding a
// slot is left alone and took is true, so a re-run of the step writes
// nothing. It returns the task as it now is. A task in any other state,
// or a state that holds no slot, is ErrTaskState, and a missing task
// sql.ErrNoRows.
func (s *Store) TakeTaskSlot(ctx context.Context, campaignID, ref, state string) (task CampaignTask, took bool, err error) {
	if !TaskHolds(state) {
		return CampaignTask{}, false, fmt.Errorf("task %s takes a slot as %s: %w", ref, state, ErrTaskState)
	}
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		cur, err := scanTask(tx.QueryRowContext(ctx, `SELECT `+taskCols+` FROM campaign_tasks WHERE campaign_id = ? AND ref = ?`,
			campaignID, ref))
		if err != nil {
			return err
		}
		task = cur
		if TaskHolds(cur.State) {
			took = true
			return nil
		}
		if cur.State != TaskStalled && cur.State != TaskQueued {
			return fmt.Errorf("task %s is %s: %w", ref, cur.State, ErrTaskState)
		}
		var holding, maxInFlight int
		if err := tx.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM campaign_tasks WHERE campaign_id = c.id
			AND state IN (`+holdingSQL+`)), c.max_in_flight FROM campaigns c WHERE c.id = ?`, campaignID).
			Scan(&holding, &maxInFlight); err != nil {
			return err
		}
		if holding < maxInFlight {
			if _, err := tx.ExecContext(ctx, `UPDATE campaign_tasks SET state = ? WHERE campaign_id = ? AND ref = ?`,
				state, campaignID, ref); err != nil {
				return err
			}
			task.State, took = state, true
			return nil
		}
		if cur.State == TaskQueued {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `UPDATE campaign_tasks SET state = ? WHERE campaign_id = ? AND ref = ?`,
			TaskQueued, campaignID, ref); err != nil {
			return err
		}
		task.State = TaskQueued
		return s.logCampaign(ctx, tx, LogEntry{Text: fmt.Sprintf("%s waits for a slot to retry (%d of %d in flight)", ref,
			holding, maxInFlight)}, logField{"campaign", campaignID}, logField{"ref", ref}, logField{"round", cur.Round})
	})
	if err != nil {
		return CampaignTask{}, false, err
	}
	return task, took, nil
}

// RequestTaskDrop asks the open task of tracker item ref, in whichever
// campaign holds it, to drop, in one transaction (#203, stage 4 plan
// section 9): it sets the task's drop_requested to why and appends entry
// with kind LogKindCampaign, whose payload gains campaign and ref. A task
// already asked is left alone and nothing is logged, so a re-run writes
// nothing; a ref with no open task (none, or landed or dropped) writes
// nothing and returns "". It returns the task's campaign and whether it
// wrote. why must not be empty.
func (s *Store) RequestTaskDrop(ctx context.Context, ref, why string, entry LogEntry) (campaignID string, wrote bool,
	err error) {
	if why == "" {
		return "", false, errors.New("a drop request needs a reason")
	}
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		var requested string
		err := tx.QueryRowContext(ctx, `SELECT campaign_id, drop_requested FROM campaign_tasks WHERE ref = ? AND state NOT IN (?, ?)`,
			ref, TaskLanded, TaskDropped).Scan(&campaignID, &requested)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil || requested != "" {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE campaign_tasks SET drop_requested = ? WHERE campaign_id = ? AND ref = ?`,
			why, campaignID, ref); err != nil {
			return err
		}
		wrote = true
		return s.logCampaign(ctx, tx, entry, logField{"campaign", campaignID}, logField{"ref", ref})
	})
	if err != nil {
		return "", false, err
	}
	return campaignID, wrote, nil
}

// NextCampaignGeneration moves campaign id from generation gen to gen+1
// and appends entry with kind LogKindCampaign, whose payload gains
// campaign and generation (the new one), in one transaction (#203, stage
// 4 plan section 7). A gen of 0 reads as 1. A campaign no longer in gen
// is left alone and nothing is logged, so a re-run of the step, or a
// stale generation, writes nothing. It reports whether it wrote; a
// missing campaign returns sql.ErrNoRows.
func (s *Store) NextCampaignGeneration(ctx context.Context, id string, gen int, entry LogEntry) (bool, error) {
	gen = max(gen, 1)
	wrote := false
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var cur int
		if err := tx.QueryRowContext(ctx, `SELECT generation FROM campaigns WHERE id = ?`, id).Scan(&cur); err != nil {
			return err
		}
		if cur != gen {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `UPDATE campaigns SET generation = ? WHERE id = ?`, gen+1, id); err != nil {
			return err
		}
		wrote = true
		return s.logCampaign(ctx, tx, entry, logField{"campaign", id}, logField{"generation", gen + 1})
	})
	return wrote, err
}

// SetCampaignIntake writes intake, the summary of a pass of campaign id's
// generation gen, to campaigns.intake (#203, stage 4 plan section 6), with
// no log entry. A gen of 0 reads as 1. A campaign past gen, or already
// holding intake, is left alone. It reports whether it wrote; intake that
// isn't JSON is refused, and a missing campaign returns sql.ErrNoRows.
func (s *Store) SetCampaignIntake(ctx context.Context, id string, gen int, intake json.RawMessage) (bool, error) {
	if !json.Valid(intake) {
		return false, fmt.Errorf("campaign %s: intake is not JSON", id)
	}
	gen = max(gen, 1)
	wrote := false
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var (
			cur int
			old string
		)
		if err := tx.QueryRowContext(ctx, `SELECT generation, intake FROM campaigns WHERE id = ?`, id).Scan(&cur, &old); err != nil {
			return err
		}
		if cur != gen || old == string(intake) {
			return nil
		}
		_, err := tx.ExecContext(ctx, `UPDATE campaigns SET intake = ? WHERE id = ?`, string(intake), id)
		wrote = err == nil
		return err
	})
	return wrote, err
}

// CampaignWorkflowID is the id of campaign id's workflow in generation
// gen (#203, stage 4 plan section 7): campaign/<id> for generation 1 (and
// 0, which reads as 1), campaign/<id>/gen/<n> from 2 on.
func CampaignWorkflowID(id string, gen int) string {
	if gen <= 1 {
		return "campaign/" + id
	}
	return fmt.Sprintf("campaign/%s/gen/%d", id, gen)
}

// ListCampaigns returns every campaign, by id.
func (s *Store) ListCampaigns(ctx context.Context) ([]Campaign, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+campaignCols+` FROM campaigns ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Campaign
	for rows.Next() {
		c, err := scanCampaign(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// BelayCampaign sets running campaign id belaying and appends entry with
// kind LogKindCampaign and the campaign in its payload, in one
// transaction (#186). A campaign already belaying is left alone and
// nothing is logged; one that ended is ErrCampaignEnded, and a missing
// one sql.ErrNoRows. It reports whether it wrote.
func (s *Store) BelayCampaign(ctx context.Context, id string, entry LogEntry) (bool, error) {
	wrote := false
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var state string
		if err := tx.QueryRowContext(ctx, `SELECT state FROM campaigns WHERE id = ?`, id).Scan(&state); err != nil {
			return err
		}
		switch state {
		case CampaignEnded:
			return fmt.Errorf("campaign %s has ended: %w", id, ErrCampaignEnded)
		case CampaignBelaying:
			return nil
		}
		if _, err := tx.ExecContext(ctx, `UPDATE campaigns SET state = ? WHERE id = ?`, CampaignBelaying, id); err != nil {
			return err
		}
		wrote = true
		entry.Kind = LogKindCampaign
		var err error
		if entry.Payload, err = withField(entry.Payload, "campaign", id); err != nil {
			return err
		}
		_, err = s.appendLog(ctx, tx, entry)
		return err
	})
	return wrote, err
}

// OpenTaskCampaigns maps the ref of every task that hasn't landed or been
// dropped, in any campaign, to its campaign (#206): a pass leaves out, or
// waits on, an issue another campaign's open task holds.
func (s *Store) OpenTaskCampaigns(ctx context.Context) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT ref, campaign_id FROM campaign_tasks WHERE state NOT IN (?, ?)`,
		TaskLanded, TaskDropped)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var ref, id string
		if err := rows.Scan(&ref, &id); err != nil {
			return nil, err
		}
		out[ref] = id
	}
	return out, rows.Err()
}

// SetCampaignOpenHail records hail as campaign id's open campaign_pick, or
// clears it with "", with no log entry (#206, stage 4 plan section 10's
// belay reads it). A gen of 0 reads as 1. A campaign past gen, or already
// holding hail, is left alone. It reports whether it wrote; a missing
// campaign returns sql.ErrNoRows.
func (s *Store) SetCampaignOpenHail(ctx context.Context, id string, gen int, hail string) (bool, error) {
	gen = max(gen, 1)
	wrote := false
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var (
			cur int
			old string
		)
		if err := tx.QueryRowContext(ctx, `SELECT generation, open_hail FROM campaigns WHERE id = ?`, id).Scan(&cur, &old); err != nil {
			return err
		}
		if cur != gen || old == hail {
			return nil
		}
		_, err := tx.ExecContext(ctx, `UPDATE campaigns SET open_hail = ? WHERE id = ?`, hail, id)
		wrote = err == nil
		return err
	})
	return wrote, err
}
