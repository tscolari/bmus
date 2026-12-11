package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dbos-inc/dbos-transact-golang/dbos"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tscolari/bmus/internal/comms"
	"github.com/tscolari/bmus/internal/regs"
	"github.com/tscolari/bmus/internal/store"
	"github.com/tscolari/bmus/internal/tracker"
)

// The intake loop's tests (#206, stage 4 plan Verification 5 and 6), on
// fake beams whose tours never provision: the tasks a pass starts create
// their work orders, which wait in eng's pool.

// newIntakeRig is a campaign rig with no campaign: the test inserts one
// with startIntake. The fake tracker holds #1, "Fix the flake", with no
// label.
func newIntakeRig(t *testing.T, o campaignOpts) *campaignRig {
	t.Helper()
	o.noCampaign = true
	return newCampaignRig(t, o)
}

// startIntake inserts the next campaign over q, with limit tasks in
// flight and pick mode pick, on repo app from main with work in eng, and
// starts its workflow. It returns the campaign's id.
func (g *campaignRig) startIntake(q CampaignQuery, limit int, pick string) string {
	g.t.Helper()
	ctx := g.t.Context()
	id, err := g.d.store.NextCampaignID(ctx)
	require.NoError(g.t, err)
	require.NoError(g.t, g.d.store.InsertCampaign(ctx, store.Campaign{ID: id, Land: "push", Repo: "app", BaseRef: "main",
		Division: "eng", ReviewDivision: "science", MaxRounds: 3, Query: q.JSON(), MaxInFlight: limit, Pick: pick},
		store.LogEntry{Text: "campaign " + id + " started"}))
	require.NoError(g.t, g.d.startCampaign(id, 1))
	return id
}

// campaignRow is campaign id's row.
func (g *campaignRig) campaignRow(id string) store.Campaign {
	g.t.Helper()
	c, err := g.d.store.GetCampaign(g.t.Context(), id)
	require.NoError(g.t, err)
	return c
}

// pickHails are the campaign_pick hails in every state, oldest first.
func (g *campaignRig) pickHails() []store.Hail {
	g.t.Helper()
	hails, err := g.d.store.ListHails(g.t.Context(), "")
	require.NoError(g.t, err)
	var out []store.Hail
	for _, h := range hails {
		if h.Category == regs.CategoryCampaignPick {
			out = append(out, h)
		}
	}
	return out
}

// waitPick waits for the open pick raised under pick-<n> and returns it
// with its context.
func (g *campaignRig) waitPick(n int) (store.Hail, CampaignPickContext) {
	g.t.Helper()
	var h store.Hail
	require.EventuallyWithT(g.t, func(c *assert.CollectT) {
		hails, err := g.d.store.ListHails(g.t.Context(), store.HailOpen)
		require.NoError(c, err)
		h = store.Hail{}
		for _, x := range hails {
			if x.Category == regs.CategoryCampaignPick && x.RaiseKey == campaignPickKey(n) {
				h = x
			}
		}
		require.NotEmpty(c, h.ID)
	}, 30*time.Second, 20*time.Millisecond)
	var pc CampaignPickContext
	require.NoError(g.t, json.Unmarshal(h.Context, &pc))
	return h, pc
}

// steps counts workflow wf's steps named name.
func (g *campaignRig) steps(wf, name string) int {
	g.t.Helper()
	steps, err := dbos.GetWorkflowSteps(g.d.dbos, wf)
	require.NoError(g.t, err)
	n := 0
	for _, s := range steps {
		if s.StepName == name {
			n++
		}
	}
	return n
}

// waitSteps waits until workflow wf has recorded at least n steps named
// name.
func (g *campaignRig) waitSteps(wf, name string, n int) {
	g.t.Helper()
	require.Eventually(g.t, func() bool {
		steps, err := dbos.GetWorkflowSteps(g.d.dbos, wf)
		if err != nil {
			return false
		}
		k := 0
		for _, s := range steps {
			if s.StepName == name {
				k++
			}
		}
		return k >= n
	}, 30*time.Second, 20*time.Millisecond)
}

// waitTask waits for campaign id's task for ref and returns its row.
func (g *campaignRig) waitTask(id, ref string) store.CampaignTask {
	g.t.Helper()
	var tk store.CampaignTask
	require.EventuallyWithT(g.t, func(c *assert.CollectT) {
		var err error
		tk, err = g.d.store.GetTask(g.t.Context(), id, ref)
		require.NoError(c, err)
	}, 30*time.Second, 20*time.Millisecond)
	return tk
}

