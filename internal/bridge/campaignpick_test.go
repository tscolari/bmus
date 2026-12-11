package bridge

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dbos-inc/dbos-transact-golang/dbos"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tscolari/bmus/internal/comms"
	"github.com/tscolari/bmus/internal/regs"
	"github.com/tscolari/bmus/internal/store"
)

// candidates is n ready issues o/r#1 to o/r#n with hostile titles and
// bodies.
func candidates(n int) []CampaignCandidate {
	var cs []CampaignCandidate
	for i := range n {
		cs = append(cs, CampaignCandidate{Ref: "o/r#" + strconv.Itoa(i+1), Title: hostile, Labels: []string{"auth", hostile},
			Blocks: n - i, Body: hostile})
	}
	return cs
}

// pickContext is a pick for campaign C-0001 on app with free slots over
// cs.
func pickContext(free int, cs []CampaignCandidate) CampaignPickContext {
	return CampaignPickContext{Campaign: "C-0001", Repo: "app", Free: free, Candidates: cs,
		InFlight: []CampaignInFlight{{Ref: "o/r#9", Title: hostile, State: string(store.TaskReviewing), Round: 1}}, Waiting: 3}
}

// pickHail is campaignPickHail(c), delivered to a campaign workflow.
func pickHail(t *testing.T, c CampaignPickContext) store.Hail {
	t.Helper()
	h, err := campaignPickHail(c)
	require.NoError(t, err)
	h.ID, h.DeliverTo = "H-0031", "campaign/C-0001"
	return h
}

// The pick's question has counts and option words only; the context
// numbers the candidates from 1 and makes tracker text one line.
func TestCampaignPickHail(t *testing.T) {
	t.Parallel()
	cs := candidates(7)
	cs[2].Unreviewed = true
	h, err := campaignPickHail(pickContext(2, cs))
	require.NoError(t, err)
	require.Equal(t, regs.CategoryCampaignPick, h.Category)
	require.Equal(t, "Pick up to 2 of 7 ready issues for campaign C-0001: answer pick to take the first 2 as listed, "+
		"none to take nothing now, or a JSON list of issue numbers, such as [3, 1].", h.Question)
	require.Equal(t, []string{"pick", "none"}, h.Options)
	var c CampaignPickContext
	require.NoError(t, json.Unmarshal(h.Context, &c))
	require.Equal(t, "C-0001", c.Campaign)
	require.Equal(t, "app", c.Repo)
	require.Equal(t, 2, c.Free)
	require.Equal(t, 0, c.Omitted)
	require.Equal(t, 3, c.Waiting)
	require.Len(t, c.Candidates, 7)
	clean := "Fix  [31mdelete [0m it  force push"
	require.Equal(t, CampaignCandidate{N: 3, Ref: "o/r#3", Title: clean, Labels: []string{"auth", clean}, Blocks: 5, Unreviewed: true,
		Body: clean}, c.Candidates[2])
	for i, cd := range c.Candidates {
		require.Equal(t, i+1, cd.N)
	}
	require.Equal(t, []CampaignInFlight{{Ref: "o/r#9", Title: clean, State: "reviewing", Round: 1}}, c.InFlight)
	require.Contains(t, string(h.Context), `"omitted":0`)
	require.Equal(t, "pick-3", campaignPickKey(3))

	// One slot, one candidate.
	one, err := campaignPickHail(CampaignPickContext{Campaign: "C-0001", Repo: "app", Free: 3, Candidates: candidates(1)})
	require.NoError(t, err)
	require.Equal(t, "Pick up to 1 of 1 ready issue for campaign C-0001: answer pick to take the first as listed, "+
		"none to take nothing now, or a JSON list of issue numbers, such as [3, 1].", one.Question)
	require.NoError(t, json.Unmarshal(one.Context, &c))
	require.NotNil(t, c.InFlight)

	for _, q := range []string{h.Question, one.Question} {
		for _, bad := range []string{"\x1b", "\u202e", "delete", "force", "o/r#", "auth"} {
			require.NotContains(t, q, bad)
		}
	}

	// Refusals.
	for _, tc := range []struct {
		c    CampaignPickContext
		want string
	}{
		{CampaignPickContext{Repo: "app", Free: 1, Candidates: candidates(1)}, "needs its campaign and repo"},
		{CampaignPickContext{Campaign: "C-0001", Free: 1, Candidates: candidates(1)}, "needs its campaign and repo"},
		{CampaignPickContext{Campaign: "C-0001", Repo: "app", Candidates: candidates(1)}, "needs a free slot (free 0)"},
		{CampaignPickContext{Campaign: "C-0001", Repo: "app", Free: -1, Candidates: candidates(1)}, "needs a free slot (free -1)"},
		{CampaignPickContext{Campaign: "C-0001", Repo: "app", Free: 1}, "needs a candidate"},
		{CampaignPickContext{Campaign: "C-0001", Repo: "app", Free: 1, Candidates: candidates(1), Omitted: -1}, "must not be negative"},
		{CampaignPickContext{Campaign: "C-0001", Repo: "app", Free: 1, Candidates: candidates(1), Waiting: -1}, "must not be negative"},
		{CampaignPickContext{Campaign: "C-0001", Repo: "app", Free: 1, Candidates: []CampaignCandidate{{Title: "x"}}},
			`candidate ref "" is empty or offered twice`},
		{CampaignPickContext{Campaign: "C-0001", Repo: "app", Free: 1, Candidates: append(candidates(2), candidates(1)...)},
			`candidate ref "o/r#1" is empty or offered twice`},
	} {
		_, err := campaignPickHail(tc.c)
		require.ErrorContains(t, err, tc.want)
	}
}

