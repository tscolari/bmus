package store

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

// A database made with stage 3's schema (testdata/schema-before-203.sql,
// schema.sql as it was) is refused with the fresh-database message, and
// the refusal adds none of stage 4's columns.
func TestOpenRejectsStage3Schema(t *testing.T) {
	t.Parallel()
	old, err := os.ReadFile(filepath.Join("testdata", "schema-before-203.sql"))
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), DBFile)
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	_, err = db.Exec(string(old))
	require.NoError(t, err)
	require.NoError(t, db.Close())

	_, err = Open(t.Context(), path)
	require.ErrorContains(t, err, "bridge.db predates the backlog campaigns (#203); delete "+path+
		" and start the bridge again, which makes a fresh database")

	db, err = sql.Open("sqlite", path)
	require.NoError(t, err)
	defer db.Close()
	require.NotContains(t, tableColumns(t, db, "campaigns"), "query")
	require.NotContains(t, tableColumns(t, db, "campaign_tasks"), "drop_requested")
}

// A new database has stage 4's columns with their defaults, and a
// campaign row written with none of them reads them back.
func TestStage4Schema(t *testing.T) {
	t.Parallel()
	s := openTest(t)
	campaigns := tableColumns(t, s.db, "campaigns")
	require.Equal(t, "TEXT notnull=1 default=''", campaigns["query"])
	require.Equal(t, "INTEGER notnull=1 default=2", campaigns["max_in_flight"])
	require.Equal(t, "TEXT notnull=1 default='command'", campaigns["pick"])
	require.Equal(t, "INTEGER notnull=1 default=1", campaigns["generation"])
	require.Equal(t, "TEXT notnull=1 default=''", campaigns["open_hail"])
	require.Equal(t, "TEXT notnull=1 default='{}'", campaigns["intake"])
	tasks := tableColumns(t, s.db, "campaign_tasks")
	require.Equal(t, "TEXT notnull=1 default=''", tasks["title"])
	require.Equal(t, "TEXT notnull=1 default=''", tasks["picked_by"])
	require.Equal(t, "TEXT notnull=1 default=''", tasks["drop_requested"])
	require.Equal(t, "TIMESTAMP notnull=0 default=NULL", tasks["created_at"])

	insertCampaign(t, s, "C-0001", "o/r#12")
	c, err := s.GetCampaign(t.Context(), "C-0001")
	require.NoError(t, err)
	require.Equal(t, []any{"", 2, PickCommand, 1, "", "{}"}, []any{c.Query, c.MaxInFlight, c.Pick, c.Generation, c.OpenHail, c.Intake})
	tk, err := s.GetTask(t.Context(), "C-0001", "o/r#12")
	require.NoError(t, err)
	require.Equal(t, []any{"", "", ""}, []any{tk.Title, tk.PickedBy, tk.DropRequested})
	require.True(t, tk.CreatedAt.IsZero())
}