// tasksOf are campaign id's tasks by ref.
func (g *campaignRig) tasksOf(id string) map[string]store.CampaignTask {
	g.t.Helper()
	ts, err := g.d.store.CampaignTasks(g.t.Context(), id)
	require.NoError(g.t, err)
	out := map[string]store.CampaignTask{}
	for _, t := range ts {
		out[t.Ref] = t
	}
	return out
}

// campaignResult waits for workflow wf to end and returns its result.
func (g *campaignRig) campaignResult(wf string) CampaignResult {
	g.t.Helper()
	h, err := dbos.RetrieveWorkflow[CampaignResult](g.d.dbos, wf)
	require.NoError(g.t, err)
	res, err := h.GetResult(dbos.WithHandleTimeout(60 * time.Second))
	require.NoError(g.t, err)
	return res
}

// countText counts the campaign entries whose text is text.
func (g *campaignRig) countText(text string) int {
	g.t.Helper()
	n := 0
	for _, x := range g.texts() {
		if x == text {
			n++
		}
	}
	return n
}

// Plan Verification 5: an empty pick on an unchanged offer raises
// nothing however many passes run; a filed issue, with the findings
// workflow's wake, raises the next pick, whose open hail the campaign
// records; a picked issue closed meanwhile is skipped with a log, and
// the other one picked starts with the pick as its picker.
func TestCampaignIntakePick(t *testing.T) {
	t.Parallel()
	g := newIntakeRig(t, campaignOpts{})
	backlog := []string{"backlog"}
	two := g.fake.Add(tracker.Item{Title: "Second", Body: "two", Labels: backlog})
	three := g.fake.Add(tracker.Item{Title: "Third", Body: "three", Labels: backlog})
	id := g.startIntake(CampaignQuery{Labels: backlog}, 2, store.PickCommand)
	wf := store.CampaignWorkflowID(id, 1)

	h1, pc := g.waitPick(1)
	require.Equal(t, "Pick up to 2 of 2 ready issues for campaign C-0001: answer pick to take the first 2 as listed, "+
		"none to take nothing now, or a JSON list of issue numbers, such as [3, 1].", h1.Question)
	require.Equal(t, []string{two, three}, []string{pc.Candidates[0].Ref, pc.Candidates[1].Ref}, "oldest first")
	require.Equal(t, 2, pc.Free)
	require.Equal(t, wf, h1.DeliverTo)
	require.Eventually(t, func() bool { return g.campaignRow(id).OpenHail == h1.ID }, 30*time.Second, 20*time.Millisecond)
	g.answer(h1.ID, "none")

	g.waitSteps(wf, "pick-closed", 1)
	passes := g.steps(wf, "intake")
	g.waitSteps(wf, "intake", passes+3)
	require.Len(t, g.pickHails(), 1, "an unchanged offer raises nothing")
	require.Empty(t, g.campaignRow(id).OpenHail)
	require.Empty(t, g.tasksOf(id))
	var sum CampaignIntakeSummary
	require.NoError(t, json.Unmarshal([]byte(g.campaignRow(id).Intake), &sum))
	require.Equal(t, []string{two, three}, sum.Ready)
	require.Equal(t, 1, sum.Generation)

	four := g.fake.Add(tracker.Item{Title: "Fourth\nline", Body: "four", Labels: backlog})
	require.NoError(t, g.d.wakeCampaigns(t.Context(), wakeIssuesFiled))
	h2, pc := g.waitPick(2)
	require.Len(t, pc.Candidates, 3)
	require.Equal(t, four, pc.Candidates[2].Ref)
	require.Eventually(t, func() bool { return g.campaignRow(id).OpenHail == h2.ID }, 30*time.Second, 20*time.Millisecond)
	require.NoError(t, g.fake.Close(t.Context(), two, ""))
	g.answer(h2.ID, "[1, 3]")

	tk := g.waitTask(id, four)
	require.Equal(t, store.TaskWorking, tk.State)
	require.Equal(t, h2.ID, tk.PickedBy)
	require.Equal(t, "Fourth line", tk.Title)
	require.Equal(t, "campaign/C-0001/-4", tk.Branch)
	g.waitText("campaign C-0001 picked " + four + " on " + h2.ID + " (the captain): Fourth line")
	require.Contains(t, g.texts(), "campaign C-0001 skipped "+two+": closed since the intake")
	require.NotContains(t, g.tasksOf(id), two)
	require.Eventually(t, func() bool { return len(workflows(t, g.d, store.TaskWorkflowID(id, four))) == 1 },
		30*time.Second, 20*time.Millisecond)
	require.Eventually(t, func() bool { return g.campaignRow(id).OpenHail == "" }, 30*time.Second, 20*time.Millisecond)
}