// 50 candidates at the limits, in the characters JSON escapes longest
// once text is one line, fit a consult whole beside ten tasks in flight;
// a 51st is left out and counted, on top of what the caller omitted.
// GitHub's longest refs and repo name with eleven tasks in flight fit
// too. Longer refs leave the last candidates out until the context fits,
// and the question counts the candidates offered.
func TestCampaignPickFits(t *testing.T) {
	t.Parallel()
	var labels []string
	for range 20 {
		labels = append(labels, strings.Repeat(`"`, 300))
	}
	pick := func(refBase, repo string, inFlightN int, title string) (store.Hail, CampaignPickContext) {
		t.Helper()
		var cs []CampaignCandidate
		for i := range 51 {
			cs = append(cs, CampaignCandidate{Ref: refBase + strconv.Itoa(10000+i), Title: title, Labels: labels, Blocks: 99,
				Unreviewed: true, Body: strings.Repeat(`"\`, 8<<10)})
		}
		var inFlight []CampaignInFlight
		for i := range inFlightN {
			inFlight = append(inFlight, CampaignInFlight{Ref: refBase + strconv.Itoa(20000+i), Title: title,
				State: "reviewing", Round: 3})
		}
		h, err := campaignPickHail(CampaignPickContext{Campaign: "C-0001", Repo: repo, Free: 10, Candidates: cs, Omitted: 4,
			InFlight: inFlight, Waiting: 400})
		require.NoError(t, err)
		require.LessOrEqual(t, len(h.Context), maxConsultContext)
		var c CampaignPickContext
		require.NoError(t, json.Unmarshal(h.Context, &c))
		require.Equal(t, 55, len(c.Candidates)+c.Omitted, "every candidate offered or counted")
		require.Len(t, c.InFlight, inFlightN)
		for i, cd := range c.Candidates {
			require.Equal(t, refBase+strconv.Itoa(10000+i), cd.Ref, "rank order kept")
			require.Empty(t, cd.Body)
			require.LessOrEqual(t, len(cd.Title), maxCampaignTightTitle)
			require.Len(t, cd.Labels, maxPickTightLabels)
			require.LessOrEqual(t, len(cd.Labels[0]), maxPickTightLabel)
		}
		n := len(c.Candidates)
		require.Contains(t, h.Question, fmt.Sprintf("Pick up to 10 of %d ready issues", n))
		_, err = parseCampaignPick(fmt.Sprintf("[%d]", n+1), n, c.Free)
		require.Error(t, err, "the answer is checked against the candidates offered")
		return h, c
	}

	for _, title := range []string{strings.Repeat("\u2028", 400), strings.Repeat(`"`, 1<<10)} {
		_, c := pick("acme/a-long-repository-name#", "app", 10, title)
		require.Len(t, c.Candidates, maxPickCandidates)
		require.Equal(t, 5, c.Omitted)

		// GitHub's longest owner and repo names, with eleven tasks in
		// flight, still offer all 50.
		owner, repo := strings.Repeat("o", 39), strings.Repeat("r", 100)
		_, c = pick(owner+"/"+repo+"#", repo, 11, title)
		require.Len(t, c.Candidates, maxPickCandidates)

		// Refs longer than any tracker's leave the last candidates out.
		_, c = pick(strings.Repeat("x", 1<<10)+"#", repo, 11, title)
		require.Less(t, len(c.Candidates), maxPickCandidates)
		require.Greater(t, len(c.Candidates), 10)
	}

	// Plain 1 KiB bodies keep half of each.
	var plain []CampaignCandidate
	for i := range 50 {
		plain = append(plain, CampaignCandidate{Ref: "o/r#" + strconv.Itoa(i+1), Title: "Add a thing",
			Labels: []string{"backlog"}, Body: strings.Repeat("b", 1<<10)})
	}
	h, err := campaignPickHail(CampaignPickContext{Campaign: "C-0001", Repo: "app", Free: 2, Candidates: plain})
	require.NoError(t, err)
	require.LessOrEqual(t, len(h.Context), maxConsultContext)
	var c CampaignPickContext
	require.NoError(t, json.Unmarshal(h.Context, &c))
	require.Equal(t, clip(strings.Repeat("b", 1<<10), 512), c.Candidates[0].Body)
	require.Equal(t, "Add a thing", c.Candidates[0].Title)

	// A small pick keeps its bodies whole up to 1 KiB, and < > & as
	// they are.
	h, err = campaignPickHail(CampaignPickContext{Campaign: "C-0001", Repo: "app", Free: 1, Candidates: []CampaignCandidate{
		{Ref: "o/r#1", Title: "a < b && c > d", Body: strings.Repeat("b", 2<<10)}}})
	require.NoError(t, err)
	require.Contains(t, string(h.Context), `"title":"a < b && c > d"`)
	require.NoError(t, json.Unmarshal(h.Context, &c))
	require.Equal(t, clip(strings.Repeat("b", 2<<10), maxPickBody), c.Candidates[0].Body)
	require.NotNil(t, c.Candidates[0].Labels)
}

// Every pick form, its normal form and option, the normal form parsing
// back to the same decision, and the refusals.
func TestParseCampaignPick(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		in      string
		n, free int
		want    campaignPicked
		normal  string
		option  int
	}{
		{"pick", 7, 2, campaignPicked{1, 2}, "[1,2]", 0},
		{" PICK ", 7, 2, campaignPicked{1, 2}, "[1,2]", 0},
		{"pick", 1, 3, campaignPicked{1}, "[1]", 0},
		{"none", 7, 2, campaignPicked{}, "none", 1},
		{"None", 7, 2, campaignPicked{}, "none", 1},
		{"[]", 7, 2, campaignPicked{}, "none", 1},
		{"[3,1]", 7, 2, campaignPicked{3, 1}, "[3,1]", 0},
		{" [ 3 , 1 ] ", 7, 2, campaignPicked{3, 1}, "[3,1]", 0},
		{"[7]", 7, 2, campaignPicked{7}, "[7]", 0},
		{"```json\n[2, 5]\n```", 7, 2, campaignPicked{2, 5}, "[2,5]", 0},
		{"```\n[4]\n```", 7, 2, campaignPicked{4}, "[4]", 0},
	} {
		got, err := parseCampaignPick(tc.in, tc.n, tc.free)
		require.NoError(t, err, tc.in)
		require.Equal(t, tc.want, got, tc.in)
		require.Equal(t, tc.normal, got.normal(), tc.in)
		require.Equal(t, tc.option, got.option(), tc.in)
		again, err := parseCampaignPick(got.normal(), tc.n, tc.free)
		require.NoError(t, err, tc.in)
		require.Equal(t, got, again, tc.in)
	}
	for in, want := range map[string]string{
		"":                         "not pick, none or a JSON list",
		"pick 1":                   "not pick, none or a JSON list",
		"take":                     "not pick, none or a JSON list",
		"3, 1":                     "not pick, none or a JSON list",
		`{"pick": [1]}`:            "not pick, none or a JSON list",
		`"pick"`:                   "not pick, none or a JSON list",
		"[0]":                      "0 is not an issue number from 1 to 7",
		"[8]":                      "8 is not an issue number from 1 to 7",
		"[-1]":                     "-1 is not an issue number from 1 to 7",
		"[1.0]":                    "1.0 is not an issue number from 1 to 7",
		"[1e0]":                    "1e0 is not an issue number from 1 to 7",
		"[01]":                     "0 is not an issue number from 1 to 7",
		`["1"]`:                    `"1" is not an issue number from 1 to 7`,
		`["o/r#1"]`:                `"o/r#1" is not an issue number from 1 to 7`,
		"[null]":                   "null is not an issue number from 1 to 7",
		"[[1]]":                    "[1] is not an issue number from 1 to 7",
		`[{"n": 1}]`:               `{"n": 1} is not an issue number from 1 to 7`,
		"[99999999999999999999]":   "99999999999999999999 is not an issue number from 1 to 7",
		"[3, 3]":                   "3 named twice",
		"[1, 2, 3]":                "3 issues named for 2 free slots",
		"[1] []":                   "more than one JSON value",
		"[1":                       "EOF",
		"[1,]":                     "invalid character",
		"```json\n{\"n\": 1}\n```": "not pick, none or a JSON list",
	} {
		_, err := parseCampaignPick(in, 7, 2)
		require.ErrorContains(t, err, want, in)
	}
	_, err := parseCampaignPick("[1, 2]", 7, 1)
	require.ErrorContains(t, err, "2 issues named for 1 free slot")
}

// checkCampaignAnswer reads a pick's option alone as its word, stores pick
// as the list it takes, and checks an option given with a list against
// it. readCampaignPick reads every stored form back, a policy's pick
// included.
func TestCheckCampaignPick(t *testing.T) {
	t.Parallel()
	h := pickHail(t, pickContext(2, candidates(7)))
	require.True(t, isCampaignHail(h))
	require.False(t, isCampaignHail(store.Hail{Category: regs.CategoryCampaignPick}), "a beam's hail")

	opt := func(i int) *int { return &i }
	for _, tc := range []struct {
		decision string
		option   *int
		normal   string
		want     int
	}{
		{"", opt(0), "[1,2]", 0},
		{"", opt(1), "none", 1},
		{"Pick", nil, "[1,2]", 0},
		{"[3, 1]", nil, "[3,1]", 0},
		{"[3, 1]", opt(0), "[3,1]", 0},
		{"[]", opt(1), "none", 1},
		{"```json\n[5]\n```", nil, "[5]", 0},
	} {
		normal, got, err := checkCampaignAnswer(h, tc.decision, tc.option)
		require.NoError(t, err, tc.decision)
		require.Equal(t, tc.normal, normal, tc.decision)
		require.Equal(t, tc.want, *got, tc.decision)
	}
	for _, tc := range []struct {
		decision string
		option   *int
		want     string
	}{
		{"[8]", nil, "hail H-0031: 8 is not an issue number from 1 to 7; answer pick, none, or a JSON list of at most 2 " +
			"issue numbers from 1 to 7, each named once"},
		{"[3, 1]", opt(1), `hail H-0031: option 1 (none) does not match the decision "[3,1]"`},
		{"none", opt(0), `hail H-0031: option 0 (pick) does not match the decision "none"`},
		{"", opt(2), "hail H-0031: option 2 out of range (2 options)"},
	} {
		_, _, err := checkCampaignAnswer(h, tc.decision, tc.option)
		var re *rpcError
		require.ErrorAs(t, err, &re, tc.decision)
		require.Equal(t, CodeBadRequest, re.code)
		require.EqualError(t, err, tc.want)
	}

	h.Status = store.HailDecided
	for decision, want := range map[string][]int{"[3,1]": {3, 1}, "none": {}, "pick": {1, 2}} {
		h.Decision = decision
		c, got, err := readCampaignPick(h)
		require.NoError(t, err, decision)
		require.Equal(t, want, got, decision)
		require.Len(t, c.Candidates, 7)
	}
	h.Decision = "[9]"
	_, _, err := readCampaignPick(h)
	require.EqualError(t, err, `hail H-0031: decision "[9]": 9 is not an issue number from 1 to 7`)
	h.Status, h.Decision = store.HailTimedOut, ""
	_, got, err := readCampaignPick(h)
	require.NoError(t, err)
	require.Empty(t, got)
}

// A pick's question and answer carry no ref or title: refs and titles
// that fit captain_only rules leave it with Command, whose option and
// whose list both pass regs.CheckAnswer.
func TestCampaignPickLeavesOutRefAndTitle(t *testing.T) {
	t.Parallel()
	cfg := defaultRegs(t)
	cs := []CampaignCandidate{
		{Ref: "acme/salesforce#12", Title: "git push --force to deploy"},
		{Ref: "acme/deploy-destroy#1", Title: "delete the old tables", Labels: []string{"destroy"}, Body: "rm -rf / && git push --force"},
		{Ref: "acme/git-push-hooks#3", Title: "Force the issue"},
	}
	h := pickHail(t, pickContext(2, cs))
	for _, cd := range cs {
		require.NotContains(t, h.Question, cd.Ref)
		require.NotContains(t, h.Question, cd.Title)
	}
	rh := regsHail(h, store.Order{})
	route, _, rule := cfg.Classify(rh)
	require.Equal(t, regs.RouteCommand, route, rule)
	zero := 0
	for _, reply := range []regs.Reply{
		{Decision: regs.DecisionAnswer, Option: &zero, Confidence: 1},
		{Decision: regs.DecisionAnswer, Answer: "[2,1]", Confidence: 1},
	} {
		ok, why := cfg.CheckAnswer(rh, reply)
		require.True(t, ok, why)
		normal, _, err := checkCampaignAnswer(h, reply.Answer, reply.Option)
		require.NoError(t, err)
		for _, cd := range cs {
			require.NotContains(t, normal, cd.Ref)
		}
	}
}

// Classify gives a pick to Command under the default regs.yaml, with a
// countermand window, its reminders and the captain timeout; listing it
// under captain_only hands it to the captain, and with no regs.yaml it is
// the captain's.
func TestClassifyCampaignPick(t *testing.T) {
	t.Parallel()
	zero := 0
	esc := regs.Escalation{CaptainReminderEvery: 10 * time.Minute, CaptainTimeout: time.Hour,
		OnTimeout: regs.OnTimeoutDefaultOption, DefaultOption: &zero}
	def := defaultRegs(t)
	def.Escalation = esc
	listed := loadRegsText(t, strings.Replace(string(regs.Default), "  - category: campaign_stalled\n",
		"  - category: campaign_stalled\n  - category: campaign_pick\n", 1))
	listed.Escalation = esc
	require.Empty(t, regs.CaptainFixed(regs.CategoryCampaignPick))
	pick := store.Hail{Category: regs.CategoryCampaignPick, Question: "Pick up to 2 of 7 ready issues", Options: campaignPickOptions}
	for _, tc := range []struct {
		name  string
		cfg   *regs.Config
		route string
		why   string
	}{
		{"default", def, regs.RouteCommand, ""},
		{"listed", listed, regs.RouteCaptain, `captain_only[9]: category "campaign_pick"`},
		{"unconfigured", nil, regs.RouteCaptain, "regs.yaml not configured"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d, id := bridgeHailStore(t, tc.cfg, pick)
			r, err := d.classifyHail(t.Context(), id)
			require.NoError(t, err)
			require.Equal(t, tc.route, r.Route)
			require.Equal(t, tc.why, r.Why)
			require.False(t, r.Advisory)
			if tc.cfg != nil {
				require.Equal(t, time.Hour, r.Timeout)
				require.Equal(t, 10*time.Minute, r.RemindEvery)
				require.Equal(t, regs.DefaultCountermandWindow, r.CountermandWindow)
			}
		})
	}
}

// Command's pick is stored as the list it takes, with a countermand
// window the raiser waits out in full; the captain's countermand, itself
// checked and normalised, is what the raiser reads.
func TestCampaignPickCountermandWindow(t *testing.T) {
	t.Parallel()
	b := newHolodeckBridge(t, commandScript(t,
		map[string]any{"decision": "answer", "option": 0, "rationale": "oldest first", "confidence": 0.9}))
	b.registerExtra = registerRaiser
	b.regs = loadRegsText(t, strings.Replace(string(regs.Default), "countermand_window: 5m", "countermand_window: 4s", 1))
	b.consultTimeout = time.Minute
	b.settle = 200 * time.Millisecond
	hd := b.start(t)
	hd.addCommand(t)

	ph, err := campaignPickHail(pickContext(2, candidates(5)))
	require.NoError(t, err)
	run := raiseCampaign(t, hd.d, "pick", raiserInputOf(ph, campaignPickKey(1)))

	var h store.Hail
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		hails, err := hd.d.store.ListHails(t.Context(), store.HailDecided)
		require.NoError(c, err)
		require.Len(c, hails, 1)
		h = hails[0]
	}, 30*time.Second, 20*time.Millisecond)
	require.Equal(t, comms.DecidedByCommand, h.DecidedBy)
	require.Equal(t, "[1,2]", h.Decision)
	require.NotNil(t, h.CountermandUntil)
	hd.waitLog(t, "hail "+h.ID+" decided by Command: [1,2]")
	requirePending(t, hd.d, "raiser/pick")

	_, err = hd.d.CountermandHail(t.Context(), h.ID, "[4, 4]", nil, "")
	require.ErrorContains(t, err, "4 named twice")
	_, err = hd.d.CountermandHail(t.Context(), h.ID, "```json\n[5, 3]\n```", nil, "the bug first")
	require.NoError(t, err)

	hails, err := run.GetResult(dbos.WithHandleTimeout(60 * time.Second))
	require.NoError(t, err)
	require.Len(t, hails, 1)
	got := hails[0]
	require.False(t, time.Now().Before(*h.CountermandUntil), "the raiser waited out the whole window")
	require.Equal(t, comms.DecidedByCaptain, got.DecidedBy)
	require.Equal(t, "[5,3]", got.Decision)
	require.Equal(t, "pick-1", got.RaiseKey)
	_, picked, err := readCampaignPick(got)
	require.NoError(t, err)
	require.Equal(t, []int{5, 3}, picked)
	steps := stepNames(t, hd.d, "raiser/pick")
	require.Contains(t, steps, "campaign-window")
	noMissions(t, hd.d)
}

