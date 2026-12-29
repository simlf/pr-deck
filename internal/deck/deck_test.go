package deck

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/simlf/pr-deck/internal/config"
	"github.com/simlf/pr-deck/internal/model"
	"github.com/simlf/pr-deck/internal/sources/jira"
	"github.com/simlf/pr-deck/internal/state"
	"github.com/simlf/pr-deck/internal/window"
)

// ---- fakes ----

type fakeGH struct {
	prs    map[string]model.PR
	merged []string
	reruns []string

	plans     map[string][]model.Plan
	planReads int
	// onSearch runs inside Refresh, after it read the cached snapshot.
	onSearch  func()
	searchErr error
	mu        sync.Mutex
}

func (f *fakeGH) SearchOpen(context.Context) ([]model.PR, error) {
	if f.onSearch != nil {
		f.onSearch()
	}
	if f.searchErr != nil {
		return nil, f.searchErr
	}
	var out []model.PR
	for _, p := range f.prs {
		if p.State == "OPEN" {
			out = append(out, p)
		}
	}
	return out, nil
}

func (f *fakeGH) Get(_ context.Context, repo string, n int) (model.PR, error) {
	p, ok := f.prs[model.Key(repo, n)]
	if !ok {
		return p, fmt.Errorf("not found")
	}
	return p, nil
}

func (f *fakeGH) Merge(_ context.Context, p model.PR, _ string) error {
	x := f.prs[p.Key()]
	x.State = "MERGED"
	f.prs[p.Key()] = x
	f.merged = append(f.merged, p.Key())
	return nil
}

func (f *fakeGH) RerunFailed(_ context.Context, p model.PR) (int, error) {
	f.reruns = append(f.reruns, p.Key())
	return 1, nil
}

func (f *fakeGH) Plans(_ context.Context, p model.PR) ([]model.Plan, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.planReads++
	return f.plans[p.Key()], nil
}

type fakeJira map[string]jira.Ticket

func (f fakeJira) Get(_ context.Context, k string) (jira.Ticket, error) {
	t, ok := f[k]
	if !ok {
		return t, fmt.Errorf("no %s", k)
	}
	return t, nil
}
func (f fakeJira) BrowseURL(k string) string { return "https://jira.example/browse/" + k }

type fakeSlack map[string]time.Time

func (f fakeSlack) Post(context.Context, string, string) error { return nil }

func (f fakeSlack) FirstPost(_ context.Context, _, url string) (*time.Time, error) {
	if t, ok := f[url]; ok {
		return &t, nil
	}
	return nil, nil
}

// ---- fixture: the eng/prod pair from the design review ----

var (
	tue0922 = time.Date(2026, 10, 20, 9, 22, 0, 0, time.Local)
	fri1000 = time.Date(2026, 10, 23, 10, 0, 0, 0, time.Local)
	mon0800 = time.Date(2026, 10, 26, 8, 0, 0, 0, time.Local)
)

func scenario() *fakeGH {
	day := time.Date(2026, 10, 19, 15, 0, 0, 0, time.Local)
	mk := func(repo string, n int, branch, body string, mut func(*model.PR)) model.PR {
		p := model.PR{Repo: "acme/" + repo, Number: n, Branch: branch, Body: body, State: "OPEN", CI: model.CIPass,
			Mergeable: "MERGEABLE", ReviewDecision: model.ReviewApproved, Reviewer: "@dana",
			URL: fmt.Sprintf("https://github.example/acme/%s/pull/%d", repo, n), LastCommitAt: day, Title: branch}
		if mut != nil {
			mut(&p)
		}
		return p
	}
	prs := []model.PR{
		mk("infra-config", 318, "abc-412-body-size-eng", "Purpose: Bigger uploads on eng first.", nil),
		mk("infra-config", 319, "abc-412-body-size-prod", "Purpose: Same limit for prod.\nMerge-after: #318", func(p *model.PR) {
			p.Labels = []string{"prod-change"}
		}),
		mk("runbooks", 88, "abc-415-runbook", "", func(p *model.PR) { p.ReviewDecision = model.ReviewRequired; p.Reviewer = "" }),
		mk("terraform-modules", 203, "bump-aws-provider", "Purpose: AWS provider bump.", func(p *model.PR) {
			p.ReviewDecision = model.ReviewRequired
		}),
	}
	f := &fakeGH{prs: map[string]model.PR{}}
	for _, p := range prs {
		f.prs[p.Key()] = p
	}
	return f
}

