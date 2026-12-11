package bridge

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/dbos-inc/dbos-transact-golang/dbos"

	"github.com/tscolari/bmus/internal/comms"
	"github.com/tscolari/bmus/internal/store"
	"github.com/tscolari/bmus/internal/tracker"
)

// The intake loop (#206, spec/campaigns-stage-4-plan-2026-12-10.md
// sections 6 and 7). A campaign's workflow is a loop of passes: each
// reads the campaign, its tasks and the tracker (intake), wakes queued
// tasks into free slots, fills the slots left with ready issues (the
// captain's refs in order, a campaign_pick, or rank order) and starts a
// task workflow per issue (start-task), then waits on campaignWakeTopic
// for at most the recheck interval. After campaignPasses passes the
// workflow hands over to the campaign's next generation, a new workflow
// that starts from the rows.

const (
	// campaignWakeTopic carries campaignWake to a campaign's current
	// generation (notifyCampaign). It only wakes the loop: the pass reads
	// the rows.
	campaignWakeTopic = "campaign-wake"
	// defaultCampaignPasses is how many passes a generation runs before
	// it hands over to the next (section 7).
	defaultCampaignPasses = 100
	// campaignListTimeout bounds a pass's List: up to 500 issues, a page
	// per 100 and a blocked_by read per blocked issue.
	campaignListTimeout = 2 * time.Minute
)

// What woke a campaign (campaignWake.Kind).
const (
	wakeTaskEnded   = "task-ended"
	wakeIssuesFiled = "issues-filed"
	wakeBelayed     = "belayed"
)

// Why a campaign ended (CampaignResult.Ended).
const (
	campaignEndDrained = "drained"
	campaignEndBelayed = "belayed"
)

// campaignWake wakes a campaign's loop: a task ended (Ref), the findings
// workflow filed or restored issues, or the campaign was belayed.
type campaignWake struct {
	Kind string `json:"kind"`
	Ref  string `json:"ref,omitempty"`
}

// CampaignInput is a campaign workflow's input: the campaign and the
// generation the workflow runs (0 reads as 1).
type CampaignInput struct {
	CampaignID string
	Generation int `json:",omitempty"`
}

// CampaignResult is how a campaign workflow ended: the campaign ended
// (Ended, drained or belayed, with each task's final state by ref), the
// generation handed over to Continued, or a newer generation runs
// (Stale).
type CampaignResult struct {
	Ended     string            `json:",omitempty"`
	Tasks     map[string]string `json:",omitempty"`
	Continued int               `json:",omitempty"`
	Stale     bool              `json:",omitempty"`
}

// CampaignWaiting is an issue a pass found waiting: on its open
// blockers, or, in a refs campaign, on another campaign's open task
// (HeldBy).
type CampaignWaiting struct {
	Ref      string   `json:"ref"`
	Title    string   `json:"title"`
	Blockers []string `json:"blockers"`
	HeldBy   string   `json:"held_by,omitempty"`
}

// CampaignIntakeSummary is the last pass's summary, stored as JSON in
// campaigns.intake for campaign show and the console
// (store.SetCampaignIntake): when the pass ran, in which generation, the
// tasks holding, queued for and freed of slots, the ready issues in rank
// order, the waiting ones, and the error that skipped the pass.
type CampaignIntakeSummary struct {
	At         time.Time         `json:"at"`
	Generation int               `json:"generation"`
	Holding    int               `json:"holding"`
	Queued     int               `json:"queued"`
	Stalled    int               `json:"stalled"`
	Ready      []string          `json:"ready"`
	Waiting    []CampaignWaiting `json:"waiting"`
	Error      string            `json:"error,omitempty"`
}

// campaignIntake is the intake step's recorded result: what a pass acts
// on (Daemon.campaignIntake).
type campaignIntake struct {
	// Stale: the campaign is past this generation, and a newer one runs.
	Stale       bool `json:",omitempty"`
	State       string
	Repo        string
	Pick        string
	Refs        bool `json:",omitempty"`
	Watch       bool `json:",omitempty"`
	MaxInFlight int
	// Holding, Queued and Stalled count the tasks in each; QueuedRefs are
	// the queued ones, oldest first.
	Holding, Queued, Stalled int
	QueuedRefs               []string `json:",omitempty"`
	// Open are the tasks that haven't landed or been dropped, by ref.
	Open            []string           `json:",omitempty"`
	Landed, Dropped int                `json:",omitempty"`
	InFlight        []CampaignInFlight `json:",omitempty"`
	// Ready are the candidates in rank order (a refs campaign's in the
	// captain's order), and Waiting the issues that wait.
	Ready   []CampaignCandidate `json:",omitempty"`
	Waiting []CampaignWaiting   `json:",omitempty"`
	// Drained: no open task, no ready issue and none waiting.
	Drained bool `json:",omitempty"`
	// Error skipped the pass's tracker reads: the tracker's error, or a
	// query that doesn't parse.
	Error string `json:",omitempty"`
}