// InsertCampaign inserts a campaign with no task, generation 1, its
// query, limit and pick, defaulting the limit and pick, with one entry. A
// limit outside 1 to 10, an unknown pick and an id that isn't the next
// are refused, writing nothing.
func TestInsertCampaign(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := openTest(t)
	base := Campaign{Land: "push", Repo: "app", BaseRef: "main", Division: "eng", ReviewDivision: "science", MaxRounds: 3}
	for _, bad := range []Campaign{{MaxInFlight: 11}, {MaxInFlight: -1}, {Pick: "random"}, {ID: "C-0002"}} {
		c := base
		c.ID, c.MaxInFlight, c.Pick = "C-0001", bad.MaxInFlight, bad.Pick
		if bad.ID != "" {
			c.ID = bad.ID
		}
		require.Error(t, s.InsertCampaign(ctx, c, LogEntry{Text: "x"}), "%+v", bad)
	}
	all, err := s.ListCampaigns(ctx)
	require.NoError(t, err)
	require.Empty(t, all)

	c := base
	c.ID = "C-0001"
	require.NoError(t, s.InsertCampaign(ctx, c, LogEntry{Text: "campaign C-0001 started"}))
	c.ID, c.Query, c.MaxInFlight, c.Pick = "C-0002", `{"labels":["backlog"]}`, 10, PickRanked
	require.NoError(t, s.InsertCampaign(ctx, c, LogEntry{Text: "campaign C-0002 started"}))
	got, err := s.GetCampaign(ctx, "C-0001")
	require.NoError(t, err)
	require.Equal(t, []any{CampaignRunning, "", DefaultMaxInFlight, PickCommand, 1, "{}"},
		[]any{got.State, got.Query, got.MaxInFlight, got.Pick, got.Generation, got.Intake})
	got, err = s.GetCampaign(ctx, "C-0002")
	require.NoError(t, err)
	require.Equal(t, []any{`{"labels":["backlog"]}`, 10, PickRanked}, []any{got.Query, got.MaxInFlight, got.Pick})
	tasks, err := s.CampaignTasks(ctx, "C-0001")
	require.NoError(t, err)
	require.Empty(t, tasks)
	entries, err := s.ListLog(ctx, 0)
	require.NoError(t, err)
	require.Len(t, entries, 2)
	require.Equal(t, LogKindCampaign, entries[0].Kind)
	require.JSONEq(t, `{"campaign":"C-0001"}`, string(entries[0].Payload))
}

// newCampaign inserts campaign id over repo app with max_in_flight limit.
func newCampaign(t *testing.T, s *Store, id string, limit int) {
	t.Helper()
	require.NoError(t, s.InsertCampaign(t.Context(), Campaign{ID: id, Land: "push", Repo: "app", BaseRef: "main", Division: "eng",
		ReviewDivision: "science", MaxRounds: 3, MaxInFlight: limit}, LogEntry{Text: "campaign " + id + " started"}))
}

// newTask inserts campaign id's working task ref, on a branch named after
// it, and fails the test on any error.
func newTask(t *testing.T, s *Store, id, ref string) {
	t.Helper()
	wrote, err := s.InsertTask(t.Context(), CampaignTask{CampaignID: id, Ref: ref, Branch: "campaign/" + id + "/" + ref,
		Title: "do " + ref, PickedBy: "H-0001"}, LogEntry{Text: "campaign " + id + " picked " + ref})
	require.NoError(t, err)
	require.True(t, wrote)
}

// setState sets campaign id's task ref to state through SetTask.
func setState(t *testing.T, s *Store, id, ref, state string) {
	t.Helper()
	tk, err := s.GetTask(t.Context(), id, ref)
	require.NoError(t, err)
	tk.State = state
	_, err = s.SetTask(t.Context(), tk, LogEntry{})
	require.NoError(t, err)
}

// logCount is the number of log entries after id.
func logCount(t *testing.T, s *Store, after int64) int {
	t.Helper()
	entries, err := s.ListLog(t.Context(), after)
	require.NoError(t, err)
	return len(entries)
}