func testCfg(t *testing.T) config.Config {
	c := config.Default()
	c.Deck.StateDir = t.TempDir()
	c.Deck.CacheDir = t.TempDir()
	c.Why.TranscriptsDir = filepath.Join(t.TempDir(), "none")
	c.GitHub.WebHost = "github.example"
	c.Review.Channel = "#team-reviews"
	c.ProductionLabel = "prod-change"
	c.MergeWindows.AppliesTo = []string{"env:prod"}
	c.MergeWindows.Days = []string{"mon", "tue", "wed"}
	c.MergeWindows.Slots = []string{"08:00-10:00", "12:00-14:00"}
	c.MergeWindows.Holidays = []string{"2026-11-11"}
	return c
}

func newDeck(t *testing.T, gh *fakeGH, now time.Time) *Deck {
	cfg := testCfg(t)
	return &Deck{
		Cfg: cfg, GH: gh, Store: state.Store{Dir: cfg.Deck.StateDir}, Now: func() time.Time { return now },
		Jira: fakeJira{
			"ABC-412": {Key: "ABC-412", Summary: "Allow bigger uploads (ingress 25 MB)", Status: "In Progress"},
			"ABC-415": {Key: "ABC-415", Summary: "Renew redis TLS certs before 1 Nov", Status: "In Progress"},
		},
		Slack: fakeSlack{"https://github.example/acme/runbooks/pull/88": now.Add(-6 * 24 * time.Hour)},
	}
}