// campaignLoop is a campaign workflow's state, rebuilt the same way on a
// replay from its steps' recorded results.
type campaignLoop struct {
	ctx dbos.Context
	id  string
	gen int
	// offered holds every ref a pick of this generation offered, and
	// lastFree the free slots of the last pass that read the tracker: a
	// pick is raised only for a new ref or more free slots (section 5).
	offered  map[string]bool
	lastFree int
	// picks counts the generation's picks, for their raise keys.
	picks int
	// lastErr is the intake error last logged, "" once intake reads again.
	lastErr string
	pass    int
}

// campaignWorkflow runs generation in.Generation of campaign
// in.CampaignID as a loop of passes (sections 6 and 7):
//
//  1. intake reads the campaign, its tasks and the tracker and writes the
//     pass's summary. A row past this generation returns Stale at once,
//     and an ended campaign returns.
//  2. The first pass starts each open task's workflow, which exists
//     already unless the run inserted the task (attach).
//  3. Belaying stops intake: the loop waits for each open task to end
//     (awaitTask), then campaign-end.
//  4. An intake error skips the pass's picks and starts, logged when its
//     text changes, with a "resumed" line when intake reads again.
//  5. Drained ends the campaign unless the query watches.
//  6. Free slots go to queued tasks first (wake-queued), then to ready
//     issues: a refs campaign's in order, a pick: ranked campaign's in
//     rank order, else a campaign_pick (pick). One start-task step per
//     issue, then its task workflow starts.
//  7. At the pass limit the generation hands over (next-generation).
//  8. The loop waits on campaignWakeTopic for at most the recheck interval.
func campaignWorkflow(ctx dbos.Context, in CampaignInput) (CampaignResult, error) {
	l := &campaignLoop{ctx: ctx, id: in.CampaignID, gen: max(in.Generation, 1), offered: map[string]bool{}}
	limit := daemonFrom(ctx).campaignPasses
	for {
		l.pass++
		it, err := dbos.RunAsStep(ctx, func(c context.Context) (campaignIntake, error) {
			return daemonFrom(c).campaignIntake(c, l.id, l.gen)
		}, append([]dbos.StepOption{dbos.WithStepName("intake")}, storeRetries...)...)
		if err != nil {
			return CampaignResult{}, err
		}
		if it.Stale {
			return CampaignResult{Stale: true}, nil
		}
		if it.State == store.CampaignEnded {
			return CampaignResult{Ended: it.State}, nil
		}
		if l.pass == 1 {
			if err := l.attach(it.Open); err != nil {
				return CampaignResult{}, err
			}
		}
		if it.State == store.CampaignBelaying {
			return l.belayed(it)
		}
		if err := l.noteIntake(it.Error); err != nil {
			return CampaignResult{}, err
		}
		if it.Error == "" && it.Drained && !it.Watch {
			return l.end(campaignEndDrained)
		}
		free := max(it.MaxInFlight-it.Holding, 0)
		if n := min(free, len(it.QueuedRefs)); n > 0 {
			queued := it.QueuedRefs[:n]
			if err := storeStep(ctx, "wake-queued", func(c context.Context, d *Daemon) error {
				d.wakeQueued(l.id, queued)
				return nil
			}); err != nil {
				return CampaignResult{}, err
			}
		}
		if it.Error == "" {
			left := max(free-len(it.QueuedRefs), 0)
			if err := l.fill(it, left); err != nil {
				return CampaignResult{}, err
			}
		}
		if l.pass >= limit {
			return l.nextGeneration()
		}
		_, err = dbos.Recv[campaignWake](ctx, campaignWakeTopic, taskRecheckOf(ctx))
		if err != nil && !errors.Is(err, dbos.ErrTimeout) && (ctx.Err() != nil || !isRecvDecodeError(err)) {
			return CampaignResult{}, err
		}
	}
}