// InsertTask writes the task's workflow id, round 1, the campaign's
// max_rounds, a clipped one-line title, picked_by and created_at, with
// one entry, and a re-run writes nothing. It refuses past the limit
// counting queued tasks, where a stalled task frees its slot, and refuses
// a ref in an open task, a branch an open task on the repo holds, an
// ended or belaying campaign, a state other than working or dropped and
// a missing campaign. A dropped task goes in with no slot and no checks.
func TestInsertTask(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := openTest(t)
	newCampaign(t, s, "C-0001", 2)
	last, err := s.LastLogID(ctx)
	require.NoError(t, err)

	long := "Fix\tthe\nparser  " + strings.Repeat("é", 120)
	wrote, err := s.InsertTask(ctx, CampaignTask{CampaignID: "C-0001", Ref: "o/r#1", Branch: "campaign/C-0001/o-r-1",
		Title: long, PickedBy: "H-0031"}, LogEntry{Text: "campaign C-0001 picked o/r#1 on H-0031 (Command)"})
	require.NoError(t, err)
	require.True(t, wrote)
	tk, err := s.GetTask(ctx, "C-0001", "o/r#1")
	require.NoError(t, err)
	require.Equal(t, []any{TaskWorkflowID("C-0001", "o/r#1"), TaskWorking, 1, 3, "campaign/C-0001/o-r-1", "H-0031", ""},
		[]any{tk.WorkflowID, tk.State, tk.Round, tk.MaxRounds, tk.Branch, tk.PickedBy, tk.DropRequested})
	require.False(t, tk.CreatedAt.IsZero())
	require.True(t, strings.HasPrefix(tk.Title, "Fix the parser é"), tk.Title)
	require.LessOrEqual(t, len(tk.Title), 200)
	require.Equal(t, 199, len(tk.Title), "cut at a character's start")
	entries, err := s.ListLog(ctx, last)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, LogKindCampaign, entries[0].Kind)
	require.JSONEq(t, `{"campaign":"C-0001","ref":"o/r#1"}`, string(entries[0].Payload))
	last = entries[0].ID

	wrote, err = s.InsertTask(ctx, CampaignTask{CampaignID: "C-0001", Ref: "o/r#1", Branch: "x"}, LogEntry{Text: "again"})
	require.NoError(t, err)
	require.False(t, wrote, "a re-run writes nothing")

	var ote *OpenTaskError
	_, err = s.InsertTask(ctx, CampaignTask{CampaignID: "C-0001", Ref: "o/r#1", Branch: "y"}, LogEntry{Text: "x"})
	require.NoError(t, err, "the campaign's own task is a re-run")
	newCampaign(t, s, "C-0002", 2)
	last, err = s.LastLogID(ctx)
	require.NoError(t, err)
	_, err = s.InsertTask(ctx, CampaignTask{CampaignID: "C-0002", Ref: "o/r#1", Branch: "z"}, LogEntry{Text: "x"})
	require.ErrorAs(t, err, &ote)
	var bte *BranchTakenError
	_, err = s.InsertTask(ctx, CampaignTask{CampaignID: "C-0001", Ref: "o/r#2", Branch: "campaign/C-0001/o-r-1"}, LogEntry{Text: "x"})
	require.ErrorAs(t, err, &bte)
	require.Equal(t, "branch campaign/C-0001/o-r-1 on repo app is campaign C-0001's, whose task o/r#1 is open", bte.Error())
	_, err = s.InsertTask(ctx, CampaignTask{CampaignID: "C-0001", Ref: "o/r#2", State: TaskStalled, Branch: "b"}, LogEntry{Text: "x"})
	require.ErrorIs(t, err, ErrTaskState)
	_, err = s.InsertTask(ctx, CampaignTask{CampaignID: "C-0009", Ref: "o/r#2", Branch: "b"}, LogEntry{Text: "x"})
	require.ErrorIs(t, err, sql.ErrNoRows)
	require.Zero(t, logCount(t, s, last))

	// The limit: o/r#1 and o/r#2 hold both slots.
	newTask(t, s, "C-0001", "o/r#2")
	last, err = s.LastLogID(ctx)
	require.NoError(t, err)
	_, err = s.InsertTask(ctx, CampaignTask{CampaignID: "C-0001", Ref: "o/r#3", Branch: "b3"}, LogEntry{Text: "x"})
	require.ErrorIs(t, err, ErrNoSlot)
	require.ErrorContains(t, err, "campaign C-0001 has 2 in flight and 0 queued of 2")
	// A dropped task takes no slot and skips the checks: its branch is
	// o/r#1's.
	wrote, err = s.InsertTask(ctx, CampaignTask{CampaignID: "C-0001", Ref: "o/r#4", State: TaskDropped,
		Why: "branch campaign/C-0001/o-r-1 is taken", Branch: "campaign/C-0001/o-r-1"}, LogEntry{Text: "o/r#4 dropped"})
	require.NoError(t, err)
	require.True(t, wrote)
	tk, err = s.GetTask(ctx, "C-0001", "o/r#4")
	require.NoError(t, err)
	require.Equal(t, []any{TaskDropped, "branch campaign/C-0001/o-r-1 is taken"}, []any{tk.State, tk.Why})
	wrote, err = s.InsertTask(ctx, CampaignTask{CampaignID: "C-0001", Ref: "o/r#4", Branch: "b4"}, LogEntry{Text: "x"})
	require.NoError(t, err)
	require.False(t, wrote, "a dropped task keeps its ref out")
	require.Equal(t, 1, logCount(t, s, last))

	// A stall frees its slot, and a queued task holds one for its retry.
	setState(t, s, "C-0001", "o/r#2", TaskStalled)
	newTask(t, s, "C-0001", "o/r#3")
	_, took, err := s.TakeTaskSlot(ctx, "C-0001", "o/r#2", TaskFixing)
	require.NoError(t, err)
	require.False(t, took)
	setState(t, s, "C-0001", "o/r#1", TaskLanded)
	_, err = s.InsertTask(ctx, CampaignTask{CampaignID: "C-0001", Ref: "o/r#5", Branch: "b5"}, LogEntry{Text: "x"})
	require.ErrorIs(t, err, ErrNoSlot, "1 holding and 1 queued of 2")
	require.ErrorContains(t, err, "1 in flight and 1 queued of 2")
	_, took, err = s.TakeTaskSlot(ctx, "C-0001", "o/r#2", TaskFixing)
	require.NoError(t, err)
	require.True(t, took)
	setState(t, s, "C-0001", "o/r#3", TaskDropped)
	newTask(t, s, "C-0001", "o/r#5")

	// An ended or belaying campaign takes no task.
	_, err = s.BelayCampaign(ctx, "C-0002", LogEntry{Text: "belayed"})
	require.NoError(t, err)
	_, err = s.InsertTask(ctx, CampaignTask{CampaignID: "C-0002", Ref: "o/r#7", Branch: "b7"}, LogEntry{Text: "x"})
	require.ErrorIs(t, err, ErrCampaignBelaying)
	_, err = s.EndCampaign(ctx, "C-0002", LogEntry{Text: "ended"})
	require.NoError(t, err)
	_, err = s.InsertTask(ctx, CampaignTask{CampaignID: "C-0002", Ref: "o/r#7", Branch: "b7"}, LogEntry{Text: "x"})
	require.ErrorIs(t, err, ErrCampaignEnded)
}

