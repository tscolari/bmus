package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/dbos-inc/dbos-transact-golang/dbos"

	"github.com/tscolari/bmus/internal/comms"
	"github.com/tscolari/bmus/internal/regs"
	"github.com/tscolari/bmus/internal/store"
)

// Campaign hails (#183, spec/campaigns-stage-3-plan-2026-11-16.md section
// 4): a campaign's task workflow raises campaign_triage for a review's
// medium findings, campaign_stalled when the task stalls and campaign_land
// before it pushes. Their questions are the bridge's own and carry ids,
// refs, counts and option words only. Issue titles, finding text, commit
// subjects and summaries go in the context, out of reach of the option
// rules that read the question and the answer.
//
// The task workflow (#184) builds a hail (campaignTriageHail,
// campaignStalledHail, campaignLandHail), raises it under its key
// (campaignTriageKey, campaignStallKey, campaignLandKey) and waits for the
// decision it acts on (raiseCampaignHail). It reads the stored decision
// back with parseCampaignTriage or parseCampaignChoice.
//
// A query campaign's workflow (#206) raises campaign_pick to fill its free
// slots (#204, spec/campaigns-stage-4-plan-2026-12-10.md section 5): it
// builds the hail (campaignPickHail), raises it under campaignPickKey and
// reads the chosen candidates back with readCampaignPick. Its question
// carries counts and option words only, and its answer names candidates
// by number, so neither carries a ref or a title.

// Campaign hail options.
const (
	campaignFile  = "file"
	campaignFix   = "fix"
	campaignDrop  = "drop"
	campaignLand  = "land"
	campaignRetry = "retry"
	campaignPick  = "pick"
	campaignNone  = "none"
)

var (
	// campaignTriageOptions are a campaign_triage hail's options. Option
	// 0, file, is the default_option a captain timeout would pick.
	campaignTriageOptions = []string{campaignFile, campaignFix, campaignDrop}
	// campaignLandOptions are a campaign_land hail's options, and a
	// campaign_stalled hail's when the task has a head.
	campaignLandOptions = []string{campaignLand, campaignRetry, campaignDrop}
	// campaignHeadlessOptions are a campaign_stalled hail's options when
	// the task has no head to land.
	campaignHeadlessOptions = []string{campaignRetry, campaignDrop}
	// campaignPickOptions are a campaign_pick hail's options. Option 0,
	// pick, is the default_option a captain timeout would pick: the first
	// free candidates in rank order.
	campaignPickOptions = []string{campaignPick, campaignNone}
)

// Caps on what a campaign hail's context carries, in bytes.
const (
	// maxCampaignBody caps each finding's body; it shrinks when the
	// findings outgrow maxConsultContext (fitCampaignFindings).
	maxCampaignBody = 2 << 10
	// maxCampaignTitle caps the issue's title.
	maxCampaignTitle = 200
	// maxCampaignTightTitle and maxCampaignTightPath cap each finding's
	// title and path when the findings outgrow the context with empty
	// bodies.
	maxCampaignTightTitle = 100
	maxCampaignTightPath  = 100
	// maxCampaignCommits is how many commits a land context lists, and
	// maxCampaignSubject caps each subject.
	maxCampaignCommits = 50
	maxCampaignSubject = 200
	// maxCampaignSummary caps the passing review's summary.
	maxCampaignSummary = 8 << 10
	// maxCampaignReason caps a stall's reason, and maxCampaignTightReason
	// in fitCampaignFindings' tight pass.
	maxCampaignReason      = 2 << 10
	maxCampaignTightReason = 512
	// maxCampaignNote caps the note a stalled or land decision may carry.
	maxCampaignNote = 2 << 10
	// maxPickCandidates is how many candidates a pick offers; the context's
	// omitted counts the rest.
	maxPickCandidates = 50
	// maxPickBody caps each candidate's body; it halves while the context
	// outgrows maxConsultContext (fitCampaignCandidates).
	maxPickBody = 1 << 10
	// maxPickLabel caps each label: GitHub allows 50 characters, up to
	// 200 bytes. In fitCampaignCandidates' tight pass each candidate keeps
	// maxPickTightLabels labels, each cut to maxPickTightLabel bytes.
	maxPickLabel       = 200
	maxPickTightLabels = 1
	maxPickTightLabel  = 50
)

// campaignTriageKey, campaignStallKey and campaignLandKey are the raise
// keys of a task's triage in round round, its nth stall and its nth land
// hail (store.Hail.RaiseKey): a re-run of a raise with the same key
// returns the first hail.
func campaignTriageKey(round int) string { return "r" + strconv.Itoa(round) }
func campaignStallKey(n int) string      { return "stall-" + strconv.Itoa(n) }
func campaignLandKey(n int) string       { return "land-" + strconv.Itoa(n) }

// campaignPickKey is the raise key of a campaign generation's nth pick.
func campaignPickKey(n int) string { return "pick-" + strconv.Itoa(n) }