// More ready issues than one pick offers: an answered none raises
// nothing on the passes after, because the issues past the fitted offer
// never count as new. The intake's recorded result carries labels and a
// cut body for the offered issues only.
func TestCampaignPickPastOffer(t *testing.T) {
	t.Parallel()
	g := newIntakeRig(t, campaignOpts{})
	backlog := []string{"backlog"}
	body := strings.Repeat("b", 2*maxPickBody)
	for i := range maxPickCandidates + 5 {
		g.fake.Add(tracker.Item{Title: fmt.Sprintf("Issue %d", i), Body: body, Labels: backlog})
	}
	id := g.startIntake(CampaignQuery{Labels: backlog}, 2, store.PickCommand)
	wf := store.CampaignWorkflowID(id, 1)

	h, pc := g.waitPick(1)
	require.Len(t, pc.Candidates, maxPickCandidates)
	require.Equal(t, 5, pc.Omitted)
	g.answer(h.ID, "none")
	g.waitSteps(wf, "pick-closed", 1)
	g.waitSteps(wf, "intake", g.steps(wf, "intake")+3)
	require.Len(t, g.pickHails(), 1, "the omitted issues are no new offer")

	steps, err := dbos.GetWorkflowSteps(g.d.dbos, wf)
	require.NoError(t, err)
	var it campaignIntake
	for _, st := range steps {
		if st.StepName == "intake" {
			out, ok := st.Output.(string)
			require.True(t, ok, "%T", st.Output)
			require.NoError(t, json.Unmarshal([]byte(out), &it))
		}
	}
	require.Len(t, it.Ready, maxPickCandidates+5)
	for i, c := range it.Ready {
		if i < maxPickCandidates {
			require.Len(t, c.Body, maxPickBody)
			require.Equal(t, backlog, c.Labels)
		} else {
			require.Empty(t, c.Body)
			require.Empty(t, c.Labels)
			require.NotEmpty(t, c.Title)
		}
	}
}

// Plan Verification 5: Command's pick is acted on only after its
// countermand window, and a captain's countermand inside the window is
// what the campaign acts on. Command's decision is written as decideCommand
// would store it, with the plan's 8s window, since the fake beams carry
// no Command.
func TestCampaignIntakeCountermandWindow(t *testing.T) {
	t.Parallel()
	g := newIntakeRig(t, campaignOpts{})
	backlog := []string{"backlog"}
	two := g.fake.Add(tracker.Item{Title: "Second", Labels: backlog})
	three := g.fake.Add(tracker.Item{Title: "Third", Labels: backlog})
	id := g.startIntake(CampaignQuery{Labels: backlog}, 2, store.PickCommand)
	wf := store.CampaignWorkflowID(id, 1)

	h, _ := g.waitPick(1)
	until := time.Now().Add(8 * time.Second).UTC() // the plan's window
	_, err := campaignDB(t, g.home).ExecContext(t.Context(), `UPDATE hails SET status = 'decided', decision = '[1]',
		decided_by = ?, original_decided_by = ?, decided_at = ?, countermand_until = ? WHERE id = ?`, comms.DecidedByCommand,
		comms.DecidedByCommand, time.Now().UTC(), until, h.ID)
	require.NoError(t, err)
	require.NoError(t, dbos.Send(g.d.dbos, wf, h.ID, hailClosedTopic))
	g.waitSteps(wf, "campaign-window", 1)
	require.Empty(t, g.tasksOf(id), "nothing starts inside the window")
	_, err = g.d.CountermandHail(t.Context(), h.ID, "[2]", nil, "the third first")
	require.NoError(t, err)

	tk := g.waitTask(id, three)
	require.False(t, tk.CreatedAt.Before(until), "started at %s, before the window's end %s", tk.CreatedAt, until)
	require.Equal(t, h.ID, tk.PickedBy)
	require.NotContains(t, g.tasksOf(id), two)
	g.waitText("campaign C-0001 picked " + three + " on " + h.ID + " (the captain): Third")
}