// TakeTaskSlot counts holding tasks only: a stalled task takes a slot
// another task is queued for, and moves to the state asked. With no slot
// it queues the task, logged once, and a queued task takes the next
// slot. A re-run on a holding task writes nothing; a landed task and a
// state that holds no slot are refused.
func TestTakeTaskSlot(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := openTest(t)
	newCampaign(t, s, "C-0001", 2)
	for _, ref := range []string{"o/r#1", "o/r#2"} {
		newTask(t, s, "C-0001", ref)
	}
	setState(t, s, "C-0001", "o/r#1", TaskStalled)
	newTask(t, s, "C-0001", "o/r#3")
	last, err := s.LastLogID(ctx)
	require.NoError(t, err)

	// 2 of 2 holding: o/r#1 queues, once.
	for range 2 {
		tk, took, err := s.TakeTaskSlot(ctx, "C-0001", "o/r#1", TaskWorking)
		require.NoError(t, err)
		require.False(t, took)
		require.Equal(t, TaskQueued, tk.State)
	}
	entries, err := s.ListLog(ctx, last)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, "o/r#1 waits for a slot to retry (2 of 2 in flight)", entries[0].Text)
	require.Equal(t, LogKindCampaign, entries[0].Kind)
	require.JSONEq(t, `{"campaign":"C-0001","ref":"o/r#1","round":1}`, string(entries[0].Payload))
	last = entries[0].ID

	// o/r#2 stalls: 1 holding and 1 queued. o/r#2's retry takes the slot,
	// counting holding tasks only, as reviewing.
	setState(t, s, "C-0001", "o/r#2", TaskStalled)
	tk, took, err := s.TakeTaskSlot(ctx, "C-0001", "o/r#2", TaskReviewing)
	require.NoError(t, err)
	require.True(t, took)
	require.Equal(t, TaskReviewing, tk.State)
	tk, took, err = s.TakeTaskSlot(ctx, "C-0001", "o/r#2", TaskWorking)
	require.NoError(t, err)
	require.True(t, took, "a re-run finds the slot taken")
	require.Equal(t, TaskReviewing, tk.State, "and leaves the state")
	got, err := s.GetTask(ctx, "C-0001", "o/r#2")
	require.NoError(t, err)
	require.Equal(t, TaskReviewing, got.State)

	// o/r#3 lands: the queued o/r#1 takes its slot.
	setState(t, s, "C-0001", "o/r#3", TaskLanded)
	tk, took, err = s.TakeTaskSlot(ctx, "C-0001", "o/r#1", TaskFixing)
	require.NoError(t, err)
	require.True(t, took)
	require.Equal(t, TaskFixing, tk.State)
	require.Zero(t, logCount(t, s, last), "a take logs nothing")

	_, _, err = s.TakeTaskSlot(ctx, "C-0001", "o/r#3", TaskWorking)
	require.ErrorIs(t, err, ErrTaskState)
	_, _, err = s.TakeTaskSlot(ctx, "C-0001", "o/r#1", TaskQueued)
	require.ErrorIs(t, err, ErrTaskState)
	_, _, err = s.TakeTaskSlot(ctx, "C-0001", "o/r#9", TaskWorking)
	require.ErrorIs(t, err, sql.ErrNoRows)
}