func view(t *testing.T, d *Deck, now time.Time) View {
	t.Helper()
	snap, err := d.Refresh(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	st, _ := d.Store.Load()
	r, err := d.Rules(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return View{Snap: snap, State: st, Rules: r, Cfg: d.Cfg, Now: now}
}

func get(t *testing.T, v View, key string) model.PR {
	t.Helper()
	p, ok := v.Snap.Find(key)
	if !ok {
		t.Fatalf("%s not in snapshot", key)
	}
	return p
}

// ---- tests ----

func TestRefreshEnriches(t *testing.T) {
	gh := scenario()
	d := newDeck(t, gh, tue0922)
	v := view(t, d, tue0922)
	prod := get(t, v, "acme/infra-config#319")
	if prod.Ticket != "ABC-412" || prod.Topic != "Allow bigger uploads (ingress 25 MB)" || prod.Env != "prod" {
		t.Fatalf("ticket/env enrichment: %+v", prod)
	}
	if prod.Pair == nil || prod.Pair.Order != 2 || prod.Pair.After != "acme/infra-config#318" {
		t.Fatalf("pair: %+v", prod.Pair)
	}
	if prod.Purpose != "Same limit for prod." || prod.TicketURL != "https://jira.example/browse/ABC-412" {
		t.Fatalf("purpose/url: %q %q", prod.Purpose, prod.TicketURL)
	}
	rb := get(t, v, "acme/runbooks#88")
	if !rb.PostedKnown || rb.Posted == nil {
		t.Fatalf("posted: %+v", rb)
	}
	tf := get(t, v, "acme/terraform-modules#203")
	if !tf.PostedKnown || tf.Posted != nil || v.Topic(tf) != "AWS provider bump." {
		t.Fatalf("no-ticket PR: posted=%v topic=%q", tf.Posted, v.Topic(tf))
	}
	if v.TopicShort(prod) != "Allow bigger uploads" {
		t.Fatalf("short topic = %q", v.TopicShort(prod))
	}
}

func TestMergedSiblingIsFetched(t *testing.T) {
	gh := scenario()
	eng := gh.prs["acme/infra-config#318"]
	eng.State = "MERGED"
	gh.prs[eng.Key()] = eng
	d := newDeck(t, gh, tue0922)
	v := view(t, d, tue0922)
	sib := get(t, v, "acme/infra-config#318")
	if !sib.Sibling || !sib.Merged() {
		t.Fatalf("merged eng should be fetched as a sibling: %+v", sib)
	}
	if s := v.StateOf(get(t, v, "acme/infra-config#319")); s != StReady {
		t.Fatalf("prod should be ready once eng merged, got %s", s)
	}
}

func TestPlanMergeGuards(t *testing.T) {
	gh := scenario()
	d := newDeck(t, gh, fri1000)
	v := view(t, d, fri1000)
	prod := get(t, v, "acme/infra-config#319")
	if s := v.StateOf(prod); s != StWaiting {
		t.Fatalf("prod state = %s", s)
	}
	pl := v.PlanMerge(prod)
	if pl.Kind != PlanSibling || pl.Target.Number != 318 || !strings.Contains(pl.Message, "Merge ① first?") {
		t.Fatalf("pair guard: %+v", pl)
	}
	// Eng is not critical: it merges any time, even on a Friday.
	if pl := v.PlanMerge(pl.Target); pl.Kind != PlanMerge {
		t.Fatalf("eng plan: %+v", pl)
	}
	if err := d.Merge(context.Background(), pl.Target); err != nil {
		t.Fatal(err)
	}
	v = view(t, d, fri1000)
	pl = v.PlanMerge(get(t, v, "acme/infra-config#319"))
	if pl.Kind != PlanSchedule || !pl.At.Equal(mon0800) || !strings.Contains(pl.Message, "Thu–Sun closed") {
		t.Fatalf("window guard: %+v", pl)
	}
	if err := d.Schedule(pl.Target, pl.At); err != nil {
		t.Fatal(err)
	}
	v = view(t, d, fri1000)
	prod = get(t, v, "acme/infra-config#319")
	if v.StateOf(prod) != StScheduled || v.PlanMerge(prod).Kind != PlanCancel {
		t.Fatalf("scheduled prod should offer cancel: %s %+v", v.StateOf(prod), v.PlanMerge(prod))
	}
	if !strings.Contains(v.Next(prod), "◷ merges Mon 26 Oct 08:00") {
		t.Fatalf("next = %q", v.Next(prod))
	}
	rb := get(t, v, "acme/runbooks#88")
	if pl := v.PlanMerge(rb); pl.Kind != PlanRefuse || !strings.Contains(pl.Message, "posted in #team-reviews 6d ago") {
		t.Fatalf("review guard: %+v", pl)
	}
}

func TestProductionLabelIsCritical(t *testing.T) {
	gh := scenario()
	p := gh.prs["acme/terraform-modules#203"]
	p.Labels = []string{"prod-change"}
	p.ReviewDecision = model.ReviewApproved
	gh.prs[p.Key()] = p
	d := newDeck(t, gh, fri1000)
	v := view(t, d, fri1000)
	if pl := v.PlanMerge(get(t, v, p.Key())); pl.Kind != PlanSchedule {
		t.Fatalf("production label should make it obey windows: %+v", pl)
	}
	d.Cfg.ProductionLabelIsCritical = false
	v.Cfg = d.Cfg
	if pl := v.PlanMerge(get(t, v, p.Key())); pl.Kind != PlanMerge {
		t.Fatalf("with the default off it merges any time: %+v", pl)
	}
}

func TestBehindOnlyBlocksWhenGitHubRequiresUpToDate(t *testing.T) {
	gh := scenario()
	d := newDeck(t, gh, fri1000)
	v := view(t, d, fri1000)
	eng := get(t, v, "acme/infra-config#318")
	eng.MergeState = "CLEAN"
	if pl := v.PlanMerge(eng); pl.Kind != PlanMerge {
		t.Fatalf("a branch behind main without the requirement merges as is: %+v", pl)
	}
	eng.MergeState = "BEHIND"
	if pl := v.PlanMerge(eng); pl.Kind != PlanRefuse || !strings.Contains(pl.Message, "GitHub requires an up-to-date branch") {
		t.Fatalf("required up-to-date branch must be said, not updated: %+v", pl)
	}
	if ok, why := v.Recheck(eng); ok || !strings.Contains(why, "behind") {
		t.Fatalf("scheduled merge must not fire behind: %v %q", ok, why)
	}
}

func TestOutsideWindowBlockMode(t *testing.T) {
	gh := scenario()
	eng := gh.prs["acme/infra-config#318"]
	eng.State = "MERGED"
	gh.prs[eng.Key()] = eng
	d := newDeck(t, gh, fri1000)
	d.Cfg.MergeWindows.OutsideWindow = "block"
	v := view(t, d, fri1000)
	if pl := v.PlanMerge(get(t, v, "acme/infra-config#319")); pl.Kind != PlanRefuse {
		t.Fatalf("block mode must refuse: %+v", pl)
	}
}

func TestFlaggedUntouchedToday(t *testing.T) {
	gh := scenario()
	d := newDeck(t, gh, tue0922)
	v := view(t, d, tue0922)
	eng := get(t, v, "acme/infra-config#318")
	prod := get(t, v, "acme/infra-config#319")
	if !v.Flagged(eng) {
		t.Fatal("ready PR untouched since yesterday should be flagged")
	}
	if v.Flagged(prod) {
		t.Fatal("PR waiting on its sibling cannot move: no flag")
	}
	d.MarkReviewed(eng.Key())
	v = view(t, d, tue0922)
	if v.Flagged(eng) {
		t.Fatal("reviewed PR should not be flagged until tomorrow")
	}
	if v.Count().Flagged != 2 { // runbooks#88 and terraform#203
		t.Fatalf("flag count = %d", v.Count().Flagged)
	}
}

func TestFireDue(t *testing.T) {
	gh := scenario()
	eng := gh.prs["acme/infra-config#318"]
	eng.State = "MERGED"
	gh.prs[eng.Key()] = eng
	d := newDeck(t, gh, fri1000)
	prod := gh.prs["acme/infra-config#319"]
	d.Schedule(prod, mon0800)
	rules, _ := d.Rules(context.Background())

	ev, _ := d.FireDue(context.Background(), rules, mon0800.Add(-8*time.Minute))
	if len(ev) != 1 || !strings.Contains(ev[0].Title, "merges at 08:00") {
		t.Fatalf("10-minute reminder: %+v", ev)
	}
	if ev, _ := d.FireDue(context.Background(), rules, mon0800.Add(-5*time.Minute)); len(ev) != 0 {
		t.Fatalf("reminder must fire once: %+v", ev)
	}

	// CI went red over the weekend: skip, keep scheduled, report once.
	p := gh.prs[prod.Key()]
	p.CI = model.CIFail
	gh.prs[prod.Key()] = p
	ev, _ = d.FireDue(context.Background(), rules, mon0800.Add(time.Minute))
	if len(ev) != 1 || !strings.Contains(ev[0].Body, "CI is fail") {
		t.Fatalf("skip event: %+v", ev)
	}
	if ev, _ := d.FireDue(context.Background(), rules, mon0800.Add(2*time.Minute)); len(ev) != 0 {
		t.Fatalf("same skip reason must not repeat: %+v", ev)
	}

	// Fixed: the next tick merges.
	p.CI = model.CIPass
	gh.prs[prod.Key()] = p
	ev, _ = d.FireDue(context.Background(), rules, mon0800.Add(3*time.Minute))
	if len(ev) != 1 || !strings.Contains(ev[0].Title, "scheduled merge ran") || len(gh.merged) != 1 {
		t.Fatalf("fire: %+v merged=%v", ev, gh.merged)
	}
	st, _ := d.Store.Load()
	if len(st.Schedules) != 0 {
		t.Fatalf("schedule should be cleared: %+v", st.Schedules)
	}
}

func TestFireDueMissedWindowRollsOver(t *testing.T) {
	gh := scenario()
	eng := gh.prs["acme/infra-config#318"]
	eng.State = "MERGED"
	gh.prs[eng.Key()] = eng
	d := newDeck(t, gh, fri1000)
	d.Schedule(gh.prs["acme/infra-config#319"], mon0800)
	rules, _ := d.Rules(context.Background())
	// Laptop asleep until 10:30: the morning slot is over.
	ev, _ := d.FireDue(context.Background(), rules, time.Date(2026, 10, 26, 10, 30, 0, 0, time.Local))
	if len(ev) != 1 || !strings.Contains(ev[0].Body, "rolled to 12:00") || len(gh.merged) != 0 {
		t.Fatalf("roll over: %+v", ev)
	}
	// Woke inside the window: catch up immediately.
	ev, _ = d.FireDue(context.Background(), rules, time.Date(2026, 10, 26, 12, 5, 0, 0, time.Local))
	if len(ev) != 1 || len(gh.merged) != 1 {
		t.Fatalf("catch up: %+v merged=%v", ev, gh.merged)
	}
}

func TestNotices(t *testing.T) {
	gh := scenario()
	eng := gh.prs["acme/infra-config#318"]
	eng.State = "MERGED"
	gh.prs[eng.Key()] = eng
	d := newDeck(t, gh, tue0922)
	d.Cfg.Herdr.RecallAt = "09:00"
	v := view(t, d, tue0922)
	ids := map[string]Event{}
	for _, e := range v.Notices() {
		ids[strings.SplitN(e.ID, ":", 2)[0]] = e
	}
	for _, want := range []string{"unblocked", "overdue", "window-open", "recall"} {
		if _, ok := ids[want]; !ok {
			t.Errorf("missing %s notice in %v", want, ids)
		}
	}
	if e := ids["unblocked"]; e.Title != "◆ Allow bigger uploads" {
		t.Errorf("unblocked title leads with the topic, got %q", e.Title)
	}
}

func TestTokensAndAgentPRs(t *testing.T) {
	gh := scenario()
	d := newDeck(t, gh, tue0922)
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "p"), 0o700)
	line := func(s string) string { return s + "\n" }
	os.WriteFile(filepath.Join(dir, "p", "s.jsonl"), []byte(
		line(`{"type":"user","message":{"content":"open the pair"},"cwd":"/w/infra","sessionId":"S1","timestamp":"2026-10-15T14:00:00Z"}`)+
			line(`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"a","input":{"command":"gh pr create"}}]}}`)+
			line(`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"a","content":"https://github.example/acme/infra-config/pull/318 https://github.example/acme/infra-config/pull/319"}]},"sessionId":"S1","cwd":"/w/infra"}`)), 0o600)
	d.Cfg.Why.TranscriptsDir = dir
	v := view(t, d, tue0922)
	prs := v.AgentPRs("S1", "")
	if len(prs) != 2 {
		t.Fatalf("agent PRs = %d", len(prs))
	}
	if got := v.Tokens(prs, "acme/infra-config"); got != "①#318●⚑ ②#319◇" {
		t.Fatalf("tokens = %q", got)
	}
	if w := window.When(tue0922, mon0800); w != "Mon 26 Oct 08:00" {
		t.Fatalf("When = %q", w)
	}
}