// isCampaignHail reports whether h is a campaign hail a bridge workflow
// raised, whose decisions checkCampaignAnswer checks.
func isCampaignHail(h store.Hail) bool {
	if h.DeliverTo == "" {
		return false
	}
	switch h.Category {
	case regs.CategoryCampaignTriage, regs.CategoryCampaignStalled, regs.CategoryCampaignLand, regs.CategoryCampaignPick:
		return true
	}
	return false
}

// CampaignHailTask names the task a campaign hail is about: its campaign,
// its ref and the issue's title. The title is tracker text.
type CampaignHailTask struct {
	Campaign   string `json:"campaign"`
	Task       string `json:"task"`
	IssueTitle string `json:"issue_title"`
}

// CampaignFinding is a review's finding in a campaign hail's context,
// numbered from 1 (N). Title, Body and Path are the reviewer's text.
type CampaignFinding struct {
	N        int    `json:"n"`
	Severity string `json:"severity"`
	Title    string `json:"title"`
	Body     string `json:"body"`
	Path     string `json:"path,omitempty"`
	Line     int    `json:"line,omitempty"`
}

// CampaignTriageContext is a campaign_triage hail's context: the review
// order, its round and its medium findings, numbered from 1.
type CampaignTriageContext struct {
	CampaignHailTask
	Review   string            `json:"review"`
	Round    int               `json:"round"`
	Findings []CampaignFinding `json:"findings"`
}

// CampaignStalledContext is a campaign_stalled hail's context: the stall's
// code and reason, the round, the task's head (empty with none) and the
// order it stalled on (empty when it stalled on none), and the blocking
// findings of the last review.
type CampaignStalledContext struct {
	CampaignHailTask
	Code       string            `json:"code"`
	Reason     string            `json:"reason"`
	Round      int               `json:"round"`
	MaxRounds  int               `json:"max_rounds"`
	Head       string            `json:"head,omitempty"`
	HeadCommit string            `json:"head_commit,omitempty"`
	Order      string            `json:"order,omitempty"`
	Blocking   []CampaignFinding `json:"blocking"`
}

// CampaignCommit is a commit over a land's review base: its full id and
// subject, the subject cut to maxCampaignSubject.
type CampaignCommit struct {
	SHA     string `json:"sha"`
	Subject string `json:"subject"`
}

// CampaignLandContext is a campaign_land hail's context: where the head
// goes, the commits over the review base (at most maxCampaignCommits of
// CommitCount), the rounds the task took and the last review. Passed says
// that review passed; a land Command decided on a stall (#185) can come
// after a review that blocked or failed, or before any, with Review
// empty.
type CampaignLandContext struct {
	CampaignHailTask
	Repo          string           `json:"repo"`
	Branch        string           `json:"branch"`
	Head          string           `json:"head"`
	HeadCommit    string           `json:"head_commit"`
	ReviewBase    string           `json:"review_base"`
	Commits       []CampaignCommit `json:"commits"`
	CommitCount   int              `json:"commit_count"`
	Rounds        int              `json:"rounds"`
	Review        string           `json:"review"`
	ReviewSummary string           `json:"review_summary"`
	Passed        bool             `json:"passed"`
}

// commitIDRE is a full commit id.
var commitIDRE = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

// stallCodeRE is a stall's code: a word of the bridge's, such as
// no_verdict, which the question carries.
var stallCodeRE = regexp.MustCompile(`^[a-z][a-z_]*$`)

// shortCommit is commit's first 12 characters, as questions show it.
func shortCommit(commit string) string { return commit[:min(len(commit), 12)] }

// check is what every campaign hail needs of t.
func (t CampaignHailTask) check() error {
	if t.Campaign == "" || t.Task == "" {
		return errors.New("a campaign hail needs its campaign and task")
	}
	return nil
}

// clean is t with its title made one line and cut to maxCampaignTitle.
func (t CampaignHailTask) clean() CampaignHailTask {
	t.IssueTitle = clip(oneLine(t.IssueTitle), maxCampaignTitle)
	return t
}

// campaignTriageHail builds the campaign_triage hail for c's review, with
// mediums, the review's medium findings, numbered from 1 in the context
// (c.Findings is replaced). Raise it under campaignTriageKey(c.Round).
//
// The question: "Triage 2 medium findings from ORD-0009's review in round
// 1: answer file, fix or drop for all of them, or a JSON object {"fix":
// [..], "file": [..], "drop": [..]} of finding numbers; unnamed findings
// are filed." It leaves out the task's ref, which is free text a
// captain_only rule could match (acme/salesforce#12 fits the
// delete|destroy|force option rule) and send every triage to the
// captain; the context names it.
func campaignTriageHail(c CampaignTriageContext, mediums []comms.VerdictFinding) (store.Hail, error) {
	if err := c.check(); err != nil {
		return store.Hail{}, err
	}
	if c.Review == "" || c.Round < 1 {
		return store.Hail{}, errors.New("a campaign_triage hail needs its review and round")
	}
	if len(mediums) == 0 {
		return store.Hail{}, errors.New("a campaign_triage hail needs a finding to triage")
	}
	c.CampaignHailTask = c.clean()
	raw, err := fitCampaignFindings(mediums, func(fs []CampaignFinding, _ bool) ([]byte, error) {
		c.Findings = fs
		return encodeContext(c)
	})
	if err != nil {
		return store.Hail{}, err
	}
	all := "answer file, fix or drop for all of them"
	if len(mediums) == 1 {
		all = "answer file, fix or drop"
	}
	q := fmt.Sprintf(`Triage %d medium %s from %s's review in round %d: %s, or a JSON object `+
		`{"fix": [..], "file": [..], "drop": [..]} of finding numbers; unnamed findings are filed.`,
		len(mediums), plural(len(mediums), "finding"), oneLine(c.Review), c.Round, all)
	return store.Hail{Category: regs.CategoryCampaignTriage, Question: q, Options: campaignTriageOptions, Context: raw}, nil
}

