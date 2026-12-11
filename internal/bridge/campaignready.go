package bridge

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/tscolari/bmus/internal/comms"
	"github.com/tscolari/bmus/internal/store"
	"github.com/tscolari/bmus/internal/tracker"
)

// The campaign query and the ready filter (#205,
// spec/campaigns-stage-4-plan-2026-12-10.md sections 2 and 3). Both are
// pure: the intake loop (#206) reads the tracker and the store in its own
// steps and hands what it read to readyOf.

// campaignListLimit is the most open issues a query campaign's pass lists
// (tracker.Query.Limit). A listing that reaches it is cut to the newest
// ones (listingFull).
const campaignListLimit = 500

// CampaignQuery is what a campaign works through, stored as JSON in
// campaigns.query: either the captain's refs, in the captain's order,
//
//	{"refs": ["o/r#12", "o/r#14"]}
//
// or a tracker query over open issues, with at least one of labels,
// milestone and parent,
//
//	{"labels": ["auth"], "milestone": "v2", "parent": "o/r#40"}
//
// or every open issue, which the captain asks for explicitly
// (--all-open), stored as
//
//	{"all_open": true}
//
// A query campaign with watch set never drains: it runs until belayed
// (decision 5), {"labels": ["auth"], "watch": true}. A refs campaign
// takes no watch.
//
// An empty object is no query and is refused, so a query that lost its
// fields never widens to every open issue.
type CampaignQuery struct {
	Refs      []string `json:"refs,omitempty"`
	Labels    []string `json:"labels,omitempty"`
	Milestone string   `json:"milestone,omitempty"`
	Parent    string   `json:"parent,omitempty"`
	AllOpen   bool     `json:"all_open,omitempty"`
	Watch     bool     `json:"watch,omitempty"`
}

// IsRefs reports whether q is a refs campaign's: the captain's pick, read
// ref by ref with Get.
func (q CampaignQuery) IsRefs() bool { return len(q.Refs) > 0 }

// hasFilter reports whether q names a label, a milestone or a parent.
func (q CampaignQuery) hasFilter() bool {
	return len(q.Labels) > 0 || q.Milestone != "" || q.Parent != ""
}

// Check refuses a query the run would refuse, without asking the
// tracker: refs together with a query field, all_open or watch; neither refs nor
// a query; all_open together with a label, milestone or parent; an empty
// or repeated ref; an empty label or one starting bmus: (in any case, the
// bridge's own labels); a blank milestone or parent; a label, milestone
// or parent with leading or trailing space.
func (q CampaignQuery) Check() error {
	if q.IsRefs() {
		if q.hasFilter() || q.AllOpen {
			return errors.New("a campaign takes refs or a query, not both")
		}
		if q.Watch {
			return errors.New("watch keeps a query campaign running; a refs campaign ends with its refs")
		}
		seen := map[string]bool{}
		for _, r := range q.Refs {
			if strings.TrimSpace(r) == "" {
				return errors.New("empty ref")
			}
			if seen[r] {
				return fmt.Errorf("ref %s given twice", r)
			}
			seen[r] = true
		}
		return nil
	}
	if q.Refs != nil {
		return errors.New("refs is empty: name at least one ref")
	}
	if q.AllOpen && q.hasFilter() {
		return errors.New("all_open lists every open issue: drop the label, milestone and parent, or all_open")
	}
	if !q.AllOpen && !q.hasFilter() {
		return errors.New("a query needs a label, a milestone or a parent; all_open takes every open issue")
	}
	for _, l := range q.Labels {
		if strings.TrimSpace(l) == "" {
			return errors.New("empty label")
		}
		if strings.TrimSpace(l) != l {
			return fmt.Errorf("label %q has leading or trailing space", l)
		}
		if comms.ReservedLabel(l) {
			return fmt.Errorf("label %q is the bridge's: labels starting with %s are refused", l, comms.ReservedLabelPrefix)
		}
	}
	if q.Milestone != "" && strings.TrimSpace(q.Milestone) == "" {
		return errors.New("blank milestone")
	}
	if strings.TrimSpace(q.Milestone) != q.Milestone {
		return fmt.Errorf("milestone %q has leading or trailing space", q.Milestone)
	}
	if q.Parent != "" && strings.TrimSpace(q.Parent) == "" {
		return errors.New("blank parent")
	}
	if strings.TrimSpace(q.Parent) != q.Parent {
		return fmt.Errorf("parent %q has leading or trailing space", q.Parent)
	}
	return nil
}

