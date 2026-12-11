package bridge

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tscolari/bmus/internal/store"
	"github.com/tscolari/bmus/internal/tracker"
	"github.com/tscolari/bmus/internal/tracker/trackertest"
)

func TestCampaignQueryJSON(t *testing.T) {
	for _, tc := range []struct {
		name string
		q    CampaignQuery
		want string
	}{
		{"refs", CampaignQuery{Refs: []string{"#12", "#14"}}, `{"refs":["#12","#14"]}`},
		{"query", CampaignQuery{Labels: []string{"auth", "api"}, Milestone: "v2", Parent: "#40"},
			`{"labels":["auth","api"],"milestone":"v2","parent":"#40"}`},
		{"label", CampaignQuery{Labels: []string{"auth"}}, `{"labels":["auth"]}`},
		{"milestone", CampaignQuery{Milestone: "v2"}, `{"milestone":"v2"}`},
		{"parent", CampaignQuery{Parent: "#40"}, `{"parent":"#40"}`},
		{"all open", CampaignQuery{AllOpen: true}, `{"all_open":true}`},
		{"watch", CampaignQuery{Labels: []string{"auth"}, Watch: true}, `{"labels":["auth"],"watch":true}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, tc.q.Check())
			assert.JSONEq(t, tc.want, tc.q.JSON())
			got, err := ParseCampaignQuery(tc.q.JSON())
			require.NoError(t, err)
			assert.Equal(t, tc.q, got)
		})
	}
}

func TestCampaignQueryRefused(t *testing.T) {
	for _, tc := range []struct {
		name, json, want string
	}{
		{"empty", ``, "empty"},
		{"blank", `  `, "empty"},
		{"empty object", `{}`, "needs a label, a milestone or a parent"},
		{"all open false", `{"all_open":false}`, "needs a label, a milestone or a parent"},
		{"null", `null`, "want a JSON object"},
		{"list", `["#1"]`, "want a JSON object"},
		{"second value", `{"refs":["#1"]} {}`, "one JSON object only"},
		{"unknown field", `{"refs":["#1"],"state":"open"}`, "unknown field"},
		{"refs and labels", `{"refs":["#1"],"labels":["auth"]}`, "refs or a query, not both"},
		{"refs and milestone", `{"refs":["#1"],"milestone":"v2"}`, "refs or a query, not both"},
		{"refs and parent", `{"refs":["#1"],"parent":"#40"}`, "refs or a query, not both"},
		{"refs and all open", `{"refs":["#1"],"all_open":true}`, "refs or a query, not both"},
		{"refs and watch", `{"refs":["#1"],"watch":true}`, "a refs campaign ends with its refs"},
		{"watch alone", `{"watch":true}`, "needs a label, a milestone or a parent"},
		{"no refs", `{"refs":[]}`, "refs is empty"},
		{"empty ref", `{"refs":["#1",""]}`, "empty ref"},
		{"repeated ref", `{"refs":["#1","#2","#1"]}`, "#1 given twice"},
		{"all open with label", `{"all_open":true,"labels":["auth"]}`, "drop the label"},
		{"all open with parent", `{"all_open":true,"parent":"#40"}`, "drop the label"},
		{"bmus label", `{"labels":["auth","bmus:unreviewed"]}`, `"bmus:unreviewed" is the bridge's`},
		{"bmus label in any case", `{"labels":["BMUS:Other"]}`, `"BMUS:Other" is the bridge's`},
		{"empty label", `{"labels":[""]}`, "empty label"},
		{"blank milestone", `{"milestone":" "}`, "blank milestone"},
		{"blank parent", `{"parent":" ","labels":["a"]}`, "blank parent"},
		{"spaced label", `{"labels":["auth "]}`, `label "auth " has leading or trailing space`},
		{"spaced milestone", `{"milestone":" v2"}`, `milestone " v2" has leading or trailing space`},
		{"spaced parent", `{"parent":"#40\n"}`, `has leading or trailing space`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseCampaignQuery(tc.json)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

func TestCampaignQueryCanonical(t *testing.T) {
	f := &trackertest.Fake{}

	q, err := CampaignQuery{Refs: []string{" #3", "#1 "}}.Canonical(f.Canon)
	require.NoError(t, err)
	assert.Equal(t, CampaignQuery{Refs: []string{"#3", "#1"}}, q, "canonical, in the captain's order")

	q, err = CampaignQuery{Labels: []string{"auth"}, Parent: "#40", Watch: true}.Canonical(f.Canon)
	require.NoError(t, err)
	assert.Equal(t, CampaignQuery{Labels: []string{"auth"}, Parent: "#40", Watch: true}, q)

	_, err = CampaignQuery{Refs: []string{"#3", " #3"}}.Canonical(f.Canon)
	require.ErrorContains(t, err, `refs #3 and  #3 are both #3`)

	_, err = CampaignQuery{Refs: []string{"#3", "o/r#4"}}.Canonical(f.Canon)
	require.ErrorIs(t, err, tracker.ErrBadRef)

	_, err = CampaignQuery{Parent: "nope"}.Canonical(f.Canon)
	require.ErrorIs(t, err, tracker.ErrBadRef)

	_, err = CampaignQuery{Labels: []string{"bmus:unreviewed"}}.Canonical(f.Canon)
	require.ErrorContains(t, err, "the bridge's")
}

func TestCampaignTrackerQuery(t *testing.T) {
	q := CampaignQuery{Labels: []string{"auth"}, Milestone: "v2", Parent: "#40"}
	tq, ok := q.TrackerQuery()
	require.True(t, ok)
	assert.Equal(t, tracker.Query{Labels: []string{"auth"}, Milestone: "v2", Parent: "#40", State: tracker.StateOpen, Limit: 500}, tq)

	tq, ok = CampaignQuery{AllOpen: true}.TrackerQuery()
	require.True(t, ok)
	assert.Equal(t, tracker.Query{State: tracker.StateOpen, Limit: campaignListLimit}, tq)

	_, ok = CampaignQuery{Refs: []string{"#1"}}.TrackerQuery()
	assert.False(t, ok, "a refs campaign reads each ref with Get")
}

func TestListingFull(t *testing.T) {
	assert.False(t, listingFull(make([]tracker.Item, campaignListLimit-1)))
	assert.True(t, listingFull(make([]tracker.Item, campaignListLimit)))
}

// open is an open issue o/r#n with its open blockers: deps nil is no
// dependency data, and no deps is an empty list.
func open(n int, deps ...string) tracker.Item {
	bl := []string{}
	if deps != nil {
		bl = deps
	}
	return tracker.Item{Ref: fmt.Sprintf("o/r#%d", n), Title: fmt.Sprintf("issue %d", n), State: tracker.StateOpen, BlockedBy: bl}
}

// canonOR is a tracker serving o/r: refs o/r#<n>, in any letter case,
// written in lower case.
func canonOR(ref string) (string, error) {
	n, ok := strings.CutPrefix(strings.ToLower(ref), "o/r#")
	if !ok || n == "" || strings.Trim(n, "0123456789") != "" {
		return "", fmt.Errorf("%w: %q is not in o/r", tracker.ErrBadRef, ref)
	}
	return "o/r#" + n, nil
}

// newestFirst is items as List returns them without a parent: the
// highest number first.
func newestFirst(items ...tracker.Item) []tracker.Item {
	out := make([]tracker.Item, len(items))
	for i, it := range items {
		out[len(items)-1-i] = it
	}
	return out
}

// sorted is a readyIssues as refs: ready, waiting (with blockers and
// holder), out (with reason and detail), and the no-dependency refs.
type sorted struct {
	ready   []string
	waiting []string
	out     []string
	noDeps  []string
}

func sortOf(r readyIssues) sorted {
	var s sorted
	for _, it := range r.Ready {
		e := fmt.Sprintf("%s blocks %d", it.Item.Ref, it.Blocks)
		if it.Unreviewed {
			e += " unreviewed"
		}
		s.ready = append(s.ready, e)
	}
	for _, w := range r.Waiting {
		e := w.Item.Ref + " on [" + strings.Join(w.Blockers, " ") + "]"
		if w.HeldBy != "" {
			e += " held by " + w.HeldBy
		}
		s.waiting = append(s.waiting, e)
	}
	for _, o := range r.Out {
		s.out = append(s.out, strings.TrimSpace(o.Ref+" "+o.Reason+" "+o.Task+o.Campaign))
	}
	s.noDeps = r.NoDeps
	return s
}

func TestReadyOf(t *testing.T) {
	query := CampaignQuery{Labels: []string{"backlog"}}
	refs := func(ns ...int) CampaignQuery {
		var q CampaignQuery
		for _, n := range ns {
			q.Refs = append(q.Refs, fmt.Sprintf("o/r#%d", n))
		}
		return q
	}
	task := func(n int, state string) store.CampaignTask {
		return store.CampaignTask{CampaignID: "C-0001", Ref: fmt.Sprintf("o/r#%d", n), State: state}
	}
	closed := func(n int) tracker.Item {
		it := open(n)
		it.State = tracker.StateClosed
		it.BlockedBy = nil
		return it
	}
	foreign := func(ref string) tracker.Item {
		return tracker.Item{Ref: ref, State: tracker.StateOpen, BlockedBy: []string{}}
	}
	unreviewed := func(it tracker.Item, label string) tracker.Item {
		it.Labels = []string{"backlog", label}
		return it
	}
	noDeps := func(it tracker.Item) tracker.Item {
		it.BlockedBy = nil
		return it
	}
	allStates := []string{store.TaskWorking, store.TaskReviewing, store.TaskTriage, store.TaskFixing, store.TaskLanding,
		store.TaskStalled, store.TaskQueued, store.TaskLanded, store.TaskDropped}

	type tcase struct {
		name      string
		q         CampaignQuery
		items     []tracker.Item
		tasks     []store.CampaignTask
		elsewhere map[string]string
		want      sorted
	}
	cases := []tcase{
		{name: "closed, refs campaign", q: refs(1, 2), items: []tracker.Item{closed(1), open(2)},
			want: sorted{ready: []string{"o/r#2 blocks 0"}, out: []string{"o/r#1 closed"}}},
		{name: "closed, query campaign", q: query, items: newestFirst(closed(1), open(2)),
			want: sorted{ready: []string{"o/r#2 blocks 0"}, out: []string{"o/r#1 closed"}}},
		{name: "closed with a task", q: refs(1), items: []tracker.Item{closed(1)}, tasks: []store.CampaignTask{task(1, store.TaskLanded)},
			want: sorted{out: []string{"o/r#1 closed"}}},
		{name: "another campaign's open task, query campaign", q: query, items: newestFirst(open(1), open(2)),
			elsewhere: map[string]string{"o/r#2": "C-0002"},
			want:      sorted{ready: []string{"o/r#1 blocks 0"}, out: []string{"o/r#2 elsewhere C-0002"}}},
		{name: "another campaign's open task, refs campaign", q: refs(2, 1), items: []tracker.Item{open(2), open(1)},
			elsewhere: map[string]string{"o/r#2": "C-0002"},
			want:      sorted{ready: []string{"o/r#1 blocks 0"}, waiting: []string{"o/r#2 on [] held by C-0002"}}},
		{name: "another campaign's open task and a blocker, refs campaign", q: refs(2), items: []tracker.Item{open(2, "o/r#9")},
			elsewhere: map[string]string{"o/r#2": "C-0002"},
			want:      sorted{waiting: []string{"o/r#2 on [o/r#9] held by C-0002"}}},
		{name: "this campaign's task wins over another's", q: refs(2), items: []tracker.Item{open(2)},
			tasks: []store.CampaignTask{task(2, store.TaskDropped)}, elsewhere: map[string]string{"o/r#2": "C-0002"},
			want: sorted{out: []string{"o/r#2 task dropped"}}},
		{name: "blocker open inside the query", q: query, items: newestFirst(open(1), open(2, "o/r#1")),
			want: sorted{ready: []string{"o/r#1 blocks 1"}, waiting: []string{"o/r#2 on [o/r#1]"}}},
		{name: "blocker open outside the query", q: query, items: newestFirst(open(1), open(2, "o/r#30")),
			want: sorted{ready: []string{"o/r#1 blocks 0"}, waiting: []string{"o/r#2 on [o/r#30]"}}},
		{name: "blocker open in another repository", q: query, items: newestFirst(open(1, "x/y#5")),
			want: sorted{waiting: []string{"o/r#1 on [x/y#5]"}}},
		{name: "blocker in this campaign's landed task", q: query, items: newestFirst(open(1), open(2, "o/r#1")),
			tasks: []store.CampaignTask{task(1, store.TaskLanded)},
			want:  sorted{waiting: []string{"o/r#2 on [o/r#1]"}, out: []string{"o/r#1 task landed"}}},
		{name: "blocker open, refs campaign", q: refs(1, 2), items: []tracker.Item{open(1, "o/r#2"), open(2)},
			want: sorted{ready: []string{"o/r#2 blocks 1"}, waiting: []string{"o/r#1 on [o/r#2]"}}},
		{name: "nil BlockedBy is unblocked and reported", q: query, items: newestFirst(noDeps(open(1)), open(2), noDeps(open(3))),
			elsewhere: map[string]string{"o/r#3": "C-0002"},
			want:      sorted{ready: []string{"o/r#1 blocks 0", "o/r#2 blocks 0"}, out: []string{"o/r#3 elsewhere C-0002"}, noDeps: []string{"o/r#1"}}},
		{name: "nil BlockedBy waiting on another campaign is reported", q: refs(1), items: []tracker.Item{noDeps(open(1))},
			elsewhere: map[string]string{"o/r#1": "C-0002"},
			want:      sorted{waiting: []string{"o/r#1 on [] held by C-0002"}, noDeps: []string{"o/r#1"}}},
		{name: "unreviewed ready and flagged", q: query,
			items: newestFirst(open(1), unreviewed(open(2), labelUnreviewed), unreviewed(open(3), "BMUS:Unreviewed"), unreviewed(open(4, "o/r#1"), labelUnreviewed)),
			want: sorted{ready: []string{"o/r#1 blocks 1", "o/r#2 blocks 0 unreviewed", "o/r#3 blocks 0 unreviewed"},
				waiting: []string{"o/r#4 on [o/r#1]"}}},
		{name: "cycle waits", q: query, items: newestFirst(open(1, "o/r#2"), open(2, "o/r#3"), open(3, "o/r#1"), open(4)),
			want: sorted{ready: []string{"o/r#4 blocks 0"}, waiting: []string{"o/r#3 on [o/r#1]", "o/r#2 on [o/r#3]", "o/r#1 on [o/r#2]"}}},
		{name: "ranked by blocks, then oldest first", q: query,
			items: newestFirst(open(1), open(2), open(3), open(4), open(5), open(6, "o/r#4"), open(7, "o/r#4", "o/r#2"), open(8, "o/r#2"),
				open(9, "o/r#5", "o/r#5"), open(10, "o/r#30")),
			want: sorted{ready: []string{"o/r#2 blocks 2", "o/r#4 blocks 2", "o/r#5 blocks 1", "o/r#1 blocks 0", "o/r#3 blocks 0"},
				waiting: []string{"o/r#10 on [o/r#30]", "o/r#9 on [o/r#5 o/r#5]", "o/r#8 on [o/r#2]", "o/r#7 on [o/r#4 o/r#2]", "o/r#6 on [o/r#4]"}}},
		{name: "blocks count waiting issues only", q: query, items: newestFirst(open(1), open(2, "o/r#1")),
			tasks: []store.CampaignTask{task(2, store.TaskWorking)},
			want:  sorted{ready: []string{"o/r#1 blocks 0"}, out: []string{"o/r#2 task working"}}},
		{name: "a parent's order breaks ties", q: CampaignQuery{Parent: "o/r#40"},
			items: []tracker.Item{open(3), open(1), open(2), open(4, "o/r#2")},
			want:  sorted{ready: []string{"o/r#2 blocks 1", "o/r#3 blocks 0", "o/r#1 blocks 0"}, waiting: []string{"o/r#4 on [o/r#2]"}}},
		{name: "refs campaign keeps the captain's order", q: refs(5, 1, 3, 4, 2),
			items: []tracker.Item{open(5), open(1), open(3), open(2), open(4, "o/r#3")},
			want:  sorted{ready: []string{"o/r#5 blocks 0", "o/r#1 blocks 0", "o/r#3 blocks 1", "o/r#2 blocks 0"}, waiting: []string{"o/r#4 on [o/r#3]"}}},
		{name: "a parent's sub-issue in another repository is out", q: CampaignQuery{Parent: "o/r#40"},
			items: []tracker.Item{open(1), foreign("x/y#7"), open(2, "x/y#7")},
			want:  sorted{ready: []string{"o/r#1 blocks 0"}, waiting: []string{"o/r#2 on [x/y#7]"}, out: []string{"x/y#7 foreign"}}},
		{name: "a ref the tracker writes otherwise is out", q: query, items: newestFirst(open(1), foreign("O/R#2")),
			want: sorted{ready: []string{"o/r#1 blocks 0"}, out: []string{"O/R#2 foreign"}}},
		{name: "a refs campaign's issue transferred away is out", q: refs(3, 1), items: []tracker.Item{foreign("x/y#9"), open(1)},
			want: sorted{ready: []string{"o/r#1 blocks 0"}, out: []string{"x/y#9 foreign"}}},
		{name: "a refs campaign's issue it didn't name is out", q: refs(1), items: []tracker.Item{open(1), open(2)},
			want: sorted{ready: []string{"o/r#1 blocks 0"}, out: []string{"o/r#2 unnamed"}}},
		{name: "a refs campaign orders by its refs, not the items", q: refs(3, 1, 2),
			items: []tracker.Item{open(1), open(2), open(3)},
			want:  sorted{ready: []string{"o/r#3 blocks 0", "o/r#1 blocks 0", "o/r#2 blocks 0"}}},
		{name: "a ref listed twice counts once", q: query, items: []tracker.Item{open(2), open(1), open(2)},
			want: sorted{ready: []string{"o/r#1 blocks 0", "o/r#2 blocks 0"}}},
		{name: "empty", q: query, want: sorted{}},
	}
	for _, state := range allStates {
		cases = append(cases,
			tcase{name: "this campaign's task " + state + ", query campaign", q: query, items: newestFirst(open(1), open(2)),
				tasks: []store.CampaignTask{task(2, state)},
				want:  sorted{ready: []string{"o/r#1 blocks 0"}, out: []string{"o/r#2 task " + state}}},
			tcase{name: "this campaign's task " + state + ", refs campaign", q: refs(2, 1), items: []tracker.Item{open(2), open(1)},
				tasks: []store.CampaignTask{task(2, state)},
				want:  sorted{ready: []string{"o/r#1 blocks 0"}, out: []string{"o/r#2 task " + state}}})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, sortOf(readyOf(tc.q, canonOR, tc.items, tc.tasks, tc.elsewhere)))
		})
	}
}

func TestReadyOfPureAndCandidate(t *testing.T) {
	it := open(1)
	it.Labels = []string{"backlog", labelUnreviewed}
	it.Body = "body"
	w := open(2, "o/r#1")
	items := []tracker.Item{w, it}
	r := readyOf(CampaignQuery{Labels: []string{"backlog"}}, canonOR, items, nil, nil)
	require.Len(t, r.Ready, 1)
	assert.Equal(t, CampaignCandidate{Ref: "o/r#1", Title: "issue 1", Labels: []string{"backlog", labelUnreviewed}, Blocks: 1,
		Unreviewed: true, Body: "body"}, r.Ready[0].candidate())

	r.Waiting[0].Blockers[0] = "changed"
	r.Ready[0].candidate().Labels[0] = "changed"
	assert.Equal(t, []string{"o/r#1"}, items[0].BlockedBy, "the input is left as it was")
	assert.Equal(t, "backlog", items[1].Labels[0])
}