// campaignStalledHail builds the campaign_stalled hail for c, with
// blocking, the last review's blocking findings, numbered from 1 in the
// context (c.Blocking is replaced). Its options are land, retry and drop,
// or retry and drop when c has no head. Raise it under
// campaignStallKey(n) for the task's nth stall.
//
// The question: "A task of campaign C-0001 stalled in round 2 of 3 on
// ORD-0011 (no_verdict): land ORD-0010 (3f2a9c1e0b7d) as it is, retry or
// drop? An option may be followed by a note: retry: <note>." It leaves
// out the task's ref, as the triage question does, so a ref can't send a
// stall Command may answer to the captain; the context names it.
func campaignStalledHail(c CampaignStalledContext, blocking []comms.VerdictFinding) (store.Hail, error) {
	if err := c.check(); err != nil {
		return store.Hail{}, err
	}
	if !stallCodeRE.MatchString(c.Code) {
		return store.Hail{}, fmt.Errorf("stall code %q is not a word of lower-case letters and _", c.Code)
	}
	if c.Round < 1 || c.MaxRounds < 1 {
		return store.Hail{}, errors.New("a campaign_stalled hail needs its round and max_rounds")
	}
	if (c.Head == "") != (c.HeadCommit == "") || c.HeadCommit != "" && !commitIDRE.MatchString(c.HeadCommit) {
		return store.Hail{}, fmt.Errorf("head %q at %q is not an order and its full commit id", c.Head, c.HeadCommit)
	}
	c.CampaignHailTask = c.clean()
	reason := clip(oneLine(c.Reason), maxCampaignReason)
	raw, err := fitCampaignFindings(blocking, func(fs []CampaignFinding, tight bool) ([]byte, error) {
		c.Blocking, c.Reason = fs, reason
		if tight {
			c.Reason = clip(reason, maxCampaignTightReason)
		}
		return encodeContext(c)
	})
	if err != nil {
		return store.Hail{}, err
	}
	on := ""
	if c.Order != "" {
		on = " on " + oneLine(c.Order)
	}
	opts, ask := campaignHeadlessOptions, "retry or drop?"
	if c.Head != "" {
		opts = campaignLandOptions
		ask = fmt.Sprintf("land %s (%s) as it is, retry or drop?", oneLine(c.Head), shortCommit(c.HeadCommit))
	}
	q := fmt.Sprintf("A task of campaign %s stalled in round %d of %d%s (%s): %s An option may be followed by a note: retry: <note>.",
		oneLine(c.Campaign), c.Round, c.MaxRounds, on, c.Code, ask)
	return store.Hail{Category: regs.CategoryCampaignStalled, Question: q, Options: opts, Context: raw}, nil
}

// campaignLandHail builds the campaign_land hail for c. Commits keeps its
// first maxCampaignCommits entries, each subject made one line and cut to
// maxCampaignSubject; CommitCount, when lower, becomes the commits given.
// Raise it under campaignLandKey(n) for the task's nth land hail.
//
// The question: "Land o/r#12 of campaign C-0001: push ORD-0011
// (3f2a9c1e0b7d) to campaign/C-0001/o-r-12 on repo app, 4 commits over
// 8b1d0e2c4a55, passed review in round 2?" Without Passed it ends "in
// round 2 with no passing review?". It names the ref and the
// branch, free text that could fit a captain_only rule, and that changes
// nothing: the category is fixed to the captain (regs.CaptainFixed).
func campaignLandHail(c CampaignLandContext) (store.Hail, error) {
	if err := c.check(); err != nil {
		return store.Hail{}, err
	}
	if c.Repo == "" || c.Branch == "" || c.Head == "" || c.Passed && c.Review == "" || c.Rounds < 1 {
		return store.Hail{}, errors.New("a campaign_land hail needs its repo, branch, head, rounds and, once passed, its review")
	}
	if !commitIDRE.MatchString(c.HeadCommit) || !commitIDRE.MatchString(c.ReviewBase) {
		return store.Hail{}, fmt.Errorf("head commit %q and review base %q must be full commit ids", c.HeadCommit, c.ReviewBase)
	}
	c.CampaignHailTask = c.clean()
	c.CommitCount = max(c.CommitCount, len(c.Commits))
	commits := make([]CampaignCommit, 0, min(len(c.Commits), maxCampaignCommits))
	for _, cm := range c.Commits[:min(len(c.Commits), maxCampaignCommits)] {
		commits = append(commits, CampaignCommit{SHA: cm.SHA, Subject: clip(oneLine(cm.Subject), maxCampaignSubject)})
	}
	c.Commits = commits
	c.ReviewSummary = clip(c.ReviewSummary, maxCampaignSummary)
	raw, err := encodeContext(c)
	if err != nil {
		return store.Hail{}, err
	}
	how := fmt.Sprintf("passed review in round %d", c.Rounds)
	if !c.Passed {
		how = fmt.Sprintf("in round %d with no passing review", c.Rounds)
	}
	q := fmt.Sprintf("Land %s of campaign %s: push %s (%s) to %s on repo %s, %d %s over %s, %s?",
		oneLine(c.Task), oneLine(c.Campaign), oneLine(c.Head), shortCommit(c.HeadCommit), oneLine(c.Branch), oneLine(c.Repo),
		c.CommitCount, plural(c.CommitCount, "commit"), shortCommit(c.ReviewBase), how)
	return store.Hail{Category: regs.CategoryCampaignLand, Question: q, Options: campaignLandOptions, Context: raw}, nil
}