// Two queued tasks racing for one free slot get one between them, whether
// they share a store or go through two stores on one database.
func TestTakeTaskSlotRace(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), DBFile)
	s, err := Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	s2, err := Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s2.Close()) })
	newCampaign(t, s, "C-0001", 1)
	for _, ref := range []string{"o/r#1", "o/r#2"} {
		newTask(t, s, "C-0001", ref)
		setState(t, s, "C-0001", ref, TaskStalled)
	}

	for i := range 20 {
		_, err := s.db.ExecContext(ctx, `UPDATE campaign_tasks SET state = ? WHERE campaign_id = 'C-0001'`, TaskQueued)
		require.NoError(t, err)
		stores := []*Store{s, s}
		if i%2 == 1 {
			stores[1] = s2
		}
		var (
			wg    sync.WaitGroup
			start = make(chan struct{})
			took  [2]bool
			errs  [2]error
		)
		for j, ref := range []string{"o/r#1", "o/r#2"} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, took[j], errs[j] = stores[j].TakeTaskSlot(ctx, "C-0001", ref, TaskWorking)
			}()
		}
		close(start)
		wg.Wait()
		require.NoError(t, errs[0])
		require.NoError(t, errs[1])
		require.NotEqual(t, took[0], took[1], "run %d: one of the two takes the slot", i)
		var holding, queued int
		require.NoError(t, s.db.QueryRowContext(ctx, `SELECT COUNT(*) FILTER (WHERE state = ?), COUNT(*) FILTER (WHERE state = ?)
			FROM campaign_tasks`, TaskWorking, TaskQueued).Scan(&holding, &queued))
		require.Equal(t, []int{1, 1}, []int{holding, queued})
	}
}

