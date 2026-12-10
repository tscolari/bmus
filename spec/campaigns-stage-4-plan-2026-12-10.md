# BMUS Campaigns stage 4: backlog intake

## Context

Stage 4 of `spec/campaigns-plan-2026-11-03.md` (section 6) turns a one-issue campaign into a loop over a backlog. The captain starts a campaign over a tracker query, the bridge keeps at most `max_in_flight` tasks open, Command picks which ready issues fill the free slots, and an issue waits until its blockers close. The stage builds section 4.8, the `campaign_pick` row of sections 4.7 and 5, and the discard rule of section 4.6 for a task that already picked the issue. Its exit test is Verification item 10.

Stage 3 has merged (epic #179); its manual run and roadmap tick are still open in #188, as stage 2's are in #158. This stage becomes Phase 9 with label `phase:9`. Stage 5's Forge, `land: pr | merge`, stacking and retargeting are out of scope, and section 14 says where the line falls.

What the code has today, on `main` at `cd0e037`:

- A campaign has one task. The run checks the issue, the repo, the crew and the remote branch, then inserts the campaign and its one task in a single transaction, under the next id (`runCampaign`, `store.InsertCampaign`, `store.NextCampaignID`, which counts rows, all under `Daemon.campaignMu`). The insert refuses a ref already in another campaign's open task and a branch another open task on the repo lands on (`OpenTaskError`, `BranchTakenError`).
- The parent workflow reads its tasks once, starts each child, waits for each and ends the campaign (`campaignWorkflow`: steps `campaign-tasks`, then `check-task` per wake, then `campaign-end`). It wakes on `task-ended` and at least every 15 minutes (`awaitTask`, `Config.taskRecheck`). The task sends `task-ended` from its workflow to the id it was started with (`TaskInput.Parent`).
- `campaign_tasks` is keyed by `(campaign_id, ref)`, and `campaign_tasks_open` allows one open task per ref across campaigns. A ref gets one task per campaign, ever. The task workflow is the row's only writer (`store.SetTask`, which rewrites every column it knows).
- The belay sets the campaign `belaying` first, then for each open task closes the hails delivered to the task workflow and ends its open orders (`belayCampaign`, `closeBelayedHail`, `endTaskOrderHow`). A task reads the campaign after each step that gives it an order or a hail and drops itself with no stall hail (`taskRun.belaying`, step `check-campaign`).
- The tracker lists open items newest first, filtered by every label, a milestone title and a parent, at most `Query.Limit` of them (`tracker.Query`, `Tracker.List`). `Item.BlockedBy` holds open blockers only: empty when nothing blocks, nil when the tracker has no dependency data. The GitHub adapter keeps a foreign blocker's own ref, reads `blocked_by` only for issues whose summary counts any, and drops pull requests. Rate limits come back as `ErrRateLimited`.
- A `tracker_review` discard closes the issue as not planned and moves the finding row (`review-discard`, `reviewDiscard`). Nothing looks at campaigns.
- The crew tour bounds its history by handing over to a new workflow: a step bumps the stored tour number (`store.NextTour`, step `next-tour`), and the workflow starts `crew/<id>/tour/<n+1>` as a child it never awaits. DBOS v1.7.0 fails a recovery whose step sequence differs from the recorded one (`ErrorCodeUnexpectedStep`).
- `Open` adds a column with a constant default to an older database (`addedColumns`; #182 used it for `orders.round` and `review_base`) and refuses only what `ADD COLUMN` can't do (`requiredColumns`).

Where the earlier plans have gone stale:

- Section 4.7 of the campaigns plan puts refs in a pick's answer, out of reach of option rules that read the question. Rules read the answer too, and stage 3 found refs that fit `delete|destroy|force` (#183). A pick answers with numbers from its context (section 5).
- Section 4.1's query has a state. Intake only ever wants open issues, so the campaign's query drops it.
- Section 4.8 has the campaign wake "on created issues". Only the findings workflow creates issues; anything filed by a person is seen at the next 15-minute pass.
- `List` returns the newest items first, so `Limit` keeps the newest. That suits the findings triage's backlog and cuts the oldest issues from intake, which are the ones I'd rank first (section 3).
- Stage 3's section 10 says the task workflow is unchanged in stage 4. Three things change it: a discarded issue drops it, a retry after a stall waits for a slot, and its end goes to the campaign's current generation (section 8).
- Stage 3's sections 5 ("Splits and reorders") and 10 put breakdowns in stage 4. Section 6 of the campaigns plan doesn't list them for stage 4, and I'd leave them out (open question 4).
- The console's drop prompt says the campaign ends with the task (`dropPrompt`, #187's note).
- Stage 3 decided no migration (its decision 1). `addedColumns` covers this stage's columns, which all take constant defaults (section 1).

## Approach

### 1. Schema

`campaigns` gains:

```sql
query         TEXT NOT NULL DEFAULT '',     -- JSON, section 2
max_in_flight INTEGER NOT NULL DEFAULT 2,
pick          TEXT NOT NULL DEFAULT 'command', -- command or ranked (open question 2)
generation    INTEGER NOT NULL DEFAULT 1,
open_hail     TEXT NOT NULL DEFAULT '',     -- the open campaign_pick
intake        TEXT NOT NULL DEFAULT '{}'    -- the last pass's summary, section 6
```

`campaign_tasks` gains:

```sql
title          TEXT NOT NULL DEFAULT '',  -- one line, 200 bytes, at insert
picked_by      TEXT NOT NULL DEFAULT '',  -- the pick hail's id, or run for the captain's refs
drop_requested TEXT NOT NULL DEFAULT '',  -- why, set by a discard (section 9)
created_at     TIMESTAMP
```

`queued` joins the task states: a retry waiting for a slot (section 4). `SetTask` keeps writing only the columns it writes today, so a discard's `drop_requested` survives the task's next write.

All of these go into `schema.sql` and `addedColumns`. A stage 3 database opens with its campaigns. Its open campaigns can't resume, as section 7 explains, and startup refuses to run while one is open (open question 1).

### 2. The query

A campaign takes either refs or a query, stored as JSON in `campaigns.query`:

```json
{"refs": ["o/r#12", "o/r#14"]}
{"labels": ["auth"], "milestone": "v2", "parent": "o/r#40"}
```

The refs are canonical (`Canon`) and in the captain's order. A query names at least one of labels, milestone and parent; a query over every open issue needs `--all-open` (section 11, and #128 in section 14). Labels starting `bmus:` are refused, as the bridge sets those. The tracker serves one repository and the campaign works in one repo, so there is no mapping: a backlog spread over two repos is two campaigns, each with its own label.

A refs campaign is the captain's pick. Its refs start in the given order as slots free, with no `campaign_pick` hail, and `--issue <ref>` is a refs campaign of one. A query campaign picks through `campaign_pick` (section 5).

Intake reads a query with `List` and `Limit` 500 (`campaignListLimit`). A listing of exactly 500 logs once "campaign C-0001's query lists 500 or more open issues; intake reads the newest 500: narrow the query". A refs campaign reads each ref with `Get`.

### 3. The ready filter

Each pass sorts what it read (`readyOf`). An issue is:

- out when it is closed, has a task in this campaign in any state, or (in a query campaign) is in another campaign's open task;
- waiting when another campaign's open task holds it (refs campaigns only), or when `BlockedBy` is not empty;
- ready otherwise.

So open, queued, stalled, landed and dropped tasks all leave their issue out. A landed task's issue stays open in push mode until someone merges, and it keeps leaving it out. A dropped ref never comes back in the same campaign; the captain starts a new campaign for it.

A blocker counts wherever it is: inside or outside the query, in this campaign's landed task, or in another repository. Until stage 5, a dependent waits until every blocker closes. An issue with nil `BlockedBy` is ready, and the pass logs once per ref "o/r#12: the tracker keeps no dependency data; taken as unblocked". A cycle, or a blocker nobody will close, waits forever; `campaign show` lists waiting issues with their open blockers so the captain sees it.

Issues labelled `bmus:unreviewed` are ready, as section 4.6 of the campaigns plan wants, and carry `unreviewed: true` in the pick's context (open question 3). A discard then drops the task (section 9).

Candidates are ranked: first by how many waiting issues of this listing each one blocks, most first, then oldest first (the listing reversed). A refs campaign keeps the captain's order.

### 4. Slots

A task holds a slot while it is `working`, `reviewing`, `triage`, `fixing` or `landing`. `stalled` frees its slot, as section 4.5 of the campaigns plan says, and `queued`, `landed` and `dropped` hold none. Push mode keeps the slot while `campaign_land` waits, also per the plan.

The store counts slots in the transaction that takes one:

- Starting a task (`store.InsertTask`) needs holding plus queued tasks below `max_in_flight`, else `ErrNoSlot`. Counting queued tasks keeps new picks from taking a slot a retry is waiting for.
- A stalled task's `retry` takes a slot before it creates the order (`store.TakeTaskSlot`, step `take-slot`): holding tasks below the limit moves it out of `stalled` or `queued`, else it is set `queued` and logs once "o/r#12 waits for a slot to retry (2 of 2 in flight)". A queued task waits on `task-orders` with the usual recheck, and the parent wakes it when a slot frees.
- `land` and `drop` on a stall take no slot. A land from a stall then sits in `landing`, which can put the campaign one over its limit until the captain answers `campaign_land`.

`max_in_flight` runs from 1 to 10, default 2.

### 5. campaign_pick

**Who decides.** `regs.CategoryCampaignPick` goes to Command unless `regs.yaml` lists it under `captain_only`, as the campaigns plan's section 5 table says. Command off deck, a consult timeout or a refused reply sends it to the captain like any hail. It is not advisory: a pick nobody makes leaves the slots empty, and the captain is the right fallback.

**When.** A pass raises a pick when the campaign has free slots and ready candidates, and the offer differs from the last one: a ref not offered before, or more free slots. An unchanged offer after an empty pick raises nothing, so a quiet campaign doesn't consult Command every 15 minutes. The last offer lives in the workflow, and a new generation forgets it, which costs at most one consult.

**Hail.** Raised under key `pick-<n>`, the generation's nth pick, delivered to the generation's workflow. Options `[pick, none]`. The question carries counts and option words only: "Pick up to 2 of 7 ready issues for campaign C-0001: answer pick to take the first 2 as listed, none to take nothing now, or a JSON list of issue numbers, such as [3, 1]." The context (`CampaignPickContext`):

```json
{
  "campaign": "C-0001", "repo": "app", "free": 2,
  "candidates": [
    {"n": 1, "ref": "o/r#12", "title": "...", "labels": ["auth"], "blocks": 2, "unreviewed": false, "body": "..."}
  ],
  "omitted": 0,
  "in_flight": [{"ref": "o/r#9", "title": "...", "state": "reviewing", "round": 1}],
  "waiting": 3
}
```

**Fitting the consult.** Bodies start cut to 1 KiB and halve, then titles cut to 100 bytes and labels to 2, while the encoded context is over `maxConsultContext`, as `fitCampaignFindings` does. At most 50 candidates are offered in rank order, and `omitted` counts the rest. Titles and bodies go through `oneLine` and `clip`; they are tracker text and stay out of the question.

**Answers.** `checkCampaignAnswer` gains the category (`parseCampaignPick`): `pick` alone takes the first `free` candidates; `none` takes nothing; otherwise one JSON array of plain integers from 1 to the candidate count, each once, at most `free` of them, read token by token like `decodeTriageLists`, a fence taken off as `parseTriage` does. The normal form is the array in the answer's order, `[3,1]`, with option 0, or `none` with option 1. `AnswerHail`, `decideCommand` and `CountermandHail` all run it, as for the other campaign hails. A captain timeout's `default_option: 0` takes the first `free` in rank order.

**Acting.** The parent waits with `awaitCampaignDecision`, so a decision by Command or a timeout waits out its countermand window (5 minutes by default) and is read again under the write lock. Then one `start-task` step per number, in the answer's order (section 6). A hail closed undecided picks nothing. An unparseable stored decision picks nothing and logs once.

**Cost.** One consult per changed offer, each under 32 KiB of context. A campaign over N issues makes roughly one per task end and one per filing batch, so about 2N. Consults spend outside every order budget (phase 4 plan, open question 3); section 14 says how the log counts them.

### 6. The intake loop

`campaignWorkflow` becomes a loop of passes. Its input is `{CampaignID, Generation}`; generation 0 reads as 1. One pass:

1. `intake` reads the campaign row, its tasks and the tracker, and returns what the pass acts on (`Daemon.campaignIntake`): the state, the holding, queued and stalled counts, the queued refs, the ranked candidates, `omitted`, the waiting issues with their blockers, whether the campaign is drained, and a tracker error if any. It writes the summary to `campaigns.intake` for `show` and the console (`store.SetCampaignIntake`). A row whose generation is past the input's returns `Stale`, and the workflow returns at once: a newer generation runs.
2. A tracker error (`ErrRateLimited`, a timeout, an unknown milestone) skips intake for the pass. The pass logs "campaign C-0001 intake skipped: <error>" when the error's text differs from the last one it logged, and logs "campaign C-0001 intake resumed" when a pass reads the tracker again.
3. Belaying stops intake: no pick, no start, and the loop waits for each open task to end (`awaitTask`, unchanged), then runs `campaign-end`.
4. Drained ends the campaign: no task that hasn't landed or been dropped, no ready candidate and no waiting issue. `campaign-end` logs "campaign C-0001 ended: drained; landed 5, dropped 1". A campaign started with `--watch` never drains and runs until belayed (open question 5).
5. Free slots go to queued tasks first, oldest first, with one wake each on `task-orders` (`wake-queued`).
6. Any free slot left goes to candidates: the first ones in order for a refs campaign, a pick for a query campaign (section 5), or the first in rank order for `pick: ranked`.
7. `start-task`, one step per issue, re-reads the issue with `Get` and skips it with a log when it closed, gained an open blocker, or entered another campaign's open task since the intake. It builds the branch (`campaignBranch`, unchanged) and checks the remote (`remoteBranch`). It inserts the task under the slot check (`store.InsertTask`) with "campaign C-0001 picked o/r#12 on H-0031 (Command): <title>", or "started o/r#12" for a refs campaign. Then the workflow starts `campaign/<id>/task/<ref>` as a child. A branch already on the remote, or one another open task holds, inserts the task as `dropped` with that reason, which leaves the ref out from then on; `ErrNoSlot` and `OpenTaskError` skip it for this pass.
8. The pass counter moves on, and at 100 the workflow continues as the next generation (section 7).
9. The loop waits on `campaign-wake` for at most the recheck interval, 15 minutes.

`campaign-wake` carries `{kind, ref}`, where the kind is `task-ended`, `issues-filed` or `belayed`. The message only wakes the loop; the pass reads the rows. The findings workflow sends `issues-filed` to every running campaign's current generation after `findings-summary` and after a review restores anything (`wakeCampaigns`, a step). The belay sends `belayed`.

Every read of the store, the tracker, git or the clock is a step, and every wait a `dbos.Recv` timeout or `dbos.Sleep`. A pass lists the tracker once per wake. Wakes are bounded by task ends, filing batches and the timer, so a campaign makes a few tracker calls per wake: one page per 100 issues, plus a `blocked_by` read per blocked issue.

### 7. Generations

A generation is a workflow. Generation 1 keeps the id `campaign/<id>`, and generation n from 2 on is `campaign/<id>/gen/<n>` (`store.CampaignWorkflowID(id, gen)`). The handover follows the crew tour: step `next-generation` moves `campaigns.generation` from n to n+1 if it is still n and logs "campaign C-0001 continues as generation 3" (`store.NextCampaignGeneration`), then the workflow starts the next generation as a child it never awaits and returns `CampaignResult{Continued: n+1}`.

Nothing crosses a generation but its number. The rows hold the tasks, the slots and the campaign's state. The last offer is forgotten (section 5), and a pick never stays open across a handover, because the loop waits for each pick before it counts the pass.

Whoever wakes the campaign reads its generation from the row and sends to that workflow when it is live (`notifyCampaign`, like `notifyTask`). A wake sent to a generation that is handing over is lost, and the next generation's first pass reads the rows anyway. The task's end goes the same way, from a new step `tell-campaign`, and `TaskInput.Parent` is no longer read.

Startup starts each open campaign's current generation (`attachCampaigns` with `CampaignWorkflowID(c.ID, c.Generation)`). A crash between `next-generation` and the child's start is covered twice: DBOS recovers generation n, which replays the step and starts the child, and the startup starts it too under the same id and input.

The belay closes the open pick hail of the current generation (section 10). A generation raising a pick just after the belay read the row checks the campaign after the raise and closes it, as the task does (`closeIfBelayed`).

Stage 3's campaign workflow recorded `campaign-tasks`, `check-task` and `campaign-end`; the new loop starts with `intake`. A stage 3 campaign recovered by this code fails with `ErrorCodeUnexpectedStep`, and its tasks would too, because section 8 adds steps to them. Hence the startup refusal of section 1: "campaign C-0001 was started by an earlier bmus and can't resume; belay it with that version, or delete bridge.db" (open question 1).

### 8. The task workflow

Three changes, and the rounds, triage, stalls and land stay as they are:

- **Stopping.** The `check-campaign` step returns why the task should stop: the campaign being belayed, or the task's `drop_requested` (`taskRun.stopping`, which replaces `belaying`). Every place that drops on a belay drops on either, with its reason: "campaign belayed" or "issue discarded on H-0012".
- **Slots on retry.** A `retry` takes a slot first (section 4). `queued` is a wait like any other: a stop drops it, and the campaign's wake or the recheck makes it try again.
- **The end.** `tell-campaign` sends `task-ended` on `campaign-wake` to the campaign's current generation (section 7).

### 9. Discarded issues

A `tracker_review` discard of an issue with an open task in any campaign drops that task (section 4.6 of the campaigns plan). The `review-discard` step, once `Close` has succeeded and the finding row has moved, requests the drop (`Daemon.dropDiscardedTask`):

1. `store.RequestTaskDrop(ref, why)` finds the open task of the ref (`openTaskOf`) and sets its `drop_requested` to "issue discarded on H-0012", with one entry "o/r#12: issue discarded on H-0012; the task drops", in one transaction. A task that landed or dropped, or one already asked, is left alone.
2. The task's sweep from the belay runs for that task alone (`sweepTask`, factored out of `belayCampaign`): its open hails close timed out with "issue discarded", its open orders are withdrawn or belayed, and a queued task gets a wake.

The request commits before the sweep, and the task checks after every step that gives it an order or a hail, so either the sweep sees the new order or hail, or the task sees the request. It all runs inside `review-discard`, which keeps the findings workflow's step sequence and is safe to repeat. After a land, the discard closes the issue and nothing more; a stage 5 task's open pull request is the Forge's to close.

An issue the parent offered but hasn't started is caught by `start-task`'s `Get` (section 6).

### 10. Belay

`bmus campaign belay` keeps stage 3's order: set `belaying`, then sweep each open task. It adds two things. The open `campaign_pick` hail of the current generation closes timed out with "campaign belayed" (`closeBelayedHail`), and the parent gets a `belayed` wake. The parent then stops intake, waits for its tasks to drop and ends the campaign. A queued task gets a wake from the sweep and drops. The result's `hails` lists the pick hail too.

### 11. CLI and RPCs

```
bmus campaign run --repo <name> [--base <ref>] (--division <d> | --assignee <crew>)
                  (--issue <ref>... | [--label <l>]... [--milestone <title>] [--parent <ref>] [--all-open])
                  [--max-in-flight 2] [--pick command|ranked] [--watch]
                  [--review-division science] [--max-rounds 3] [--land push] [--branch <name>]
bmus campaign list [--json]
bmus campaign show <id> [--json]
bmus campaign belay <id> [--reason <text>]
```

`CampaignRunArgs.issue` becomes `issues`, a list, beside `labels`, `milestone`, `parent`, `all_open`, `max_in_flight` (a pointer, like `max_rounds`), `pick` and `watch`. The run refuses, before anything is written: refs and a query together, or neither; a query with no label, milestone or parent without `--all-open`; a `bmus:` label; `--branch` with more than one ref or with a query; `--max-in-flight` outside 1 to 10; an unknown pick mode; `--pick` or `--watch` on a refs campaign. Each ref goes through stage 3's checks (`Canon`, `Get`, closed, another open task), and the remote branch check runs for each ref's default branch. A query is listed once, which refuses an unknown milestone or parent, and its counts go in the run's line.

The run inserts the campaign with no task (`store.InsertCampaign` loses its task argument) and starts generation 1. The first pass starts the tasks. Its line reads "campaign C-0001 running over label auth, milestone v2 on app from main: 6 open issues, 4 ready, 2 waiting; up to 2 in flight, picked by Command; work in eng, reviews in science, up to 3 rounds, landing by push" (`CampaignRunText`).

`list` prints ID, STATE, REPO, QUERY, IN FLIGHT ("2/2"), LANDED, DROPPED, STALLED. `show` prints the campaign (query, limit, pick mode, generation, open pick hail, the last intake's counts and time, then each waiting issue with its open blockers), then one row per task (REF, STATE, ROUND, HEAD, OPEN ORDER, OPEN HAIL, PICKED BY, WHY), then the orders as today. Titles and reasons go through `oneLine`. `CampaignView` and `CampaignTaskView` gain the new columns.

### 12. Console

A campaign panel, kept small: one card per campaign that hasn't ended, with its query, "2 of 2 in flight", the last intake's ready and waiting counts, and one row per task that hasn't ended (ref, title, state, round, the open order or hail). A row links to the order or hail card where the page has one. The snapshot gains `campaigns` (`CampaignView`s of open campaigns), and the page reads `GET /api/campaigns` again on each `campaign` log entry. Titles render as text children.

A `campaign_pick` that reaches the captain uses `HailCard`, as triage does: the candidates as a numbered list (ref, title, labels, "blocks 2", "unreviewed") in place of the raw context, the option buttons, and the decision field with the placeholder `[3, 1]`. The drop prompt becomes "Drop o/r#12 without landing? Its issue stays open." (`dropPrompt`).

The panel is new UI and needs screenshots for the captain's approval before it merges.

### 13. Regulations

- `campaign_pick` goes to Command by default. The default `regs.yaml` gains a comment after the campaign_triage one: listing `campaign_pick` under `captain_only` hands every pick to the captain. No `captain_only` index moves.
- `campaign_pick` joins `isCampaignHail`, `checkCampaignAnswer` and classify's campaign branch with a countermand window like triage.
- A bridge with no `regs.yaml` sends every pick to the captain.

### 14. Where stage 4 stops, and other open work

**Stage 5.** The ready filter's blocker rule is one function (`readyOf`), and stacking changes it to "every blocker closed but at most one, whose task has landed". A stacked task's first order starts from `order:<head>` of that blocker: stage 1's bases take it, and the task row gains a round 1 base in place of the campaign's. The discard's sweep gains closing the task's pull request. `land` dispatches on `campaigns.land`, untouched here. Nothing in the intake loop depends on the land mode.

**Breakdowns.** Out of this stage (open question 4). Today an implementer who finds the issue too big can file findings with `blocked_by`, and the captain drops the task on its stall.

**Budgets.** Picks cost consults outside every order budget, as triage does. The intake summary counts picks raised, and `campaign-end` logs the total ("12 picks"), so the captain can see what a campaign spent on them.

**#128 (security review).** Tracker titles, labels and bodies from every issue a query lists reach Command's consult as context. A hostile issue can argue to be picked; it can't widen the answer past the offered candidates and free slots, and its text then goes fenced into the work order as with `--issue`. On GitHub only collaborators with triage access set labels, milestones and parents, which is why a query needs one of them unless `--all-open`. The crew's findings carry agent-chosen labels and can enter a label query; `tracker_review`'s discard is the brake. The pick answer holds numbers, and a ref can't trip or dodge an option rule. Titles render as text in the panel and the pick card.

**#127 (chaos).** A seeded run could kill the bridge mid-pass and mid-handover and check that each picked issue gets one task. I'd add it after the exit run.

**#125 (egress hails)** adds a `captain_only` entry; `campaign_pick` adds none, so nothing renumbers.

**#177 (carried answers mid-run)** applies to campaign orders like any order.

**#112 and #113 (backups).** The new columns are in the backup like any other.

**#188 and #158.** Stage 4's manual run can share the scratch GitHub repository with the open stage 2 and 3 runs.

### 15. Ordering

1. Schema and store (section 1): the columns, `queued`, `InsertTask` and `TakeTaskSlot` with their slot counts, `RequestTaskDrop`, `NextCampaignGeneration`, `SetCampaignIntake`, `CampaignWorkflowID`, `InsertCampaign` without its task, the startup refusal.
2. In parallel with 1: `campaign_pick` (section 5): the category, `CampaignPickContext`, the builder and its fitting, `parseCampaignPick`, `checkCampaignAnswer`, classify, the default `regs.yaml` comment.
3. The ready filter and ranking as pure functions over items and task rows (`readyOf`, section 3), with the query's JSON.
4. The intake loop and generations (sections 6 and 7), `notifyCampaign`, `wakeCampaigns` from the findings workflow.
5. The task's changes (section 8) and the discard (section 9), with `sweepTask` factored out of the belay (section 10).
6. CLI and RPCs (section 11).
7. Console (section 12), after the screenshots are approved.
8. The exit test, a dated decisions log entry per ticket, and the README's Stage 4 tick.

## Verification

1. `go build ./... && go vet ./... && go test ./...`; `cd combadge && npm run build && npm test`; `cd web && npm test && npm run e2e`.
2. Store: a stage 3 database opens with its rows and the new columns' defaults, and startup refuses while one of its campaigns is open, naming it. `InsertTask` refuses past the limit counting queued tasks; `TakeTaskSlot` counts holding tasks only and queues otherwise; two queued tasks racing for one slot get one. `RequestTaskDrop` leaves landed and dropped tasks alone and writes once. `SetTask` leaves `drop_requested` as it was. `NextCampaignGeneration` moves once.
3. Ready filter, as table tests: closed, open in this campaign in each state, open in another campaign (left out of a query, waiting in a refs campaign), blockers open inside and outside the query and in another repository, nil `BlockedBy` logged once, `bmus:unreviewed` ready and flagged, a cycle waiting, ranking by blocks and then age, a refs campaign's order, the 500-item note.
4. Pick hail: the question holds no ref or title; contexts of 50 candidates with 1 KiB bodies in the characters JSON escapes longest fit 32 KiB, and a 51st is omitted; `parseCampaignPick` takes `pick`, `none`, `[3,1]` and a fenced list, and refuses a number out of range, a repeat, more than `free`, `1.0`, `"1"` and an object; the normal form and option; a ref fitting `delete|destroy|force` in a title leaves the pick with Command.
5. Intake, on fake beams with the fake tracker: an empty pick raises nothing on an unchanged offer and raises again when an issue is filed; Command's pick acts only after an 8s window, and a captain's countermand inside it is acted on; a pick naming an issue closed meanwhile skips it with a log; a branch already on the remote inserts the task dropped; `ErrRateLimited` logs once, skips the pass, and logs the resumption; a drained query campaign ends, and `--watch` keeps one running; a refs campaign starts its refs in order with no hail.
6. Generations: with the pass limit set to 3 in a test (`Config.campaignPasses`), the campaign hands over twice, a task ending during the handover wakes the new generation or is read by its first pass, and the bridge restarted between `next-generation` and the child's start runs one generation 3.
7. Discard: an answered `tracker_review` discarding an issue whose task has an open work order withdraws or belays it and drops the task with no stall hail; one with an open triage, stall or land hail closes it timed out and drops; a queued task drops; a landed task's issue is closed and nothing else happens; a discard racing `create-work` (a test hook, as `TestCampaignBelayRacesStep`) drops the task once.
8. Belay: with a pick hail open, two tasks working and one queued, the belay closes the pick, ends both orders, wakes the queued task, and the campaign ends with no stall hail.
9. Slots: a stalled task frees its slot and a new pick takes it; its retry queues, then runs when a task lands; `land` on a stall takes no slot.
10. Exit test (holodeck, fake tracker, a bare repository as app's registered remote, default `regs.yaml` with `countermand_window: 0`, standing orders on). Issues #1 to #6, with #5 blocked by #1 and #6 blocked by #2. Sorell and kirk work in eng's pool, tuvok reviews in science. Command's holodeck answers every pick with `pick`, which takes #1 and #2 first: each blocks a waiting issue. `bmus campaign run --repo app --division eng --label backlog --max-in-flight 2`. While #1's review runs, an order outside the campaign, on a crew member of ops with its own script (`crewHolodeck`), files one finding labelled `backlog`, and its findings workflow wakes the campaign. The test answers each land hail `land` and closes the landed issue on the fake tracker, as a merge would. A store hook records the holding count after every task write, and the test checks it never passes 2. Neither #5 nor #6 has a task row before its blocker's issue closed. The finding, filed as #7 with `bmus:unreviewed`, is picked in a later pick. All seven tasks land and the campaign ends drained.
11. Manual, once: a scratch GitHub repository with five issues under a label, two blocked through GitHub's dependencies, sdk harness, three crew members; Command picks, the captain lands each branch and closes its issue, and the dependents start after.

## Open questions

1. **Stage 3 campaigns at upgrade.** I'd add the columns through `addedColumns` and refuse to start while a stage 3 campaign is open, telling the captain to belay it with the earlier binary. Replaying its workflows can't work (section 7), and refusing the whole database would throw away finished campaigns for no gain.
2. **A pick mode without Command.** I'd add `--pick ranked`: the bridge starts ready issues in rank order with no hail and no consult. It suits a well-groomed backlog, costs nothing, and gives tests a deterministic path. `command` stays the default.
3. **Unreviewed issues.** I'd pick them, flagged in the context, as the campaigns plan wants: `tracker_review` has no timeout, and skipping them would leave the crew's findings out of every campaign until the captain answers. A `--reviewed-only` flag can come later if picks of noise show up.
4. **Breakdowns.** I'd leave them out of stage 4. A breakdown would file sub-issues with blockers and drop or park the task, which is a third tracker write path with its own review. Section 6 of the campaigns plan doesn't list it for stage 4, and the findings path already covers the common case.
5. **When a query campaign ends.** I'd end it when drained, with `--watch` to keep it polling until belayed. A drained campaign that keeps listing the tracker every 15 minutes spends API calls on nothing, and the captain can start another.
6. **Stalled tasks and slots.** I'd free the slot on a stall and queue the retry, as section 4.5 of the campaigns plan says. Keeping the slot would stop intake while the captain thinks, which is simpler and arguably the safer default; it changes one line in each slot count.

## Assumptions

- GitHub's `blocked_by` reflects a closed blocker within a pass or two, and the dependency API stays available to the bridge's token.
- A query campaign rarely lists more than a few hundred open issues; past 500, the captain narrows the query.
- DBOS delivers a message sent from a step to a live workflow, and a message to a workflow that has returned is never read, without error.
- Starting a workflow whose id exists returns the existing one, whatever the input, so the startup and a recovered generation can both start the next generation.
- Command's pick, like its triage, takes a few seconds to a minute per consult, well inside the consult timeout.