// Plan Verification 5: a refs campaign starts its refs in the captain's
// order with no hail, and a ref whose branch is already on the remote
// goes in dropped with the reason, which keeps it out after.
func TestCampaignRefsInOrder(t *testing.T) {
	t.Parallel()
	g := newIntakeRig(t, campaignOpts{})
	two := g.fake.Add(tracker.Item{Title: "Second"})
	three := g.fake.Add(tracker.Item{Title: "Third"})
	gitT(t, g.remote, "update-ref", "refs/heads/campaign/C-0001/-3", g.base)
	id := g.startIntake(CampaignQuery{Refs: []string{three, two, g.ref}}, 2, "")

	g.waitTask(id, g.ref)
	ts := g.tasksOf(id)
	require.Equal(t, store.TaskDropped, ts[three].State)
	require.Equal(t, "branch campaign/C-0001/-3 already exists on repo app's remote, at "+g.base[:12], ts[three].Why)
	require.Equal(t, store.TaskWorking, ts[two].State)
	require.Equal(t, store.PickedByRun, ts[two].PickedBy)
	require.Equal(t, store.TaskWorking, ts[g.ref].State)

	var order []string
	for _, x := range g.texts() {
		if strings.HasPrefix(x, "campaign C-0001 started ") || strings.HasPrefix(x, "campaign C-0001 dropped") {
			order = append(order, x)
		}
	}
	require.Equal(t, []string{
		"campaign C-0001 dropped " + three + ": branch campaign/C-0001/-3 already exists on repo app's remote, at " + g.base[:12],
		"campaign C-0001 started " + two + ": Second",
		"campaign C-0001 started " + g.ref + ": Fix the flake",
	}, order)
	require.Empty(t, g.pickHails())
	require.Len(t, workflows(t, g.d, store.TaskWorkflowID(id, three)), 0, "a dropped ref starts no workflow")
}

// Decision 2: a pick: ranked campaign starts its ready issues in rank
// order with no hail: the issue blocking a waiting one first.
func TestCampaignRankedPick(t *testing.T) {
	t.Parallel()
	g := newIntakeRig(t, campaignOpts{})
	backlog := []string{"backlog"}
	two := g.fake.Add(tracker.Item{Title: "Second", Labels: backlog})
	three := g.fake.Add(tracker.Item{Title: "Third", Labels: backlog})
	g.fake.Add(tracker.Item{Title: "Fourth", Labels: backlog, BlockedBy: []string{three}})
	id := g.startIntake(CampaignQuery{Labels: backlog}, 1, store.PickRanked)

	tk := g.waitTask(id, three)
	require.Equal(t, store.PickedByRanked, tk.PickedBy)
	g.waitText("campaign C-0001 started " + three + ": Third")
	wf := store.CampaignWorkflowID(id, 1)
	g.waitSteps(wf, "intake", g.steps(wf, "intake")+2)
	require.Len(t, g.tasksOf(id), 1, "one slot")
	require.NotContains(t, g.tasksOf(id), two)
	require.Empty(t, g.pickHails())
}

// Plan Verification 5: a rate-limited tracker skips the passes, logged
// once, and the pass that reads it again logs the resumption and raises
// the pick.
func TestCampaignIntakeRateLimited(t *testing.T) {
	t.Parallel()
	g := newIntakeRig(t, campaignOpts{})
	backlog := []string{"backlog"}
	g.fake.Add(tracker.Item{Title: "Second", Labels: backlog})
	g.fake.SetErr(tracker.ErrRateLimited)
	id := g.startIntake(CampaignQuery{Labels: backlog}, 2, store.PickCommand)
	wf := store.CampaignWorkflowID(id, 1)

	g.waitSteps(wf, "intake", 4)
	skipped := "campaign C-0001 intake skipped: " + tracker.ErrRateLimited.Error()
	require.Equal(t, 1, g.countText(skipped))
	require.Empty(t, g.pickHails())
	var sum CampaignIntakeSummary
	require.NoError(t, json.Unmarshal([]byte(g.campaignRow(id).Intake), &sum))
	require.Equal(t, tracker.ErrRateLimited.Error(), sum.Error)

	g.fake.SetErr(nil)
	g.waitPick(1)
	require.Equal(t, 1, g.countText("campaign C-0001 intake resumed"))
	require.Equal(t, 1, g.countText(skipped))
}