// attach starts the workflow of each of refs, the campaign's open tasks,
// as campaign/<id>/task/<ref>. A task this campaign's loop started is
// running already, and its id returns the existing workflow; a task
// campaign.run inserted with the campaign starts here.
func (l *campaignLoop) attach(refs []string) error {
	for _, ref := range refs {
		if err := l.startChild(ref); err != nil {
			return err
		}
	}
	return nil
}

// startChild starts task ref's workflow under its id, unless it exists.
func (l *campaignLoop) startChild(ref string) error {
	_, err := dbos.RunWorkflow(l.ctx, campaignTaskWorkflow, TaskInput{CampaignID: l.id, Ref: ref},
		dbos.WithWorkflowID(store.TaskWorkflowID(l.id, ref)))
	return err
}

// stepHook calls the daemon's campaignStepHook, a test's, after step,
// and reports the workflow's context error after it.
func (l *campaignLoop) stepHook(step string) error {
	if d := daemonFrom(l.ctx); d.campaignStepHook != nil {
		d.campaignStepHook(l.ctx, step)
	}
	return l.ctx.Err()
}

// noteIntake logs the pass's intake error when its text differs from the
// last one logged, "campaign C-0001 intake skipped: <error>", and
// "campaign C-0001 intake resumed" on the first pass that reads again
// (intake-note).
func (l *campaignLoop) noteIntake(why string) error {
	if why == l.lastErr {
		return nil
	}
	text := "campaign " + l.id + " intake resumed"
	if why != "" {
		text = "campaign " + l.id + " intake skipped: " + why
	}
	err := storeStep(l.ctx, "intake-note", func(c context.Context, d *Daemon) error {
		e, err := logEntry(store.LogKindCampaign, "", "", text, map[string]any{"campaign": l.id, "error": why})
		if err != nil {
			return err
		}
		_, err = d.store.AppendLog(c, e)
		return err
	})
	if err == nil {
		l.lastErr = why
	}
	return err
}

// belayed ends a campaign being belayed (section 10): it starts nothing,
// waits for each open task to end, then runs campaign-end.
func (l *campaignLoop) belayed(it campaignIntake) (CampaignResult, error) {
	for _, ref := range it.Open {
		if _, err := awaitTask(l.ctx, l.id, ref); err != nil {
			return CampaignResult{}, err
		}
	}
	return l.end(campaignEndBelayed)
}

// end is the campaign-end step: it sets the campaign ended and logs
// "campaign C-0001 ended: drained; landed 5, dropped 1" (why is drained
// or belayed), and returns each task's state.
func (l *campaignLoop) end(why string) (CampaignResult, error) {
	tasks, err := dbos.RunAsStep(l.ctx, func(c context.Context) (map[string]string, error) {
		d := daemonFrom(c)
		ts, err := d.store.CampaignTasks(c, l.id)
		if err != nil {
			return nil, err
		}
		states := map[string]string{}
		landed, dropped := 0, 0
		for _, t := range ts {
			states[t.Ref] = t.State
			switch t.State {
			case store.TaskLanded:
				landed++
			case store.TaskDropped:
				dropped++
			}
		}
		e, err := logEntry(store.LogKindCampaign, "", "", fmt.Sprintf("campaign %s ended: %s; landed %d, dropped %d", l.id, why,
			landed, dropped), map[string]any{"ended": why, "landed": landed, "dropped": dropped, "generation": l.gen})
		if err != nil {
			return nil, err
		}
		_, err = d.store.EndCampaign(c, l.id, e)
		return states, err
	}, append([]dbos.StepOption{dbos.WithStepName("campaign-end")}, storeRetries...)...)
	if err != nil {
		return CampaignResult{}, err
	}
	return CampaignResult{Ended: why, Tasks: tasks}, nil
}