type countingJira struct {
	fakeJira
	calls int
}

func (c *countingJira) Get(ctx context.Context, k string) (jira.Ticket, error) {
	c.calls++
	return c.fakeJira.Get(ctx, k)
}

type countingSlack struct {
	fakeSlack
	calls int
}

func (c *countingSlack) FirstPost(ctx context.Context, ch, url string) (*time.Time, error) {
	c.calls++
	return c.fakeSlack.FirstPost(ctx, ch, url)
}

func TestSlowSourcesAreCached(t *testing.T) {
	gh := scenario()
	now := tue0922
	d := newDeck(t, gh, now)
	cj := &countingJira{fakeJira: d.Jira.(fakeJira)}
	cs := &countingSlack{fakeSlack: d.Slack.(fakeSlack)}
	d.Jira, d.Slack = cj, cs
	d.Now = func() time.Time { return now }
	d.Refresh(context.Background())
	j1, s1 := cj.calls, cs.calls
	if j1 != 2 || s1 != 2 { // ABC-412, ABC-415; runbooks#88 and terraform#203
		t.Fatalf("first refresh: jira=%d slack=%d", j1, s1)
	}
	now = now.Add(time.Minute)
	d.Refresh(context.Background())
	if cj.calls != j1 || cs.calls != s1 {
		t.Fatalf("a refresh one minute later must reuse cached Jira/Slack answers: jira=%d slack=%d", cj.calls, cs.calls)
	}
	now = now.Add(20 * time.Minute)
	d.Refresh(context.Background())
	if cj.calls != j1+2 {
		t.Fatalf("tickets re-fetched after the TTL: %d", cj.calls)
	}
	if cs.calls != s1+1 { // only the not-posted PR is re-checked; a found post never changes
		t.Fatalf("slack calls after TTL = %d, want %d", cs.calls, s1+1)
	}
}