// Canonical is q with its refs and parent in the tracker's canonical form
// (canon is Tracker.Canon), after Check. It refuses what Check refuses, a
// ref or parent canon refuses, and two refs that are one item.
func (q CampaignQuery) Canonical(canon func(string) (string, error)) (CampaignQuery, error) {
	if err := q.Check(); err != nil {
		return CampaignQuery{}, err
	}
	out := CampaignQuery{Labels: slices.Clone(q.Labels), Milestone: q.Milestone, AllOpen: q.AllOpen, Watch: q.Watch}
	if q.Parent != "" {
		p, err := canon(q.Parent)
		if err != nil {
			return CampaignQuery{}, fmt.Errorf("parent %s: %w", q.Parent, err)
		}
		out.Parent = p
	}
	seen := map[string]string{}
	for _, r := range q.Refs {
		c, err := canon(r)
		if err != nil {
			return CampaignQuery{}, fmt.Errorf("ref %s: %w", r, err)
		}
		if first, dup := seen[c]; dup {
			return CampaignQuery{}, fmt.Errorf("refs %s and %s are both %s", first, r, c)
		}
		seen[c] = r
		out.Refs = append(out.Refs, c)
	}
	return out, nil
}

// JSON is q as campaigns.query stores it. q should have passed Check.
func (q CampaignQuery) JSON() string {
	b, err := json.Marshal(q)
	if err != nil {
		// A struct of strings and a bool always encodes.
		panic(err)
	}
	return string(b)
}