// CampaignCandidate is a ready issue a campaign_pick offers, numbered
// from 1 (N) in rank order. Title, Labels and Body are tracker text.
// Blocks counts the waiting issues of the listing it blocks, and
// Unreviewed marks an issue labelled bmus:unreviewed.
type CampaignCandidate struct {
	N          int      `json:"n"`
	Ref        string   `json:"ref"`
	Title      string   `json:"title"`
	Labels     []string `json:"labels"`
	Blocks     int      `json:"blocks"`
	Unreviewed bool     `json:"unreviewed"`
	Body       string   `json:"body"`
}

// CampaignInFlight is a task of the campaign holding a slot, in a
// campaign_pick's context: its ref, issue title, state and round.
type CampaignInFlight struct {
	Ref   string `json:"ref"`
	Title string `json:"title"`
	State string `json:"state"`
	Round int    `json:"round"`
}

// CampaignPickContext is a campaign_pick hail's context: the campaign,
// its repo, its free slots, the candidates offered in rank order and how
// many ready issues were left out (Omitted), the tasks holding slots and
// how many issues wait on blockers.
type CampaignPickContext struct {
	Campaign   string              `json:"campaign"`
	Repo       string              `json:"repo"`
	Free       int                 `json:"free"`
	Candidates []CampaignCandidate `json:"candidates"`
	Omitted    int                 `json:"omitted"`
	InFlight   []CampaignInFlight  `json:"in_flight"`
	Waiting    int                 `json:"waiting"`
}

// campaignPickHail builds the campaign_pick hail for c, whose Candidates
// are every ready issue in rank order. The first maxPickCandidates are
// numbered from 1 and offered, and Omitted grows by the rest. Titles,
// labels and bodies are made one line and cut, and the context is fitted
// to maxConsultContext (fitCampaignCandidates), which can offer fewer
// still; the question counts the candidates offered in the end. Raise it under
// campaignPickKey(n) for the generation's nth pick.
//
// The question: "Pick up to 2 of 7 ready issues for campaign C-0001:
// answer pick to take the first 2 as listed, none to take nothing now,
// or a JSON list of issue numbers, such as [3, 1]." It carries counts and
// option words only: refs and titles are free text a captain_only rule
// could match, and the context names them.
func campaignPickHail(c CampaignPickContext) (store.Hail, error) {
	if c.Campaign == "" || c.Repo == "" {
		return store.Hail{}, errors.New("a campaign_pick hail needs its campaign and repo")
	}
	if c.Free < 1 {
		return store.Hail{}, fmt.Errorf("a campaign_pick hail needs a free slot (free %d)", c.Free)
	}
	if len(c.Candidates) == 0 {
		return store.Hail{}, errors.New("a campaign_pick hail needs a candidate")
	}
	if c.Omitted < 0 || c.Waiting < 0 {
		return store.Hail{}, fmt.Errorf("omitted %d and waiting %d must not be negative", c.Omitted, c.Waiting)
	}
	refs := map[string]bool{}
	for _, cd := range c.Candidates {
		if cd.Ref == "" || refs[cd.Ref] {
			return store.Hail{}, fmt.Errorf("candidate ref %q is empty or offered twice", cd.Ref)
		}
		refs[cd.Ref] = true
	}
	all, omitted := len(c.Candidates), c.Omitted
	offered := c.Candidates[:min(all, maxPickCandidates)]
	inFlight := make([]CampaignInFlight, 0, len(c.InFlight))
	for _, f := range c.InFlight {
		f.Title = clip(oneLine(f.Title), maxCampaignTitle)
		inFlight = append(inFlight, f)
	}
	raw, n, err := fitCampaignCandidates(offered, func(cs []CampaignCandidate, tight bool) ([]byte, error) {
		c.Candidates, c.InFlight, c.Omitted = cs, inFlight, omitted+all-len(cs)
		if tight {
			c.InFlight = make([]CampaignInFlight, 0, len(inFlight))
			for _, f := range inFlight {
				f.Title = clip(f.Title, maxCampaignTightTitle)
				c.InFlight = append(c.InFlight, f)
			}
		}
		return encodeContext(c)
	})
	if err != nil {
		return store.Hail{}, err
	}
	k := min(c.Free, n)
	first := "the first " + strconv.Itoa(k)
	if k == 1 {
		first = "the first"
	}
	q := fmt.Sprintf("Pick up to %d of %d ready %s for campaign %s: answer pick to take %s as listed, "+
		"none to take nothing now, or a JSON list of issue numbers, such as [3, 1].",
		k, n, plural(n, "issue"), oneLine(c.Campaign), first)
	return store.Hail{Category: regs.CategoryCampaignPick, Question: q, Options: campaignPickOptions, Context: raw}, nil
}