// nextGeneration hands the campaign over to its next generation (section
// 7): next-generation moves campaigns.generation on and logs "campaign
// C-0001 continues as generation 3" (store.NextCampaignGeneration), then
// the workflow starts the next generation as a child it never awaits. A
// crash between the two is covered twice: DBOS recovers this generation,
// which replays the step and starts the child, and the startup starts
// the generation the row names (attachCampaigns), under the same id.
func (l *campaignLoop) nextGeneration() (CampaignResult, error) {
	next := l.gen + 1
	err := storeStep(l.ctx, "next-generation", func(c context.Context, d *Daemon) error {
		e, err := logEntry(store.LogKindCampaign, "", "", fmt.Sprintf("campaign %s continues as generation %d", l.id, next), nil)
		if err != nil {
			return err
		}
		_, err = d.store.NextCampaignGeneration(c, l.id, l.gen, e)
		return err
	})
	if err != nil {
		return CampaignResult{}, err
	}
	if err := l.stepHook("next-generation"); err != nil {
		return CampaignResult{}, err
	}
	if _, err := dbos.RunWorkflow(l.ctx, campaignWorkflow, CampaignInput{CampaignID: l.id, Generation: next},
		dbos.WithWorkflowID(store.CampaignWorkflowID(l.id, next))); err != nil {
		return CampaignResult{}, err
	}
	return CampaignResult{Continued: next}, nil
}

// pickedIssue is an issue a pass chose for a slot, and who chose it: the
// pick hail and its decider, run for a refs campaign, or ranked.
type pickedIssue struct {
	Ref       string
	Title     string
	PickedBy  string
	DecidedBy string
}

// fill gives the pass's free slots, left of them, to its ready issues:
// the first ones in order for a refs campaign or a pick: ranked campaign,
// else what a campaign_pick takes (pick). Each starts in its own
// start-task step.
func (l *campaignLoop) fill(it campaignIntake, left int) error {
	var chosen []pickedIssue
	switch {
	case it.Refs || it.Pick == store.PickRanked:
		by := store.PickedByRun
		if !it.Refs {
			by = store.PickedByRanked
		}
		for _, c := range it.Ready[:min(left, len(it.Ready))] {
			chosen = append(chosen, pickedIssue{Ref: c.Ref, Title: c.Title, PickedBy: by})
		}
	default:
		var err error
		if chosen, err = l.pick(it, left); err != nil {
			return err
		}
	}
	for _, p := range chosen {
		start, err := dbos.RunAsStep(l.ctx, func(c context.Context) (bool, error) {
			return daemonFrom(c).startCampaignTask(c, l.id, it.Repo, p)
		}, append([]dbos.StepOption{dbos.WithStepName("start-task")}, storeRetries...)...)
		if err != nil {
			return err
		}
		if start {
			if err := l.startChild(p.Ref); err != nil {
				return err
			}
		}
	}
	return nil
}

// pick raises a campaign_pick for the pass's ready issues and left free
// slots when the offer changed since the last pass that read the tracker
// (a ref of the fitted offer this generation never offered, or more free
// slots), waits for
// its final decision and returns the issues it takes in the decision's
// order (section 5). The open hail is recorded on the campaign
// (pick-hail) for the belay, which this loop then checks itself, as a
// task does after a raise (closeIfBelayed); pick-closed clears it once
// the decision is final. A hail closed undecided takes nothing, and so
// does a decision that doesn't parse, logged once.
func (l *campaignLoop) pick(it campaignIntake, left int) ([]pickedIssue, error) {
	more := left > l.lastFree
	l.lastFree = left
	if left == 0 || len(it.Ready) == 0 {
		return nil, nil
	}
	h, err := campaignPickHail(CampaignPickContext{Campaign: l.id, Repo: it.Repo, Free: left, Candidates: it.Ready,
		InFlight: it.InFlight, Waiting: len(it.Waiting)})
	if err != nil {
		return nil, err
	}
	// The change is read on the fitted offer: issues past what one pick
	// offers are never offered, and must not count as new on every pass.
	var offer CampaignPickContext
	if err := json.Unmarshal(h.Context, &offer); err != nil {
		return nil, err
	}
	changed := more
	for _, c := range offer.Candidates {
		changed = changed || !l.offered[c.Ref]
	}
	if !changed {
		return nil, nil
	}
	for _, c := range offer.Candidates {
		l.offered[c.Ref] = true
	}
	l.picks++
	hailID, err := raiseBridgeHail(l.ctx, campaignPickKey(l.picks), h, store.LogEntry{Kind: logHail,
		Text: fmt.Sprintf("campaign %s asked to pick up to %d of %d ready %s", l.id, min(left, len(offer.Candidates)),
			len(offer.Candidates), plural(len(offer.Candidates), "issue"))})
	if err != nil {
		return nil, err
	}
	if err := l.setOpenHail("pick-hail", hailID); err != nil {
		return nil, err
	}
	if err := l.stepHook("pick-hail"); err != nil {
		return nil, err
	}
	if err := storeStep(l.ctx, "check-campaign", func(c context.Context, d *Daemon) error {
		cp, err := d.store.GetCampaign(c, l.id)
		if err != nil || cp.State != store.CampaignBelaying {
			return err
		}
		_, err = d.closeBelayedHail(c, l.id, hailID, "")
		return err
	}); err != nil {
		return nil, err
	}
	decided, err := awaitCampaignDecision(l.ctx, hailID)
	if err != nil {
		return nil, err
	}
	if err := l.setOpenHail("pick-closed", ""); err != nil {
		return nil, err
	}
	got, nums, err := readCampaignPick(decided)
	if err != nil {
		why := oneLine(err.Error())
		return nil, storeStep(l.ctx, "note-once", func(c context.Context, d *Daemon) error {
			e, err := logEntry(store.LogKindCampaign, "", "", fmt.Sprintf("campaign %s: pick %s took nothing: %s", l.id, hailID, why),
				map[string]any{"campaign": l.id, "hail_id": hailID})
			if err != nil {
				return err
			}
			return d.store.AppendLogOnce(c, "", "campaign:"+l.id+":pick:"+hailID, e)
		})
	}
	out := make([]pickedIssue, 0, len(nums))
	for _, n := range nums {
		c := got.Candidates[n-1]
		out = append(out, pickedIssue{Ref: c.Ref, Title: c.Title, PickedBy: hailID, DecidedBy: decided.DecidedBy})
	}
	return out, nil
}