// ParseCampaignQuery reads campaigns.query: one JSON object with only
// CampaignQuery's fields, which passes Check. It doesn't canonicalize;
// what the run stored is canonical already.
func ParseCampaignQuery(s string) (CampaignQuery, error) {
	if strings.TrimSpace(s) == "" {
		return CampaignQuery{}, errors.New("campaign query is empty")
	}
	if !bytes.HasPrefix(bytes.TrimSpace([]byte(s)), []byte("{")) {
		return CampaignQuery{}, errors.New("campaign query: want a JSON object")
	}
	dec := json.NewDecoder(strings.NewReader(s))
	dec.DisallowUnknownFields()
	var q CampaignQuery
	if err := dec.Decode(&q); err != nil {
		return CampaignQuery{}, fmt.Errorf("campaign query: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return CampaignQuery{}, errors.New("campaign query: one JSON object only")
	}
	if err := q.Check(); err != nil {
		return CampaignQuery{}, fmt.Errorf("campaign query: %w", err)
	}
	return q, nil
}

// TrackerQuery is the List query of a query campaign: its labels,
// milestone and parent, open issues only, at most campaignListLimit of
// them. A refs campaign has none (ok false): its pass reads each ref with
// Get.
func (q CampaignQuery) TrackerQuery() (tq tracker.Query, ok bool) {
	if q.IsRefs() {
		return tracker.Query{}, false
	}
	return tracker.Query{
		Labels:    slices.Clone(q.Labels),
		Milestone: q.Milestone,
		Parent:    q.Parent,
		State:     tracker.StateOpen,
		Limit:     campaignListLimit,
	}, true
}

// listingFull reports whether a query campaign's listing reached
// campaignListLimit, so the oldest open issues may be cut from it: the
// pass logs it once.
func listingFull(items []tracker.Item) bool { return len(items) >= campaignListLimit }

// Why an issue is out of a pass (readyIssues.Out).
const (
	outClosed = "closed"
	// outTask: this campaign has a task for the issue, in any state.
	outTask = "task"
	// outElsewhere: another campaign's open task holds the issue, in a
	// query campaign.
	outElsewhere = "elsewhere"
	// outForeign: the issue is outside the repository the tracker serves
	// (Canon refuses its ref or writes it otherwise), such as a parent's
	// sub-issue in another repository or a ref transferred away.
	outForeign = "foreign"
	// outUnnamed: a refs campaign read an issue that isn't one of its
	// refs.
	outUnnamed = "unnamed"
)

// readyIssue is an issue a pass may start: Blocks counts the waiting
// issues of the same pass it blocks, and Unreviewed marks one labelled
// bmus:unreviewed (decision 3).
type readyIssue struct {
	Item       tracker.Item
	Blocks     int
	Unreviewed bool
}

// candidate is r as a campaign_pick candidate; campaignPickHail numbers
// it.
func (r readyIssue) candidate() CampaignCandidate {
	return CampaignCandidate{Ref: r.Item.Ref, Title: r.Item.Title, Labels: slices.Clone(r.Item.Labels),
		Blocks: r.Blocks, Unreviewed: r.Unreviewed, Body: r.Item.Body}
}

// waitingIssue is an open issue that waits: on its open Blockers, or, in
// a refs campaign, on another campaign's open task (HeldBy, that
// campaign's id). Either or both are set.
type waitingIssue struct {
	Item     tracker.Item
	Blockers []string
	HeldBy   string
}

// outIssue is an issue a pass leaves out, with why (outClosed, outTask,
// outElsewhere, outForeign or outUnnamed). Task is this campaign's task's state for outTask, and
// Campaign the other campaign for outElsewhere.
type outIssue struct {
	Ref      string
	Reason   string
	Task     string
	Campaign string
}

// readyIssues is one pass's sort of what it read (readyOf).
type readyIssues struct {
	// Ready is ranked: the order slots fill in, and a pick's candidates.
	Ready []readyIssue
	// Waiting keeps the order the pass read the issues in.
	Waiting []waitingIssue
	Out     []outIssue
	// NoDeps lists the refs, ready or waiting, whose BlockedBy is nil:
	// the tracker keeps no dependency data for them, and they count as
	// unblocked. The caller logs each once.
	NoDeps []string
}

// readyOf sorts the issues a pass read (#205, stage 4 plan section 3).
// items are the tracker's: a query campaign's listing, newest first or
// in a parent's order, or a refs campaign's issues read with Get in the
// captain's order. canon is Tracker.Canon. tasks are this campaign's
// task rows in every state, and elsewhere maps each ref in another
// campaign's open task to that campaign.
//
// An issue is out when it is outside the tracker's repository (canon
// refuses its ref or writes it otherwise), when a refs campaign didn't
// name it, when it is closed, has a task in this campaign, or (in
// a query campaign) is in elsewhere. It waits when (in a refs campaign)
// it is in elsewhere, or when its BlockedBy names any open blocker,
// wherever the blocker is; a cycle waits for ever. A nil BlockedBy counts
// as unblocked. Anything else is ready.
//
// A query campaign's ready issues rank by how many of the pass's waiting
// issues each blocks, most first, then oldest first: the listing
// reversed. Under a parent the listing is the parent's order, and ties
// keep it. A refs campaign's ready issues keep the order of q.Refs. A ref
// listed twice counts once, where it first appears.
func readyOf(q CampaignQuery, canon func(string) (string, error), items []tracker.Item, tasks []store.CampaignTask,
	elsewhere map[string]string) readyIssues {
	own := make(map[string]string, len(tasks))
	for _, t := range tasks {
		own[t.Ref] = t.State
	}
	refs := q.IsRefs()
	named := make(map[string]int, len(q.Refs))
	for i, r := range q.Refs {
		named[r] = i
	}

	var out readyIssues
	// pos is each ready issue's place in the listing, for the age order.
	pos := map[string]int{}
	seen := map[string]bool{}
	for i, it := range items {
		if seen[it.Ref] {
			continue
		}
		seen[it.Ref] = true
		if c, err := canon(it.Ref); err != nil || c != it.Ref {
			out.Out = append(out.Out, outIssue{Ref: it.Ref, Reason: outForeign})
			continue
		}
		if _, ok := named[it.Ref]; refs && !ok {
			out.Out = append(out.Out, outIssue{Ref: it.Ref, Reason: outUnnamed})
			continue
		}
		if it.State == tracker.StateClosed {
			out.Out = append(out.Out, outIssue{Ref: it.Ref, Reason: outClosed})
			continue
		}
		if state, ok := own[it.Ref]; ok {
			out.Out = append(out.Out, outIssue{Ref: it.Ref, Reason: outTask, Task: state})
			continue
		}
		other := elsewhere[it.Ref]
		if other != "" && !refs {
			out.Out = append(out.Out, outIssue{Ref: it.Ref, Reason: outElsewhere, Campaign: other})
			continue
		}
		if it.BlockedBy == nil {
			out.NoDeps = append(out.NoDeps, it.Ref)
		}
		if other != "" || len(it.BlockedBy) > 0 {
			out.Waiting = append(out.Waiting, waitingIssue{Item: it, Blockers: slices.Clone(it.BlockedBy), HeldBy: other})
			continue
		}
		pos[it.Ref] = i
		out.Ready = append(out.Ready, readyIssue{Item: it,
			Unreviewed: slices.ContainsFunc(it.Labels, func(l string) bool { return strings.EqualFold(l, labelUnreviewed) })})
	}

	blocks := map[string]int{}
	for _, w := range out.Waiting {
		for _, b := range slices.Compact(slices.Sorted(slices.Values(w.Blockers))) {
			blocks[b]++
		}
	}
	for i := range out.Ready {
		out.Ready[i].Blocks = blocks[out.Ready[i].Item.Ref]
	}
	if refs {
		slices.SortStableFunc(out.Ready, func(a, b readyIssue) int { return named[a.Item.Ref] - named[b.Item.Ref] })
		return out
	}
	byParent := q.Parent != ""
	slices.SortStableFunc(out.Ready, func(a, b readyIssue) int {
		if a.Blocks != b.Blocks {
			return b.Blocks - a.Blocks
		}
		pa, pb := pos[a.Item.Ref], pos[b.Item.Ref]
		if byParent {
			return pa - pb
		}
		return pb - pa
	})
	return out
}