// RequestTaskDrop sets the open task's drop_requested with one entry, and
// a second request writes nothing; a landed or dropped task, or a ref
// with no task, is left alone. SetTask keeps drop_requested, the title,
// picked_by and created_at as they were.
func TestRequestTaskDrop(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := openTest(t)
	newCampaign(t, s, "C-0001", 3)
	for _, ref := range []string{"o/r#1", "o/r#2", "o/r#3"} {
		newTask(t, s, "C-0001", ref)
	}
	setState(t, s, "C-0001", "o/r#2", TaskLanded)
	setState(t, s, "C-0001", "o/r#3", TaskDropped)
	stale, err := s.GetTask(ctx, "C-0001", "o/r#1")
	require.NoError(t, err)
	last, err := s.LastLogID(ctx)
	require.NoError(t, err)

	entry := LogEntry{Text: "o/r#1: issue discarded on H-0012; the task drops", Payload: json.RawMessage(`{"hail":"H-0012"}`)}
	for i := range 2 {
		id, wrote, err := s.RequestTaskDrop(ctx, "o/r#1", "issue discarded on H-0012", entry)
		require.NoError(t, err)
		require.Equal(t, "C-0001", id)
		require.Equal(t, i == 0, wrote)
	}
	entries, err := s.ListLog(ctx, last)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, LogKindCampaign, entries[0].Kind)
	require.Equal(t, entry.Text, entries[0].Text)
	require.JSONEq(t, `{"hail":"H-0012","campaign":"C-0001","ref":"o/r#1"}`, string(entries[0].Payload))
	last = entries[0].ID

	for _, ref := range []string{"o/r#2", "o/r#3", "o/r#9"} {
		id, wrote, err := s.RequestTaskDrop(ctx, ref, "issue discarded on H-0013", LogEntry{Text: "x"})
		require.NoError(t, err)
		require.Empty(t, id, ref)
		require.False(t, wrote, ref)
	}
	for _, ref := range []string{"o/r#2", "o/r#3"} {
		tk, err := s.GetTask(ctx, "C-0001", ref)
		require.NoError(t, err)
		require.Empty(t, tk.DropRequested, ref)
	}
	require.Zero(t, logCount(t, s, last))
	_, _, err = s.RequestTaskDrop(ctx, "o/r#1", "", LogEntry{Text: "x"})
	require.Error(t, err)

	// The task workflow's next write, from a row read before the request,
	// with every insert-time column changed, leaves them as they were.
	stale.State, stale.Head = TaskReviewing, "ORD-0001"
	stale.Title, stale.PickedBy, stale.CreatedAt = "other", "H-9999", stale.CreatedAt.Add(-1)
	wrote, err := s.SetTask(ctx, stale, LogEntry{Text: "o/r#1 round 1 done"})
	require.NoError(t, err)
	require.True(t, wrote)
	got, err := s.GetTask(ctx, "C-0001", "o/r#1")
	require.NoError(t, err)
	require.Equal(t, []any{TaskReviewing, "ORD-0001", "issue discarded on H-0012", "do o/r#1", "H-0001"},
		[]any{got.State, got.Head, got.DropRequested, got.Title, got.PickedBy})
	require.False(t, got.CreatedAt.Equal(stale.CreatedAt))
	wrote, err = s.SetTask(ctx, stale, LogEntry{Text: "again"})
	require.NoError(t, err)
	require.False(t, wrote, "insert-time columns aren't SetTask's to compare")
}

// NextCampaignGeneration moves the generation once, logging it, and a
// re-run or a stale generation writes nothing. Generation 0 reads as 1.
func TestNextCampaignGeneration(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := openTest(t)
	newCampaign(t, s, "C-0001", 2)
	last, err := s.LastLogID(ctx)
	require.NoError(t, err)
	for i := range 2 {
		wrote, err := s.NextCampaignGeneration(ctx, "C-0001", 0, LogEntry{Text: "campaign C-0001 continues as generation 2"})
		require.NoError(t, err)
		require.Equal(t, i == 0, wrote)
	}
	wrote, err := s.NextCampaignGeneration(ctx, "C-0001", 2, LogEntry{Text: "campaign C-0001 continues as generation 3"})
	require.NoError(t, err)
	require.True(t, wrote)
	wrote, err = s.NextCampaignGeneration(ctx, "C-0001", 2, LogEntry{Text: "again"})
	require.NoError(t, err)
	require.False(t, wrote)
	c, err := s.GetCampaign(ctx, "C-0001")
	require.NoError(t, err)
	require.Equal(t, 3, c.Generation)
	entries, err := s.ListLog(ctx, last)
	require.NoError(t, err)
	require.Len(t, entries, 2)
	require.Equal(t, LogKindCampaign, entries[1].Kind)
	require.JSONEq(t, `{"campaign":"C-0001","generation":3}`, string(entries[1].Payload))
	_, err = s.NextCampaignGeneration(ctx, "C-0009", 1, LogEntry{Text: "x"})
	require.ErrorIs(t, err, sql.ErrNoRows)
}