// setOpenHail runs step, which records hail as the campaign's open pick,
// or clears it with "" (store.SetCampaignOpenHail).
func (l *campaignLoop) setOpenHail(step, hail string) error {
	return storeStep(l.ctx, step, func(c context.Context, d *Daemon) error {
		_, err := d.store.SetCampaignOpenHail(c, l.id, l.gen, hail)
		return err
	})
}

// campaignIntake is the intake step (section 6): it reads campaign id,
// its tasks and, while the campaign runs, the tracker, sorts what it read
// (readyOf) and writes the pass's summary (store.SetCampaignIntake). A
// campaign past generation gen is Stale. A belaying campaign reads no
// tracker. A query that doesn't parse, the bridge's lack of a tracker or
// a tracker error goes in Error, and the pass reads nothing else. A
// stage 3 campaign's empty query reads "campaign C-0001 predates stage
// 4: belay it and start a new one". A listing of 500 or more issues and
// each issue without dependency data are logged once per campaign.
func (d *Daemon) campaignIntake(ctx context.Context, id string, gen int) (campaignIntake, error) {
	c, err := d.store.GetCampaign(ctx, id)
	if err != nil {
		return campaignIntake{}, fmt.Errorf("campaign %s: %w", id, err)
	}
	if c.Generation > gen {
		return campaignIntake{Stale: true}, nil
	}
	in := campaignIntake{State: c.State, Repo: c.Repo, Pick: c.Pick, MaxInFlight: c.MaxInFlight}
	if c.State == store.CampaignEnded {
		return in, nil
	}
	ts, err := d.store.CampaignTasks(ctx, id)
	if err != nil {
		return campaignIntake{}, err
	}
	queued := []store.CampaignTask{}
	for _, t := range ts {
		switch {
		case store.TaskHolds(t.State):
			in.Holding++
			in.InFlight = append(in.InFlight, CampaignInFlight{Ref: t.Ref, Title: t.Title, State: t.State, Round: t.Round})
		case t.State == store.TaskQueued:
			in.Queued++
			queued = append(queued, t)
		case t.State == store.TaskStalled:
			in.Stalled++
		case t.State == store.TaskLanded:
			in.Landed++
		case t.State == store.TaskDropped:
			in.Dropped++
		}
		if t.State != store.TaskLanded && t.State != store.TaskDropped {
			in.Open = append(in.Open, t.Ref)
		}
	}
	slices.SortStableFunc(queued, func(a, b store.CampaignTask) int { return a.CreatedAt.Compare(b.CreatedAt) })
	for _, t := range queued {
		in.QueuedRefs = append(in.QueuedRefs, t.Ref)
	}
	if c.State == store.CampaignBelaying {
		return in, nil
	}
	sum := CampaignIntakeSummary{At: time.Now().UTC(), Generation: gen, Holding: in.Holding, Queued: in.Queued,
		Stalled: in.Stalled, Ready: []string{}, Waiting: []CampaignWaiting{}}
	in.Error, err = d.readCampaignIntake(ctx, c, ts, &in)
	if err != nil {
		return campaignIntake{}, err
	}
	sum.Error = in.Error
	for _, r := range in.Ready {
		sum.Ready = append(sum.Ready, r.Ref)
	}
	sum.Waiting = append(sum.Waiting, in.Waiting...)
	raw, err := json.Marshal(sum)
	if err != nil {
		return campaignIntake{}, err
	}
	if _, err := d.store.SetCampaignIntake(ctx, id, gen, raw); err != nil {
		return campaignIntake{}, err
	}
	return in, nil
}