func TestTopicNeverJustAKeyWithoutJira(t *testing.T) {
	v := View{Cfg: config.Default()}
	p := model.PR{Ticket: "ABC-412", Title: "ABC-412 ingress: body size 25m (prod)"}
	if got := v.Topic(p); got != "ingress: body size 25m (prod)" {
		t.Fatalf("title fallback = %q", got)
	}
	p.Purpose = "Same 25 MB upload limit for prod."
	if got := v.Topic(p); got != p.Purpose {
		t.Fatalf("purpose fallback = %q", got)
	}
	p.Topic = "Allow bigger uploads"
	if got := v.Topic(p); got != "Allow bigger uploads" {
		t.Fatalf("Jira summary wins = %q", got)
	}
}

func TestWindowToastOnlyWhenSomethingWaits(t *testing.T) {
	gh := scenario()
	d := newDeck(t, gh, tue0922)
	v := view(t, d, tue0922) // prod waits on eng: nothing critical can merge
	for _, e := range v.Notices() {
		if strings.HasPrefix(e.ID, "window-open:") {
			t.Fatalf("no critical PR is ready, but got %+v", e)
		}
	}
}

func TestPlansAreReadAndCached(t *testing.T) {
	gh := scenario()
	key := "acme/infra-config#318"
	gh.plans = map[string][]model.Plan{key: {{Workspace: "eng", Add: 1, Resources: []model.PlanResource{{Action: "+", Address: "x.y"}}}}}
	now := tue0922
	d := newDeck(t, gh, now)
	d.Now = func() time.Time { return now }
	s, _ := d.Refresh(context.Background())
	if p, _ := s.Find(key); len(p.Plans) != 1 || p.Plans[0].Workspace != "eng" {
		t.Fatalf("plans not attached: %+v", p.Plans)
	}
	reads := gh.planReads
	now = now.Add(time.Minute)
	d.Refresh(context.Background())
	if gh.planReads != reads {
		t.Fatalf("unchanged PRs must reuse cached plans: %d → %d reads", reads, gh.planReads)
	}
	p := gh.prs[key]
	p.UpdatedAt = now
	gh.prs[key] = p
	d.Refresh(context.Background())
	if gh.planReads != reads+1 {
		t.Fatalf("an updated PR re-reads its plans: %d → %d reads", reads, gh.planReads)
	}
	if err := os.WriteFile(d.whyPath(), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	d.Build = "v2"
	s, _ = d.Refresh(context.Background())
	if gh.planReads != 2*reads+1 || s.Build != "v2" {
		t.Fatalf("a cache from another build is refetched: %d → %d reads, build %q", reads, gh.planReads, s.Build)
	}
	if _, err := os.Stat(d.whyPath()); !os.IsNotExist(err) {
		t.Fatalf("the why index of another build is dropped: %v", err)
	}
}

func TestRefreshPRUpdatesCachedCI(t *testing.T) {
	gh := scenario()
	d := newDeck(t, gh, tue0922)
	if _, err := d.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	key := "acme/runbooks#88"
	p := gh.prs[key]
	p.CI, p.FailedRuns = model.CIRunning, nil
	gh.prs[key] = p
	if _, err := d.RefreshPR(context.Background(), key); err != nil {
		t.Fatal(err)
	}
	s, _ := d.Cached()
	if got, _ := s.Find(key); got.CI != model.CIRunning || got.Ticket == "" {
		t.Fatalf("cached PR should get the new CI and keep its enrichment: %+v", got)
	}
}

// A CI re-read that finds a new commit must not let it merge on the approval
// read for the old one.
func TestRefreshPRDropsTheCheckedCommitWhenItMoved(t *testing.T) {
	gh := scenario()
	key := "acme/infra-config#318"
	p := gh.prs[key]
	p.HeadSHA = "6c1f0e2"
	gh.prs[key] = p
	d := newDeck(t, gh, tue0922)
	if _, err := d.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ head, want string }{{"6c1f0e2", "6c1f0e2"}, {"9d2b7aa", ""}} {
		p.HeadSHA = tc.head
		gh.prs[key] = p
		if _, err := d.RefreshPR(context.Background(), key); err != nil {
			t.Fatal(err)
		}
		s, _ := d.Cached()
		if got, _ := s.Find(key); got.HeadSHA != tc.want {
			t.Errorf("head %s: cached commit %q, want %q", tc.head, got.HeadSHA, tc.want)
		}
	}
}