// SetCampaignIntake writes the summary for the current generation, once
// per change and with no log entry; a stale generation writes nothing,
// and a summary that isn't JSON is refused.
func TestSetCampaignIntake(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := openTest(t)
	newCampaign(t, s, "C-0001", 2)
	last, err := s.LastLogID(ctx)
	require.NoError(t, err)
	summary := json.RawMessage(`{"holding":1,"queued":0}`)
	for i := range 2 {
		wrote, err := s.SetCampaignIntake(ctx, "C-0001", 1, summary)
		require.NoError(t, err)
		require.Equal(t, i == 0, wrote)
	}
	_, err = s.NextCampaignGeneration(ctx, "C-0001", 1, LogEntry{Text: "next"})
	require.NoError(t, err)
	wrote, err := s.SetCampaignIntake(ctx, "C-0001", 1, json.RawMessage(`{"stale":true}`))
	require.NoError(t, err)
	require.False(t, wrote)
	_, err = s.SetCampaignIntake(ctx, "C-0001", 2, json.RawMessage(`{`))
	require.Error(t, err)
	c, err := s.GetCampaign(ctx, "C-0001")
	require.NoError(t, err)
	require.Equal(t, string(summary), c.Intake)
	require.Equal(t, 1, logCount(t, s, last), "only the generation's entry")
	_, err = s.SetCampaignIntake(ctx, "C-0009", 1, summary)
	require.ErrorIs(t, err, sql.ErrNoRows)
}

func TestCampaignWorkflowID(t *testing.T) {
	t.Parallel()
	require.Equal(t, "campaign/C-0001", CampaignWorkflowID("C-0001", 0))
	require.Equal(t, "campaign/C-0001", CampaignWorkflowID("C-0001", 1))
	require.Equal(t, "campaign/C-0001/gen/2", CampaignWorkflowID("C-0001", 2))
	require.Equal(t, "campaign/C-0001/gen/12", CampaignWorkflowID("C-0001", 12))
}

// OpenTaskCampaigns maps every open task's ref to its campaign and leaves
// landed and dropped tasks out (#206).
func TestOpenTaskCampaigns(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := openTest(t)
	newCampaign(t, s, "C-0001", 3)
	newCampaign(t, s, "C-0002", 3)
	newTask(t, s, "C-0001", "o/r#1")
	newTask(t, s, "C-0001", "o/r#2")
	newTask(t, s, "C-0002", "o/r#3")
	newTask(t, s, "C-0002", "o/r#4")
	setState(t, s, "C-0001", "o/r#2", TaskLanded)
	setState(t, s, "C-0002", "o/r#4", TaskDropped)
	got, err := s.OpenTaskCampaigns(ctx)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"o/r#1": "C-0001", "o/r#3": "C-0002"}, got)
}

// SetCampaignOpenHail records and clears the open pick, once per value,
// only in the campaign's generation, with no log entry (#206).
func TestSetCampaignOpenHail(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := openTest(t)
	newCampaign(t, s, "C-0001", 2)
	last, err := s.LastLogID(ctx)
	require.NoError(t, err)
	for i := range 2 {
		wrote, err := s.SetCampaignOpenHail(ctx, "C-0001", 0, "H-0001")
		require.NoError(t, err)
		require.Equal(t, i == 0, wrote)
	}
	c, err := s.GetCampaign(ctx, "C-0001")
	require.NoError(t, err)
	require.Equal(t, "H-0001", c.OpenHail)
	wrote, err := s.SetCampaignOpenHail(ctx, "C-0001", 1, "")
	require.NoError(t, err)
	require.True(t, wrote)
	_, err = s.NextCampaignGeneration(ctx, "C-0001", 1, LogEntry{Text: "next"})
	require.NoError(t, err)
	wrote, err = s.SetCampaignOpenHail(ctx, "C-0001", 1, "H-0002")
	require.NoError(t, err)
	require.False(t, wrote, "a stale generation writes nothing")
	c, err = s.GetCampaign(ctx, "C-0001")
	require.NoError(t, err)
	require.Empty(t, c.OpenHail)
	require.Equal(t, 1, logCount(t, s, last), "only the generation's entry")
	_, err = s.SetCampaignOpenHail(ctx, "C-0009", 1, "H-0001")
	require.ErrorIs(t, err, sql.ErrNoRows)
}