// fitCampaignCandidates numbers cs from 1 and encodes the context build
// makes of them, within maxConsultContext so Command reads all of it, as
// fitCampaignFindings does: each title is made one line and cut to
// maxCampaignTitle, each label to one line of maxPickLabel bytes, and
// each body to one line cut to maxPickBody, halving the cap while the
// context is too long. With empty bodies a tight pass (build's tight)
// cuts each title to maxCampaignTightTitle and keeps the first
// maxPickTightLabels labels, each cut to maxPickTightLabel, and build
// cuts its own titles. While the tight context is still too long, the
// last candidate is left out, down to one; build counts what it leaves
// out. It returns the context and how many candidates it offers; one
// candidate that still doesn't fit is encoded as it is.
func fitCampaignCandidates(cs []CampaignCandidate, build func(cs []CampaignCandidate, tight bool) ([]byte, error)) ([]byte, int, error) {
	tight := false
	for cut := maxPickBody; ; cut /= 2 {
		out := make([]CampaignCandidate, 0, len(cs))
		for i, cd := range cs {
			labels := make([]string, 0, len(cd.Labels))
			for _, l := range cd.Labels {
				labels = append(labels, clip(oneLine(l), maxPickLabel))
			}
			cd.N, cd.Labels = i+1, labels
			cd.Title, cd.Body = clip(oneLine(cd.Title), maxCampaignTitle), clip(oneLine(cd.Body), cut)
			if tight {
				cd.Title, cd.Labels = clip(cd.Title, maxCampaignTightTitle), cd.Labels[:min(len(cd.Labels), maxPickTightLabels)]
				for j, l := range cd.Labels {
					cd.Labels[j] = clip(l, maxPickTightLabel)
				}
			}
			out = append(out, cd)
		}
		raw, err := build(out, tight)
		if err != nil || len(raw) <= maxConsultContext {
			return raw, len(out), err
		}
		if cut == 0 && tight {
			for len(raw) > maxConsultContext && len(out) > 1 && err == nil {
				out = out[:len(out)-1]
				raw, err = build(out, true)
			}
			return raw, len(out), err
		}
		if cut == 0 {
			tight, cut = true, 1 // one more pass at cut 0
		}
	}
}

// plural is word, with an s unless n is 1.
func plural(n int, word string) string {
	if n == 1 {
		return word
	}
	return word + "s"
}

// encodeContext is v as JSON without HTML escaping, which would grow each
// <, > and & to 6 bytes.
func encodeContext(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n")), nil
}

// fitCampaignFindings numbers fs from 1 and encodes the context build
// makes of them, within maxConsultContext so Command reads all of it:
// each body is cut to maxCampaignBody, halving the cap while the context
// is too long, and with empty bodies a tight pass (build's tight) cuts
// each title to maxCampaignTightTitle and each path to
// maxCampaignTightPath, and build cuts its own free text (a stall's
// reason). At most 20 findings of a verdict then always fit; what still
// doesn't is encoded as it is.
func fitCampaignFindings(fs []comms.VerdictFinding, build func(fs []CampaignFinding, tight bool) ([]byte, error)) ([]byte, error) {
	tight := false
	for cut := maxCampaignBody; ; cut /= 2 {
		out := make([]CampaignFinding, 0, len(fs))
		for i, f := range fs {
			cf := CampaignFinding{N: i + 1, Severity: f.Severity, Title: f.Title, Body: clip(f.Body, cut), Path: f.Path, Line: f.Line}
			if tight {
				cf.Title, cf.Path = clip(cf.Title, maxCampaignTightTitle), clip(cf.Path, maxCampaignTightPath)
			}
			out = append(out, cf)
		}
		raw, err := build(out, tight)
		if err != nil || len(raw) <= maxConsultContext || cut == 0 && tight {
			return raw, err
		}
		if cut == 0 {
			tight, cut = true, 1 // one more pass at cut 0
		}
	}
}

// raiseCampaignHail raises campaign hail h under key (raiseBridgeHail,
// entry its log entry) and returns its row once the decision is final
// (awaitCampaignDecision). A re-run with the same key finds the first
// hail.
func raiseCampaignHail(ctx dbos.Context, key string, h store.Hail, entry store.LogEntry) (store.Hail, error) {
	id, err := raiseBridgeHail(ctx, key, h, entry)
	if err != nil {
		return store.Hail{}, err
	}
	return awaitCampaignDecision(ctx, id)
}

// campaignHailRead is the check-campaign-hail step's recorded result: the
// hail's row and whether its countermand window had passed when it was
// read under the store's write lock.
type campaignHailRead struct {
	Hail  store.Hail
	Final bool
}