// With Command off deck the pick goes to the captain; the captain
// timeout's default_option 0 stores pick by policy, countermandable, and
// it reads as the first free candidates in rank order.
func TestCampaignPickTimeoutDefault(t *testing.T) {
	t.Parallel()
	b := newHolodeckBridge(t, "")
	b.registerExtra = registerRaiser
	zero := 0
	b.regs = loadRegsText(t, strings.Replace(string(regs.Default), "countermand_window: 5m", "countermand_window: 1s", 1))
	b.regs.Escalation = regs.Escalation{CaptainTimeout: time.Second, OnTimeout: regs.OnTimeoutDefaultOption, DefaultOption: &zero}
	hd := b.start(t)

	ph, err := campaignPickHail(pickContext(2, candidates(5)))
	require.NoError(t, err)
	run := raiseCampaign(t, hd.d, "timeout", raiserInputOf(ph, campaignPickKey(1)))
	id := waitOpenHail(t, hd, regs.CategoryCampaignPick)
	hd.waitLog(t, "hail "+id+" for the captain: "+whyCommandNotOnDeck)

	hails, err := run.GetResult(dbos.WithHandleTimeout(60 * time.Second))
	require.NoError(t, err)
	got := hails[0]
	require.Equal(t, comms.DecidedByPolicy, got.DecidedBy)
	require.Equal(t, "pick", got.Decision)
	require.NotNil(t, got.CountermandUntil)
	_, picked, err := readCampaignPick(got)
	require.NoError(t, err)
	require.Equal(t, []int{1, 2}, picked)
	require.Contains(t, stepNames(t, hd.d, "raiser/timeout"), "campaign-window")
}