type postingSlack struct {
	fakeSlack
	posts []string
}

func (s *postingSlack) Post(_ context.Context, ch, text string) error {
	s.posts = append(s.posts, ch+": "+text)
	return nil
}

func TestPostReviewOnlyOnce(t *testing.T) {
	gh := scenario()
	d := newDeck(t, gh, tue0922)
	ps := &postingSlack{fakeSlack: d.Slack.(fakeSlack)}
	d.Slack = ps
	if _, err := d.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	tf := gh.prs["acme/terraform-modules#203"]
	if err := d.PostReview(context.Background(), tf, "Review please"); err != nil || len(ps.posts) != 1 {
		t.Fatalf("post: %v %v", ps.posts, err)
	}
	s, _ := d.Cached()
	if p, _ := s.Find(tf.Key()); p.Posted == nil {
		t.Fatal("the post must be recorded in the cached snapshot")
	}
	rb := gh.prs["acme/runbooks#88"]
	if err := d.PostReview(context.Background(), rb, "Review please"); err == nil || !strings.Contains(err.Error(), "already posted") || len(ps.posts) != 1 {
		t.Fatalf("an already posted PR must be refused: %v %v", ps.posts, err)
	}
	d.Slack = nil
	if err := d.PostReview(context.Background(), tf, "x"); err == nil {
		t.Fatal("posting without Slack must fail clearly")
	}
}

func TestClosedSiblingIsSaid(t *testing.T) {
	gh := scenario()
	eng := gh.prs["acme/infra-config#318"]
	eng.State = "CLOSED"
	gh.prs[eng.Key()] = eng
	d := newDeck(t, gh, tue0922)
	v := view(t, d, tue0922)
	prod := get(t, v, "acme/infra-config#319")
	if s, next := v.StateOf(prod), v.Next(prod); s != StWaiting || !strings.Contains(next, "closed without merging") {
		t.Fatalf("closed sibling: %s %q", s, next)
	}
	if pl := v.PlanMerge(prod); pl.Kind != PlanRefuse || !strings.Contains(pl.Message, "#318 was closed without merging") {
		t.Fatalf("m must not offer to merge a closed sibling: %+v", pl)
	}
}