// awaitCampaignDecision waits for campaign hail id to close
// (awaitBridgeHail). A decision the captain may still countermand
// (Command's, or a captain timeout's default_option) is waited out in
// full (awaitCountermandWindow, uncapped: a campaign isn't bound to a
// tour), and the row is read again under the store's write lock with the
// time taken inside it (check-campaign-hail, store.GetHailLocked), so a
// countermand that took the lock before the deadline commits first. A
// read whose time isn't past countermand_until waits and reads again.
// The caller then acts on the final decision, a countermand included.
// The captain's own decision returns at once.
func awaitCampaignDecision(ctx dbos.Context, id string) (store.Hail, error) {
	h, err := awaitBridgeHail(ctx, id)
	if err != nil || h.Status != store.HailDecided || h.CountermandUntil == nil {
		return h, err
	}
	for {
		if err := awaitCountermandWindow(ctx, id, "campaign-window", true); err != nil {
			return store.Hail{}, err
		}
		r, err := dbos.RunAsStep(ctx, func(c context.Context) (campaignHailRead, error) {
			h, now, err := daemonFrom(c).store.GetHailLocked(c, id)
			return campaignHailRead{Hail: h, Final: h.CountermandUntil == nil || now.After(*h.CountermandUntil)}, err
		}, append([]dbos.StepOption{dbos.WithStepName("check-campaign-hail")}, storeRetries...)...)
		if err != nil || r.Final {
			return r.Hail, err
		}
	}
}

// campaignTriage is a campaign_triage decision: the finding numbers to
// fix, to file and to drop, each ascending. Every finding is in exactly
// one list.
type campaignTriage struct {
	Fix  []int `json:"fix"`
	File []int `json:"file"`
	Drop []int `json:"drop"`
}

// lists are t's lists in campaignTriageOptions' order.
func (t campaignTriage) lists() [][]int { return [][]int{t.File, t.Fix, t.Drop} }

// option is t's option: the index in campaignTriageOptions of its
// largest list. A tie goes to the option listed first: file, then fix,
// then drop.
func (t campaignTriage) option() int {
	best := 0
	for i, l := range t.lists() {
		if len(l) > len(t.lists()[best]) {
			best = i
		}
	}
	return best
}

// normal is t's normal form: the option's word alone when every finding
// is under it, else the JSON object with all three lists, fix, file and
// drop, each ascending.
func (t campaignTriage) normal() string {
	opt := t.option()
	alone := true
	for i, l := range t.lists() {
		if i != opt && len(l) > 0 {
			alone = false
		}
	}
	if alone {
		return campaignTriageOptions[opt]
	}
	raw, _ := json.Marshal(t) // lists of ints always encode
	return string(raw)
}

// unfence is s trimmed, with a ``` fence around it (```json, say) taken
// off.
func unfence(s string) string {
	s = strings.TrimSpace(s)
	if rest, ok := strings.CutPrefix(s, "```"); ok {
		_, body, _ := strings.Cut(rest, "\n")
		s = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(body), "```"))
	}
	return s
}

// findingNumberRE is a finding number as JSON writes it: no sign,
// fraction, exponent or leading zero.
var findingNumberRE = regexp.MustCompile(`^[1-9][0-9]*$`)

// parseCampaignTriage reads a campaign_triage decision for n findings,
// numbered from 1. An option word alone (file, fix or drop, in any case)
// puts every finding under it. Otherwise the decision is one JSON object
// (a ``` fence around it is taken off) with only the keys fix, file and
// drop, spelled so, each at most once, whose values are lists of finding
// numbers, each number named at most once in all. Unnamed findings are
// filed. The normal form it returns parses back to the same decision.
func parseCampaignTriage(decision string, n int) (campaignTriage, error) {
	s := unfence(decision)
	all := make([]int, n)
	for i := range all {
		all[i] = i + 1
	}
	switch strings.ToLower(s) {
	case campaignFile:
		return campaignTriage{Fix: []int{}, File: all, Drop: []int{}}, nil
	case campaignFix:
		return campaignTriage{Fix: all, File: []int{}, Drop: []int{}}, nil
	case campaignDrop:
		return campaignTriage{Fix: []int{}, File: []int{}, Drop: all}, nil
	}
	if !strings.HasPrefix(s, "{") {
		return campaignTriage{}, errors.New("not file, fix, drop or a JSON object")
	}
	lists, err := decodeTriageLists(s)
	if err != nil {
		return campaignTriage{}, err
	}
	where := map[int]string{}
	t := campaignTriage{Fix: []int{}, File: []int{}, Drop: []int{}}
	for _, key := range []string{campaignFix, campaignFile, campaignDrop} {
		for _, raw := range lists[key] {
			k := string(bytes.TrimSpace(raw))
			num, err := strconv.Atoi(k)
			if !findingNumberRE.MatchString(k) || err != nil || num > n {
				return campaignTriage{}, fmt.Errorf("%s: %s is not a finding number from 1 to %d", key, k, n)
			}
			if w, dup := where[num]; dup {
				return campaignTriage{}, fmt.Errorf("%d named twice (%s and %s)", num, w, key)
			}
			where[num] = key
			switch key {
			case campaignFix:
				t.Fix = append(t.Fix, num)
			case campaignFile:
				t.File = append(t.File, num)
			default:
				t.Drop = append(t.Drop, num)
			}
		}
	}
	for _, num := range all {
		if _, named := where[num]; !named {
			t.File = append(t.File, num)
		}
	}
	slices.Sort(t.Fix)
	slices.Sort(t.File)
	slices.Sort(t.Drop)
	return t, nil
}