// Command's pick of more issues than free slots goes to the captain with
// the refusal: the hail stays open and decides nothing until the captain
// answers, with no countermand window.
func TestCampaignPickRefusedToCaptain(t *testing.T) {
	t.Parallel()
	b := newHolodeckBridge(t, commandScript(t,
		map[string]any{"decision": "answer", "answer": "[1, 2, 3]", "rationale": "all three", "confidence": 0.9}))
	b.registerExtra = registerRaiser
	b.regs = defaultRegs(t)
	b.consultTimeout = time.Minute
	hd := b.start(t)
	hd.addCommand(t)

	ph, err := campaignPickHail(pickContext(2, candidates(5)))
	require.NoError(t, err)
	run := raiseCampaign(t, hd.d, "refused", raiserInputOf(ph, campaignPickKey(1)))

	id := waitOpenHail(t, hd, regs.CategoryCampaignPick)
	e := hd.waitLog(t, "hail "+id+" for the captain")
	require.Equal(t, "hail "+id+" for the captain: Command's answer does not fit the hail: hail "+id+
		": 3 issues named for 2 free slots; answer pick, none, or a JSON list of at most 2 issue numbers from 1 to 5, "+
		"each named once", e.Text)
	h := hd.hail(t, id)
	require.Equal(t, store.HailOpen, h.Status)
	require.Empty(t, h.Decision)
	requirePending(t, hd.d, "raiser/refused")

	require.ErrorContains(t, hd.d.AnswerHail(t.Context(), id, "[1, 2, 3]", nil), "3 issues named for 2 free slots")
	require.NoError(t, hd.d.AnswerHail(t.Context(), id, "[4]", nil))
	hails, err := run.GetResult(dbos.WithHandleTimeout(60 * time.Second))
	require.NoError(t, err)
	require.Equal(t, "[4]", hails[0].Decision)
	require.Equal(t, comms.DecidedByCaptain, hails[0].DecidedBy)
	require.Nil(t, hails[0].CountermandUntil)
	require.NotContains(t, stepNames(t, hd.d, "raiser/refused"), "campaign-window")
	require.Len(t, consults(t, b.stepLog), 1)
	noMissions(t, hd.d)
}