// Plan Verification 5 and decision 5: a query campaign with nothing to
// do ends drained, and one that watches keeps running until belayed.
func TestCampaignDrainedAndWatch(t *testing.T) {
	t.Parallel()
	g := newIntakeRig(t, campaignOpts{})
	id := g.startIntake(CampaignQuery{Labels: []string{"nothing"}}, 2, "")
	res := g.campaignResult(store.CampaignWorkflowID(id, 1))
	require.Equal(t, campaignEndDrained, res.Ended)
	require.Equal(t, store.CampaignEnded, g.campaignRow(id).State)
	require.Contains(t, g.texts(), "campaign C-0001 ended: drained; landed 0, dropped 0")

	watch := g.startIntake(CampaignQuery{Labels: []string{"nothing"}, Watch: true}, 2, "")
	wf := store.CampaignWorkflowID(watch, 1)
	g.waitSteps(wf, "intake", 3)
	require.Equal(t, store.CampaignRunning, g.campaignRow(watch).State)
	_, err := g.d.belayCampaign(t.Context(), CampaignBelayArgs{ID: watch})
	require.NoError(t, err)
	res = g.campaignResult(wf)
	require.Equal(t, campaignEndBelayed, res.Ended)
	require.Contains(t, g.texts(), "campaign C-0002 ended: belayed; landed 0, dropped 0")
}

// A stage 3 campaign, with no query, is refused at intake with the
// message to belay it, and the belay ends it.
func TestCampaignPredatesStage4(t *testing.T) {
	t.Parallel()
	g := newIntakeRig(t, campaignOpts{})
	ctx := t.Context()
	require.NoError(t, g.d.store.InsertCampaign(ctx, store.Campaign{ID: testCampaign, Land: "push", Repo: "app", BaseRef: "main",
		Division: "eng", ReviewDivision: "science", MaxRounds: 3}, store.LogEntry{Text: "started"}))
	require.NoError(t, g.d.startCampaign(testCampaign, 1))
	g.waitText("campaign C-0001 intake skipped: campaign C-0001 predates stage 4: belay it and start a new one")
	_, err := g.d.belayCampaign(ctx, CampaignBelayArgs{ID: testCampaign})
	require.NoError(t, err)
	require.Equal(t, campaignEndBelayed, g.campaignResult(campaignWorkflowID(testCampaign)).Ended)
}

// A restart while a pass waits on its pick replays the pass: the same
// hail, one pick, and the task it takes starts once.
func TestCampaignRestartDuringPick(t *testing.T) {
	t.Parallel()
	g := newIntakeRig(t, campaignOpts{})
	backlog := []string{"backlog"}
	two := g.fake.Add(tracker.Item{Title: "Second", Labels: backlog})
	id := g.startIntake(CampaignQuery{Labels: backlog}, 2, store.PickCommand)
	h, _ := g.waitPick(1)

	g.restart()
	requirePending(t, g.d, store.CampaignWorkflowID(id, 1))
	g.answer(h.ID, "pick")
	g.waitTask(id, two)
	g.waitText("campaign C-0001 picked " + two + " on " + h.ID + " (the captain): Second")
	require.Len(t, g.pickHails(), 1)
	// start-task commits the row before the workflow starts.
	require.Eventually(t, func() bool { return len(workflows(t, g.d, store.TaskWorkflowID(id, two))) == 1 },
		30*time.Second, 20*time.Millisecond)
	require.Equal(t, 1, g.countText("campaign C-0001 picked "+two+" on "+h.ID+" (the captain): Second"))
}