// decodeTriageLists decodes s, one JSON object of the keys fix, file and
// drop, each at most once, spelled so, and each a list, into each key's
// raw elements. Go's own decoding would match keys in any case and let a
// repeated key replace the first.
func decodeTriageLists(s string) (map[string][]json.RawMessage, error) {
	dec := json.NewDecoder(strings.NewReader(s))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, errors.New("not a JSON object")
	}
	lists := map[string][]json.RawMessage{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, _ := tok.(string)
		if !slices.Contains(campaignTriageOptions, key) {
			return nil, fmt.Errorf("%q is not fix, file or drop", key)
		}
		if _, dup := lists[key]; dup {
			return nil, fmt.Errorf("%s named twice", key)
		}
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, err
		}
		var elems []json.RawMessage
		if !bytes.HasPrefix(bytes.TrimSpace(raw), []byte("[")) || json.Unmarshal(raw, &elems) != nil {
			return nil, fmt.Errorf("%s is not a list of finding numbers", key)
		}
		lists[key] = append([]json.RawMessage{}, elems...)
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("more than one JSON value")
	}
	return lists, nil
}

// campaignChoice is a campaign_stalled or campaign_land decision: its
// option and the note that may follow it.
type campaignChoice struct {
	Option string
	Note   string
}

// normal is c's normal form: "retry", or "retry: <note>".
func (c campaignChoice) normal() string {
	if c.Note == "" {
		return c.Option
	}
	return c.Option + ": " + c.Note
}

// parseCampaignChoice reads a campaign_stalled or campaign_land decision
// against the hail's options: an option word, in any case, optionally
// followed by a colon and a note, "retry: the flaky test is real". The
// decision is one line: no control character, format character
// (unicode.Cf: bidi overrides, zero-width spaces), line or paragraph
// separator, in valid UTF-8. The note, trimmed, is at most
// maxCampaignNote bytes; an empty one is no note.
func parseCampaignChoice(decision string, options []string) (campaignChoice, error) {
	if !utf8.ValidString(decision) {
		return campaignChoice{}, errors.New("not valid UTF-8")
	}
	notLine := func(r rune) bool {
		return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029'
	}
	if i := strings.IndexFunc(decision, notLine); i >= 0 {
		r, _ := utf8.DecodeRuneInString(decision[i:])
		return campaignChoice{}, fmt.Errorf("a decision is one line, with no control or format character (%q at byte %d)", r, i)
	}
	word, note, _ := strings.Cut(strings.TrimSpace(decision), ":")
	word, note = strings.ToLower(strings.TrimSpace(word)), strings.TrimSpace(note)
	if !slices.Contains(options, word) {
		return campaignChoice{}, fmt.Errorf("%.40q is not %s", word, orList(options))
	}
	if len(note) > maxCampaignNote {
		return campaignChoice{}, fmt.Errorf("the note is %d bytes, over %d", len(note), maxCampaignNote)
	}
	return campaignChoice{Option: word, Note: note}, nil
}

// orList is words as "a, b or c".
func orList(words []string) string {
	if len(words) < 2 {
		return strings.Join(words, "")
	}
	return strings.Join(words[:len(words)-1], ", ") + " or " + words[len(words)-1]
}

// campaignPicked is a campaign_pick decision: the candidate numbers to
// start, in the answer's order. Empty takes nothing.
type campaignPicked []int

// option is p's option: pick (0), or none (1) when it takes nothing.
func (p campaignPicked) option() int {
	if len(p) == 0 {
		return 1
	}
	return 0
}

// normal is p's normal form: none, or the JSON list in the answer's
// order, [3,1]. A pick answered with the option word is stored as the
// list it resolved to, so a reader needs only the decision and the
// candidates.
func (p campaignPicked) normal() string {
	if len(p) == 0 {
		return campaignNone
	}
	raw, _ := json.Marshal([]int(p)) // a list of ints always encodes
	return string(raw)
}