func TestFanInWaitsOnEveryMergeAfter(t *testing.T) {
	gh := scenario()
	eng := gh.prs["acme/infra-config#318"]
	eng.State = "MERGED"
	gh.prs[eng.Key()] = eng
	prod := gh.prs["acme/infra-config#319"]
	prod.Body = "- Merge-after: #318\n- Merge-after: https://github.example/acme/runbooks/pull/88"
	gh.prs[prod.Key()] = prod
	d := newDeck(t, gh, tue0922)
	v := view(t, d, tue0922)
	p := get(t, v, prod.Key())
	if s := v.StateOf(p); s != StWaiting || !strings.Contains(v.Next(p), "runbooks#88") {
		t.Fatalf("second Merge-after must block: %s %q", s, v.Next(p))
	}
	if pl := v.PlanMerge(p); pl.Kind != PlanRefuse || !strings.Contains(pl.Message, "runbooks#88") {
		t.Fatalf("plan: %+v", pl)
	}
	if ok, why := v.Recheck(p); ok || !strings.Contains(why, "runbooks#88") {
		t.Fatalf("recheck: %v %q", ok, why)
	}
	rb := gh.prs["acme/runbooks#88"]
	rb.State = "MERGED"
	gh.prs[rb.Key()] = rb
	v = view(t, d, tue0922)
	if s := v.StateOf(get(t, v, prod.Key())); s != StReady {
		t.Fatalf("all deps merged: %s", s)
	}
}

func TestFireDueWithoutCI(t *testing.T) {
	gh := scenario()
	eng := gh.prs["acme/infra-config#318"]
	eng.State = "MERGED"
	gh.prs[eng.Key()] = eng
	prod := gh.prs["acme/infra-config#319"]
	prod.CI = model.CINone
	gh.prs[prod.Key()] = prod
	d := newDeck(t, gh, fri1000)
	d.Schedule(prod, mon0800)
	rules, _ := d.Rules(context.Background())
	ev, _ := d.FireDue(context.Background(), rules, mon0800.Add(time.Minute))
	if len(ev) != 1 || !strings.Contains(ev[0].Title, "scheduled merge ran") || len(gh.merged) != 1 {
		t.Fatalf("a PR with no CI must merge like m allows: %+v", ev)
	}
}

func TestFireDueDropsClosedPR(t *testing.T) {
	gh := scenario()
	d := newDeck(t, gh, fri1000)
	tf := gh.prs["acme/infra-config#318"]
	d.Schedule(tf, mon0800)
	tf.State = "CLOSED"
	gh.prs[tf.Key()] = tf
	rules, _ := d.Rules(context.Background())
	ev, _ := d.FireDue(context.Background(), rules, mon0800.Add(time.Minute))
	if len(ev) != 1 || !strings.Contains(ev[0].Title, "closed without merging") || len(gh.merged) != 0 {
		t.Fatalf("closed PR: %+v merged=%v", ev, gh.merged)
	}
	if st, _ := d.Store.Load(); len(st.Schedules) != 0 {
		t.Fatalf("schedule must drop: %+v", st.Schedules)
	}
}

func TestConcurrentRefreshKeepsNewerWrites(t *testing.T) {
	gh := scenario()
	d := newDeck(t, gh, tue0922)
	d.Slack = &postingSlack{fakeSlack: d.Slack.(fakeSlack)}
	if _, err := d.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	tf := gh.prs["acme/terraform-modules#203"]
	gh.onSearch = func() {
		gh.onSearch = nil
		if err := d.PostReview(context.Background(), tf, "Review please"); err != nil {
			t.Error(err)
		}
	}
	if _, err := d.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	s, _ := d.Cached()
	if p, _ := s.Find(tf.Key()); p.Posted == nil {
		t.Fatal("a refresh in flight must not drop a post recorded meanwhile")
	}
	d.Now = func() time.Time { return tue0922.Add(-time.Minute) }
	if _, err := d.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if s, _ := d.Cached(); !s.At.Equal(tue0922) {
		t.Fatalf("an older refresh overwrote a newer snapshot: %v", s.At)
	}
}