// readCampaignIntake reads campaign c's issues from the tracker and sorts
// them into in (readyOf). It returns why it couldn't, for the pass to
// log, and an error only for the store's.
func (d *Daemon) readCampaignIntake(ctx context.Context, c store.Campaign, ts []store.CampaignTask, in *campaignIntake) (string, error) {
	if c.Query == "" {
		return fmt.Sprintf("campaign %s predates stage 4: belay it and start a new one", c.ID), nil
	}
	q, err := ParseCampaignQuery(c.Query)
	if err != nil {
		return oneLine(err.Error()) + ": belay the campaign and start a new one", nil
	}
	in.Refs, in.Watch = q.IsRefs(), q.Watch
	elsewhere, err := d.store.OpenTaskCampaigns(ctx)
	if err != nil {
		return "", err
	}
	for ref, other := range elsewhere {
		if other == c.ID {
			delete(elsewhere, ref)
		}
	}
	items, why, err := d.campaignItems(ctx, c.ID, q, ts)
	if err != nil || why != "" {
		return why, err
	}
	canon := func(ref string) (string, error) { return ref, nil } // no items to check without a tracker
	if d.tracker != nil {
		canon = d.tracker.Canon
	}
	r := readyOf(q, canon, items, ts, elsewhere)
	for _, ref := range r.NoDeps {
		if err := d.campaignNoteOnce(ctx, c.ID, "nodeps:"+ref,
			ref+": the tracker keeps no dependency data; taken as unblocked"); err != nil {
			return "", err
		}
	}
	// The step's recorded result is kept for good: only what a pick can
	// offer carries labels and a body, cut as the pick cuts them, and a
	// refs or ranked campaign, which raises no pick, carries none.
	pickable := 0
	if !in.Refs && c.Pick != store.PickRanked {
		pickable = maxPickCandidates
	}
	for i, x := range r.Ready {
		cd := x.candidate()
		if i < pickable {
			cd.Body = clip(oneLine(cd.Body), maxPickBody)
		} else {
			cd.Body, cd.Labels = "", nil
		}
		in.Ready = append(in.Ready, cd)
	}
	for _, w := range r.Waiting {
		in.Waiting = append(in.Waiting, CampaignWaiting{Ref: w.Item.Ref, Title: oneLine(w.Item.Title),
			Blockers: append([]string{}, w.Blockers...), HeldBy: w.HeldBy})
	}
	in.Drained = len(in.Open) == 0 && len(in.Ready) == 0 && len(in.Waiting) == 0
	return "", nil
}