// parseCampaignPick reads a campaign_pick decision for n candidates,
// numbered from 1, and free slots. pick alone, in any case, takes the
// first min(free, n) candidates; none takes nothing. Otherwise the
// decision is one JSON list (a ``` fence around it is taken off) of plain
// integers from 1 to n, each at most once and at most free of them, read
// token by token. An empty list takes nothing. The normal form it
// returns parses back to the same decision.
func parseCampaignPick(decision string, n, free int) (campaignPicked, error) {
	s := unfence(decision)
	switch strings.ToLower(s) {
	case campaignPick:
		p := make(campaignPicked, 0, min(free, n))
		for i := range min(free, n) {
			p = append(p, i+1)
		}
		return p, nil
	case campaignNone:
		return campaignPicked{}, nil
	}
	dec := json.NewDecoder(strings.NewReader(s))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('[') {
		return nil, errors.New("not pick, none or a JSON list")
	}
	p := campaignPicked{}
	for dec.More() {
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, err
		}
		k := string(bytes.TrimSpace(raw))
		num, err := strconv.Atoi(k)
		if !findingNumberRE.MatchString(k) || err != nil || num > n {
			return nil, fmt.Errorf("%s is not an issue number from 1 to %d", k, n)
		}
		if slices.Contains(p, num) {
			return nil, fmt.Errorf("%d named twice", num)
		}
		p = append(p, num)
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("more than one JSON value")
	}
	if len(p) > free {
		return nil, fmt.Errorf("%d issues named for %d free %s", len(p), free, plural(free, "slot"))
	}
	return p, nil
}

// readCampaignPick reads decided campaign_pick hail h: its context and
// the candidate numbers its decision starts, in the decision's order
// (parseCampaignPick over the context's candidates and free slots). A
// decision stored by policy, such as a captain timeout's default_option,
// is the option word itself, and pick reads as the first free candidates
// in rank order. A hail that closed undecided picks nothing. An error
// means the context or the decision does not parse.
func readCampaignPick(h store.Hail) (CampaignPickContext, []int, error) {
	var c CampaignPickContext
	if err := json.Unmarshal(h.Context, &c); err != nil {
		return CampaignPickContext{}, nil, fmt.Errorf("hail %s: campaign_pick context: %w", h.ID, err)
	}
	if h.Status != store.HailDecided {
		return c, nil, nil
	}
	p, err := parseCampaignPick(h.Decision, len(c.Candidates), c.Free)
	if err != nil {
		return c, nil, fmt.Errorf("hail %s: decision %.80q: %w", h.ID, h.Decision, err)
	}
	return c, p, nil
}

// checkCampaignAnswer checks a decision on campaign hail h against the
// hail's context and options (AnswerHail for the captain, CountermandHail,
// and decideCommand beside regs.CheckAnswer for Command): decision, or
// option's text when decision is empty. It returns the decision in normal
// form and its option.
//
//   - campaign_triage: parseCampaignTriage over the context's findings,
//     stored as campaignTriage.normal, the option of its largest list.
//   - campaign_stalled and campaign_land: parseCampaignChoice over the
//     hail's options, stored as campaignChoice.normal.
//   - campaign_pick: parseCampaignPick over the context's candidates and
//     free slots, stored as campaignPicked.normal: none with option 1, or
//     the list, pick resolved to its numbers, with option 0.
//
// An option given with a decision that doesn't match it, or a decision
// that doesn't parse, is a bad request saying what the hail takes.
func checkCampaignAnswer(h store.Hail, decision string, option *int) (string, *int, error) {
	if option != nil && (*option < 0 || *option >= len(h.Options)) {
		return "", nil, badRequest("hail %s: option %d out of range (%d options)", h.ID, *option, len(h.Options))
	}
	if decision == "" && option != nil {
		decision, option = h.Options[*option], nil
	}
	var (
		normal string
		opt    int
	)
	switch h.Category {
	case regs.CategoryCampaignTriage:
		var c CampaignTriageContext
		if err := json.Unmarshal(h.Context, &c); err != nil {
			return "", nil, fmt.Errorf("hail %s: campaign_triage context: %w", h.ID, err)
		}
		t, err := parseCampaignTriage(decision, len(c.Findings))
		if err != nil {
			return "", nil, badRequest(`hail %s: %s; answer file, fix or drop, or a JSON object {"fix": [..], "file": [..], "drop": [..]} `+
				"of finding numbers from 1 to %d, each named once", h.ID, err, len(c.Findings))
		}
		normal, opt = t.normal(), t.option()
	case regs.CategoryCampaignStalled, regs.CategoryCampaignLand:
		c, err := parseCampaignChoice(decision, h.Options)
		if err != nil {
			return "", nil, badRequest("hail %s: %s; answer %s, optionally followed by a one-line note (retry: <note>)",
				h.ID, err, orList(h.Options))
		}
		normal, opt = c.normal(), slices.Index(h.Options, c.Option)
	case regs.CategoryCampaignPick:
		var c CampaignPickContext
		if err := json.Unmarshal(h.Context, &c); err != nil {
			return "", nil, fmt.Errorf("hail %s: campaign_pick context: %w", h.ID, err)
		}
		p, err := parseCampaignPick(decision, len(c.Candidates), c.Free)
		if err != nil {
			return "", nil, badRequest("hail %s: %s; answer pick, none, or a JSON list of at most %d issue numbers from 1 to %d, "+
				"each named once", h.ID, err, min(c.Free, len(c.Candidates)), len(c.Candidates))
		}
		normal, opt = p.normal(), p.option()
	default:
		return "", nil, fmt.Errorf("hail %s: %s is not a campaign hail", h.ID, h.Category)
	}
	if option != nil && *option != opt {
		return "", nil, badRequest("hail %s: option %d (%s) does not match the decision %.80q", h.ID, *option,
			h.Options[*option], normal)
	}
	return normal, &opt, nil
}