// Plan Verification 6: with 3 passes a generation, the campaign hands
// over twice; the bridge restarted between generation 2's
// next-generation and its child's start runs one generation 3; and the
// task's end, long after the handovers and with hour-long rechecks,
// wakes the current generation, which ends the campaign drained.
func TestCampaignGenerations(t *testing.T) {
	t.Parallel()
	var hooks atomic.Int32
	reached := make(chan struct{})
	g := newIntakeRig(t, campaignOpts{passes: 3, recheck: time.Hour, campaignHook: func(ctx context.Context, step string) {
		if step != "next-generation" || hooks.Add(1) != 2 {
			return
		}
		close(reached)
		<-ctx.Done() // the bridge stops here, before generation 3 starts
	}})
	id := g.startIntake(CampaignQuery{Refs: []string{g.ref}}, 1, "")
	wake := func(gen int) {
		t.Helper()
		wf := store.CampaignWorkflowID(id, gen)
		for i := range 2 {
			g.waitSteps(wf, "intake", i+1)
			require.NoError(t, g.d.notifyCampaign(t.Context(), id, campaignWake{Kind: wakeIssuesFiled}))
		}
	}
	work := g.waitOrder("r1:work")
	wake(1)
	require.Equal(t, CampaignResult{Continued: 2}, g.campaignResult(store.CampaignWorkflowID(id, 1)))
	wake(2)
	<-reached
	require.Equal(t, 3, g.campaignRow(id).Generation)
	require.Empty(t, workflows(t, g.d, store.CampaignWorkflowID(id, 3)), "generation 3 hasn't started")

	g.restart()
	require.Equal(t, CampaignResult{Continued: 3}, g.campaignResult(store.CampaignWorkflowID(id, 2)))
	gen3 := store.CampaignWorkflowID(id, 3)
	require.Eventually(t, func() bool { return len(workflows(t, g.d, gen3)) == 1 }, 30*time.Second, 20*time.Millisecond)
	g.waitSteps(gen3, "intake", 1)

	c1 := g.work(work.ID, "sorell", g.base)
	g.reviewDone(g.waitOrder("r1:review").ID, "tuvok", c1, verdictOf())
	h, _ := g.landHail()
	g.answer(h.ID, "land")
	res := g.campaignResult(gen3)
	require.Equal(t, campaignEndDrained, res.Ended)
	require.Equal(t, map[string]string{g.ref: store.TaskLanded}, res.Tasks)
	require.Len(t, workflows(t, g.d, gen3), 1)
	require.Empty(t, workflows(t, g.d, store.CampaignWorkflowID(id, 4)))
	require.Equal(t, 1, g.countText("campaign C-0001 continues as generation 2"))
	require.Equal(t, 1, g.countText("campaign C-0001 continues as generation 3"))
	require.Contains(t, g.texts(), "campaign C-0001 ended: drained; landed 1, dropped 0")
}

// Plan Verification 6: a task that lands while its campaign hands over,
// with generation 2 stopped right after its next-generation and before
// its child's start, tells nobody: the row names generation 3, which
// isn't running yet. Generation 3's first pass reads the landed task and
// ends the campaign drained, with hour-long rechecks.
func TestCampaignTaskEndsDuringHandover(t *testing.T) {
	t.Parallel()
	var hooks atomic.Int32
	reached, release := make(chan struct{}), make(chan struct{})
	g := newIntakeRig(t, campaignOpts{passes: 3, recheck: time.Hour, campaignHook: func(ctx context.Context, step string) {
		if step != "next-generation" || hooks.Add(1) != 2 {
			return
		}
		close(reached)
		select {
		case <-release:
		case <-ctx.Done():
		}
	}})
	id := g.startIntake(CampaignQuery{Refs: []string{g.ref}}, 1, "")
	c1 := g.work(g.waitOrder("r1:work").ID, "sorell", g.base)
	g.reviewDone(g.waitOrder("r1:review").ID, "tuvok", c1, verdictOf())
	h, _ := g.landHail()

	wake := func(gen int) {
		t.Helper()
		wf := store.CampaignWorkflowID(id, gen)
		for i := range 2 {
			g.waitSteps(wf, "intake", i+1)
			require.NoError(t, g.d.notifyCampaign(t.Context(), id, campaignWake{Kind: wakeIssuesFiled}))
		}
	}
	wake(1)
	require.Equal(t, CampaignResult{Continued: 2}, g.campaignResult(store.CampaignWorkflowID(id, 1)))
	wake(2)
	<-reached
	require.Equal(t, 3, g.campaignRow(id).Generation)

	g.answer(h.ID, "land")
	require.Equal(t, TaskResult{State: store.TaskLanded}, func() TaskResult {
		th, err := dbos.RetrieveWorkflow[TaskResult](g.d.dbos, g.task)
		require.NoError(t, err)
		res, err := th.GetResult(dbos.WithHandleTimeout(60 * time.Second))
		require.NoError(t, err)
		return res
	}())
	gen3 := store.CampaignWorkflowID(id, 3)
	require.Empty(t, workflows(t, g.d, gen3), "the task's end found no generation 3 to wake")
	close(release)

	require.Eventually(t, func() bool { return len(workflows(t, g.d, gen3)) == 1 }, 30*time.Second, 20*time.Millisecond)
	res := g.campaignResult(gen3)
	require.Equal(t, campaignEndDrained, res.Ended)
	require.Equal(t, map[string]string{g.ref: store.TaskLanded}, res.Tasks)
	require.Equal(t, 1, g.steps(gen3, "intake"), "generation 3's first pass ends it")
	require.Contains(t, g.texts(), "campaign C-0001 ended: drained; landed 1, dropped 0")
}