func TestFlaggedMeansNeedsYou(t *testing.T) {
	gh := scenario()
	tf := gh.prs["acme/terraform-modules#203"]
	d := newDeck(t, gh, tue0922)
	d.Slack = fakeSlack{
		"https://github.example/acme/runbooks/pull/88":           tue0922.Add(-6 * 24 * time.Hour),
		"https://github.example/acme/terraform-modules/pull/203": tue0922.Add(-time.Hour),
	}
	v := view(t, d, tue0922)
	if v.Flagged(get(t, v, tf.Key())) {
		t.Fatal("posted and not overdue: waits on reviewers, no flag")
	}
	if !v.Flagged(get(t, v, "acme/runbooks#88")) {
		t.Fatal("overdue review needs a nudge: flag")
	}
	eng := gh.prs["acme/infra-config#318"]
	eng.AuthorActiveAt = tue0922.Add(-time.Hour)
	gh.prs[eng.Key()] = eng
	v = view(t, d, tue0922)
	if v.Flagged(get(t, v, eng.Key())) {
		t.Fatal("my own GitHub comment today counts as a touch")
	}
}

func TestBlockedByBranchProtection(t *testing.T) {
	gh := scenario()
	eng := gh.prs["acme/infra-config#318"]
	eng.MergeState = "BLOCKED"
	gh.prs[eng.Key()] = eng
	d := newDeck(t, gh, tue0922)
	v := view(t, d, tue0922)
	p := get(t, v, eng.Key())
	if st := v.StateOf(p); st != StBlocked {
		t.Fatalf("approved + green + BLOCKED = %s, want blocked", st)
	}
	if pl := v.PlanMerge(p); pl.Kind != PlanRefuse || !strings.Contains(pl.Message, "branch protection") {
		t.Fatalf("plan = %+v", pl)
	}
	if ok, _ := v.Recheck(p); ok {
		t.Fatal("scheduled merge must not fire while blocked")
	}
	if v.Count().Ready != 0 {
		t.Fatal("blocked is not ready")
	}
}

func TestStaleAndBehindHints(t *testing.T) {
	gh := scenario()
	eng := gh.prs["acme/infra-config#318"]
	eng.CreatedAt = tue0922.Add(-20 * 24 * time.Hour)
	eng.MergeState = "BEHIND"
	gh.prs[eng.Key()] = eng
	d := newDeck(t, gh, tue0922)
	v := view(t, d, tue0922)
	if !v.Stale(get(t, v, eng.Key())) || v.Stale(get(t, v, "acme/runbooks#88")) {
		t.Fatal("stale only past deck.stale_after (14d)")
	}
	if n := v.Next(get(t, v, eng.Key())); !strings.Contains(n, "behind base") {
		t.Fatalf("next = %q", n)
	}
}

func TestKnownFlaky(t *testing.T) {
	v := View{Cfg: config.Config{CI: config.CI{KnownFlaky: []string{"e2e"}}}}
	if !v.Flaky(model.PR{CI: model.CIFail, FailedJobs: []string{"E2E"}}) {
		t.Fatal("only known flaky jobs failed: flaky")
	}
	if v.Flaky(model.PR{CI: model.CIFail, FailedJobs: []string{"e2e", "lint"}}) {
		t.Fatal("a real failure is not flaky")
	}
	if !strings.Contains(v.Next(model.PR{State: "OPEN", CI: model.CIFail, FailedJobs: []string{"e2e"}}), "flaky") {
		t.Fatal("next names the flaky CI")
	}
}

func TestOfflineSince(t *testing.T) {
	gh := scenario()
	d := newDeck(t, gh, tue0922)
	view(t, d, tue0922)
	gh.searchErr = fmt.Errorf("dial tcp: no such host")
	if _, err := d.Refresh(context.Background()); err == nil {
		t.Fatal("want error")
	}
	d.Now = func() time.Time { return tue0922.Add(time.Minute) }
	d.Refresh(context.Background())
	if s, _ := d.Cached(); !s.OfflineSince.Equal(tue0922) {
		t.Fatalf("offline since = %v, want the first failure", s.OfflineSince)
	}
	gh.searchErr = nil
	if s, _ := d.Refresh(context.Background()); !s.OfflineSince.IsZero() {
		t.Fatal("a good refresh clears offline")
	}
}

func TestEachRunsAll(t *testing.T) {
	var mu sync.Mutex
	seen := map[int]bool{}
	each(10, func(i int) { mu.Lock(); seen[i] = true; mu.Unlock() })
	each(0, func(int) { t.Fatal("no work") })
	if len(seen) != 10 {
		t.Fatalf("ran %d of 10", len(seen))
	}
}