// campaignItems reads what a pass of campaign id sorts: each of a refs
// campaign's refs without a task in the campaign, with Get (a ref the
// tracker can't find is left out and logged once), or a query
// campaign's open issues with List, at most campaignListLimit (a full
// listing logged once). A tracker error, or no tracker when there is
// something to read, is returned as why.
func (d *Daemon) campaignItems(ctx context.Context, id string, q CampaignQuery, ts []store.CampaignTask) (
	items []tracker.Item, why string, err error) {
	if tq, ok := q.TrackerQuery(); ok {
		if d.tracker == nil {
			return nil, whyNoTracker, nil
		}
		lctx, cancel := context.WithTimeout(ctx, campaignListTimeout)
		defer cancel()
		items, terr := d.tracker.List(lctx, tq)
		if terr != nil {
			return nil, oneLine(terr.Error()), nil
		}
		if listingFull(items) {
			err = d.campaignNoteOnce(ctx, id, "full", fmt.Sprintf("campaign %s's query lists %d or more open issues; "+
				"intake reads the newest %d: narrow the query", id, campaignListLimit, campaignListLimit))
		}
		return items, "", err
	}
	for _, ref := range q.Refs {
		if slices.ContainsFunc(ts, func(t store.CampaignTask) bool { return t.Ref == ref }) {
			continue
		}
		if d.tracker == nil {
			return nil, whyNoTracker, nil
		}
		gctx, cancel := context.WithTimeout(ctx, sourceTimeout)
		it, terr := d.tracker.Get(gctx, ref)
		cancel()
		switch {
		case errors.Is(terr, tracker.ErrNotFound):
			if err := d.campaignNoteOnce(ctx, id, "notfound:"+ref, fmt.Sprintf("campaign %s: %s is not on the tracker; "+
				"left out", id, ref)); err != nil {
				return nil, "", err
			}
		case terr != nil:
			return nil, oneLine(terr.Error()), nil
		default:
			items = append(items, it)
		}
	}
	return items, "", nil
}

// campaignNoteOnce logs text once per campaign id and key
// (store.AppendLogOnce), as a campaign entry.
func (d *Daemon) campaignNoteOnce(ctx context.Context, id, key, text string) error {
	e, err := logEntry(store.LogKindCampaign, "", "", text, map[string]any{"campaign": id})
	if err != nil {
		return err
	}
	return d.store.AppendLogOnce(ctx, "", "campaign:"+id+":"+key, e)
}

// startCampaignTask is the start-task step for issue p of campaign id on
// repo (section 6, step 7). It reads the issue again with Get and skips
// it with a log when it closed, gained an open blocker, or entered
// another campaign's open task since the intake, or when the tracker
// can't say. It builds the land branch (campaignBranch) and reads the
// remote (remoteBranch); a git error skips the issue for the pass. Then
// it inserts the task under the slot check (store.InsertTask), logged
// "campaign C-0001 picked o/r#12 on H-0031 (Command): <title>", or
// "campaign C-0001 started o/r#12: <title>" for a refs or ranked
// campaign. A branch the remote holds, one another open task holds, or a
// ref git refuses as a branch inserts the task dropped with that reason,
// which keeps the ref out from then on. No slot, an open task elsewhere
// and a campaign being belayed or ended skip it. It reports whether the
// caller starts the task's workflow. Each skip is logged once per ref
// and reason.
func (d *Daemon) startCampaignTask(ctx context.Context, id, repo string, p pickedIssue) (bool, error) {
	// Keyed by ref and reason, so a lasting failure logs once.
	skip := func(why string) (bool, error) {
		return false, d.campaignNoteOnce(ctx, id, "skip:"+p.Ref+":"+why, fmt.Sprintf("campaign %s skipped %s: %s", id, p.Ref, why))
	}
	// A re-run after the first run's insert committed finds its row, and
	// starts the task if the first did.
	got, err := d.store.GetTask(ctx, id, p.Ref)
	switch {
	case err == nil:
		return got.State != store.TaskDropped && got.State != store.TaskLanded, nil
	case !errors.Is(err, sql.ErrNoRows):
		return false, err
	}
	if d.tracker == nil {
		return skip(whyNoTracker)
	}
	gctx, cancel := context.WithTimeout(ctx, sourceTimeout)
	it, terr := d.tracker.Get(gctx, p.Ref)
	cancel()
	switch {
	case terr != nil:
		return skip("the tracker: " + oneLine(terr.Error()))
	case it.State == tracker.StateClosed:
		return skip("closed since the intake")
	case len(it.BlockedBy) > 0:
		return skip("blocked by " + strings.Join(it.BlockedBy, ", ") + " since the intake")
	}
	other, err := d.store.OpenTaskOf(ctx, p.Ref)
	if err != nil {
		return false, err
	}
	if other != "" && other != id {
		return skip(fmt.Sprintf("in campaign %s's open task", other))
	}
	t := store.CampaignTask{CampaignID: id, Ref: p.Ref, Title: it.Title, PickedBy: p.PickedBy}
	dropped := ""
	branch, err := campaignBranch(ctx, id, p.Ref)
	if err != nil {
		dropped = "no land branch: " + oneLine(err.Error())
	} else {
		t.Branch = branch
		at, err := d.remoteBranch(ctx, repo, branch)
		if err != nil {
			return skip(fmt.Sprintf("reading branch %s on repo %s's remote: %s", branch, repo, oneLine(err.Error())))
		}
		if at != "" {
			dropped = fmt.Sprintf("branch %s already exists on repo %s's remote, at %s", branch, repo, shortCommit(at))
		}
	}
	title := oneLine(it.Title)
	text := fmt.Sprintf("campaign %s started %s: %s", id, p.Ref, title)
	if p.PickedBy != store.PickedByRun && p.PickedBy != store.PickedByRanked {
		text = fmt.Sprintf("campaign %s picked %s on %s (%s): %s", id, p.Ref, p.PickedBy, deciderName(p.DecidedBy), title)
	}
	insert := func() (bool, error) {
		if dropped != "" {
			t.State, t.Why = store.TaskDropped, clip(dropped, maxCampaignReason)
			text = fmt.Sprintf("campaign %s dropped %s: %s", id, p.Ref, t.Why)
		}
		e, err := logEntry(store.LogKindCampaign, "", "", text, map[string]any{"picked_by": p.PickedBy, "branch": t.Branch,
			"why": t.Why})
		if err != nil {
			return false, err
		}
		return d.store.InsertTask(ctx, t, e)
	}
	_, err = insert()
	var bte *store.BranchTakenError
	if errors.As(err, &bte) && dropped == "" {
		dropped = bte.Error()
		_, err = insert()
	}
	var ote *store.OpenTaskError
	switch {
	case errors.Is(err, store.ErrNoSlot):
		return skip("no free slot")
	case errors.As(err, &ote):
		return skip(ote.Error())
	case errors.Is(err, store.ErrCampaignBelaying), errors.Is(err, store.ErrCampaignEnded):
		return false, nil
	case err != nil:
		return false, err
	}
	return dropped == "", nil
}

// deciderName is who decided a pick, as its log entry names them.
func deciderName(by string) string {
	switch by {
	case comms.DecidedByCommand:
		return "Command"
	case comms.DecidedByCaptain:
		return "the captain"
	}
	return "by default"
}

// notifyCampaign wakes campaign id's current generation with w: it reads
// the generation from the row and sends w on campaignWakeTopic to that
// workflow when it is live (section 7). A wake to a generation handing
// over is lost, and the next generation's first pass reads the rows
// anyway, so a failure to send is logged and never returned; only the
// row's read fails it.
func (d *Daemon) notifyCampaign(ctx context.Context, id string, w campaignWake) error {
	c, err := d.store.GetCampaign(ctx, id)
	if err != nil || c.State == store.CampaignEnded {
		return err
	}
	wf := store.CampaignWorkflowID(id, c.Generation)
	live, _, err := workflowLive(d, wf)
	if err == nil && live {
		err = dbos.Send(d.dbos, wf, w, campaignWakeTopic)
	}
	if err != nil {
		d.logger.Warn("campaign not woken; it reads its rows at its next pass", "campaign", wf, "kind", w.Kind, "err", err)
	}
	return nil
}

// wakeCampaigns sends kind to every running campaign's current
// generation (notifyCampaign): the findings workflow's issues-filed.
func (d *Daemon) wakeCampaigns(ctx context.Context, kind string) error {
	cs, err := d.store.OpenCampaigns(ctx)
	if err != nil {
		return err
	}
	for _, c := range cs {
		if c.State != store.CampaignRunning {
			continue
		}
		if err := d.notifyCampaign(ctx, c.ID, campaignWake{Kind: kind}); err != nil {
			return err
		}
	}
	return nil
}

// wakeQueued sends a wake on taskOrdersTopic to each of refs' task
// workflows in campaign id that is live (wake-queued): a queued task
// tries its slot again when woken. A failure to send costs the task one
// recheck, and is logged.
func (d *Daemon) wakeQueued(id string, refs []string) {
	for _, ref := range refs {
		wf := store.TaskWorkflowID(id, ref)
		live, _, err := workflowLive(d, wf)
		if err == nil && live {
			err = dbos.Send(d.dbos, wf, taskOrderMsg{}, taskOrdersTopic)
		}
		if err != nil {
			d.logger.Warn("queued campaign task not woken; it tries again at its next recheck", "task", wf, "err", err)
		}
	}
}
