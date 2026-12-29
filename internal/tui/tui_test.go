package tui

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/muesli/termenv"

	"github.com/simlf/pr-deck/internal/cache"
	"github.com/simlf/pr-deck/internal/config"
	"github.com/simlf/pr-deck/internal/deck"
	"github.com/simlf/pr-deck/internal/model"
	"github.com/simlf/pr-deck/internal/sources/github"
	"github.com/simlf/pr-deck/internal/state"
)

type fakeGH struct {
	prs      map[string]model.PR
	merged   []string
	mergeErr error
}

func (f *fakeGH) SearchOpen(context.Context) ([]model.PR, error) {
	var out []model.PR
	for _, p := range f.prs {
		if p.State == "OPEN" {
			out = append(out, p)
		}
	}
	return out, nil
}
func (f *fakeGH) Get(_ context.Context, r string, n int) (model.PR, error) {
	p, ok := f.prs[model.Key(r, n)]
	if !ok {
		return p, fmt.Errorf("nf")
	}
	return p, nil
}
func (f *fakeGH) Merge(_ context.Context, p model.PR, _ string) error {
	if f.mergeErr != nil {
		return f.mergeErr
	}
	x := f.prs[p.Key()]
	x.State = "MERGED"
	f.prs[p.Key()] = x
	f.merged = append(f.merged, p.Key())
	return nil
}
func (f *fakeGH) RerunFailed(context.Context, model.PR) (int, error)    { return 1, nil }
func (f *fakeGH) Plans(context.Context, model.PR) ([]model.Plan, error) { return nil, nil }

var ansi = regexp.MustCompile(`\x1b\[[0-9;]*m`)

func plain(s string) string { return ansi.ReplaceAllString(s, "") }

var now = time.Date(2026, 10, 23, 10, 0, 0, 0, time.Local) // Friday

func fixture(t *testing.T) (*Model, *fakeGH) {
	t.Helper()
	cfg := config.Default()
	cfg.Deck.StateDir, cfg.Deck.CacheDir = t.TempDir(), t.TempDir()
	cfg.Review.Channel = "#team-reviews"
	cfg.ProductionLabel = "prod-change"
	cfg.MergeWindows.AppliesTo = []string{"env:prod"}
	cfg.MergeWindows.Days = []string{"mon", "tue", "wed"}
	cfg.MergeWindows.Slots = []string{"08:00-10:00", "12:00-14:00"}
	old := now.Add(-48 * time.Hour)
	posted := now.Add(-6 * 24 * time.Hour)
	mk := func(p model.PR) model.PR {
		p.State, p.Mergeable, p.LastCommitAt, p.CreatedAt = "OPEN", "MERGEABLE", old, old
		if p.CI == "" {
			p.CI = model.CIPass
		}
		p.URL = "https://github.example/" + p.Repo + fmt.Sprintf("/pull/%d", p.Number)
		return p
	}
	topic := "Allow bigger uploads (ingress 25 MB)"
	prs := []model.PR{
		mk(model.PR{Repo: "acme/infra-config", Number: 318, Env: "eng", Ticket: "ABC-412", Topic: topic, TicketStatus: "In Progress",
			ReviewDecision: model.ReviewApproved, Reviewer: "@dana", Branch: "abc-412-body-size-eng", Purpose: "Bigger uploads on eng first.",
			Why: &model.Why{Prompt: "bump the ingress body size to 25m, eng first", Cwd: "/w/infra", At: old}}),
		mk(model.PR{Repo: "acme/infra-config", Number: 319, Env: "prod", Ticket: "ABC-412", Topic: topic, TicketStatus: "In Progress",
			ReviewDecision: model.ReviewApproved, Reviewer: "@dana", Branch: "abc-412-body-size-prod", Body: "Merge-after: #318",
			Labels: []string{"prod-change"}, Purpose: "Same limit for prod."}),
		mk(model.PR{Repo: "acme/runbooks", Number: 88, Ticket: "ABC-415", Topic: "Renew redis TLS certs before 1 Nov",
			ReviewDecision: model.ReviewRequired, PostedKnown: true, Posted: &posted, Purpose: "Write the rotation steps down."}),
		mk(model.PR{Repo: "acme/api-gateway", Number: 1042, Ticket: "ABC-398", Topic: "Rate-limit /v2/search", CI: model.CIFail,
			ReviewDecision: model.ReviewChanges, Reviewer: "@lee", ReviewNote: "lower burst to 20"}),
		mk(model.PR{Repo: "acme/terraform-modules", Number: 203, Purpose: "AWS provider bump", ReviewDecision: model.ReviewRequired, PostedKnown: true}),
	}
	gh := &fakeGH{prs: map[string]model.PR{}}
	for _, p := range prs {
		gh.prs[p.Key()] = p
	}
	dk := &deck.Deck{Cfg: cfg, GH: gh, Store: state.Store{Dir: cfg.Deck.StateDir}, Now: func() time.Time { return now }}
	if err := cache.Save(dk.SnapshotPath(), model.Snapshot{At: now, PRs: prs}); err != nil {
		t.Fatal(err)
	}
	m := New(dk, Options{})
	m.width, m.height = 140, 40
	return m, gh
}

func press(m *Model, keys ...string) tea.Cmd {
	var last tea.Cmd
	for _, k := range keys {
		var msg tea.KeyMsg
		switch k {
		case "enter":
			msg = tea.KeyMsg{Type: tea.KeyEnter}
		case "esc":
			msg = tea.KeyMsg{Type: tea.KeyEsc}
		case "tab":
			msg = tea.KeyMsg{Type: tea.KeyTab}
		case "backspace":
			msg = tea.KeyMsg{Type: tea.KeyBackspace}
		default:
			msg = tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(k)}
		}
		_, last = m.Update(msg)
	}
	return last
}

func run(m *Model, cmd tea.Cmd) {
	for cmd != nil {
		msg := cmd()
		if b, ok := msg.(tea.BatchMsg); ok {
			for _, c := range b {
				run(m, c)
			}
			return
		}
		_, cmd = m.Update(msg)
	}
}

func TestBoardTopicsFirst(t *testing.T) {
	m, _ := fixture(t)
	out := plain(m.View())
	for _, want := range []string{
		"▾ Allow bigger uploads (ingress 25 MB) ABC-412 · In Progress",
		"┌① ● infra-config#318",
		"└② ◇ infra-config#319 ▲",
		"waits ①",
		"✎ changes",
		"◔ 6d, no review",
		"○ not posted",
		"▾ AWS provider bump no ticket",
		"⊘ prod window Thu–Sun closed · opens Mon 26 Oct 08:00",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("board missing %q\n%s", want, out)
		}
	}
	if i, j := strings.Index(out, "Allow bigger uploads"), strings.Index(out, "ABC-412"); i < 0 || j < i {
		t.Errorf("topic must come before the key")
	}
}

func TestMergeFlowPairThenSchedule(t *testing.T) {
	m, gh := fixture(t)
	m.cursor = "acme/infra-config#319"
	press(m, "m")
	if m.mode != modeConfirm || m.plan.Kind != deck.PlanSibling || !strings.Contains(m.plan.Message, "Merge ① first?") {
		t.Fatalf("pair guard: mode=%v plan=%+v", m.mode, m.plan)
	}
	if !strings.Contains(plain(m.View()), "[y]es [n]o") {
		t.Fatal("confirm prompt not shown")
	}
	run(m, press(m, "y"))
	if len(gh.merged) != 1 || gh.merged[0] != "acme/infra-config#318" {
		t.Fatalf("merged = %v", gh.merged)
	}
	m.cursor = "acme/infra-config#319"
	press(m, "m")
	if m.plan.Kind != deck.PlanSchedule {
		t.Fatalf("Friday prod merge should offer a schedule: %+v (msg %q)", m.plan, m.msg)
	}
	press(m, "y")
	st, _ := m.dk.Store.Load()
	if _, ok := st.Schedules["acme/infra-config#319"]; !ok {
		t.Fatal("schedule not stored")
	}
	if !strings.Contains(plain(m.View()), "◷ Mon 08:00") {
		t.Fatalf("scheduled state not shown:\n%s", plain(m.View()))
	}
	press(m, "m")
	if m.plan.Kind != deck.PlanCancel {
		t.Fatalf("m on a scheduled PR offers cancel: %+v", m.plan)
	}
	press(m, "y")
	if st, _ := m.dk.Store.Load(); len(st.Schedules) != 0 {
		t.Fatal("cancel did not remove the schedule")
	}
}

// When the branch moved, nothing merges, the reason stays on screen and the row
// shows the new commit's CI.
func TestMergeOfAMovedBranchSaysSoAndRefreshes(t *testing.T) {
	m, gh := fixture(t)
	key := "acme/infra-config#318"
	p := gh.prs[key]
	p.CI = model.CIRunning
	gh.prs[key] = p
	gh.mergeErr = fmt.Errorf("it has new commits (%w)", github.ErrStale)
	m.cursor = key
	press(m, "m")
	run(m, press(m, "y"))
	if out := plain(m.View()); !strings.Contains(out, "merge infra-config#318: it has new commits") || !strings.Contains(out, "CI running") {
		t.Fatalf("board after a refused merge:\n%s", out)
	}
}

// A config key that does nothing must be named where the user works.
func TestBoardNamesUnknownConfigKeys(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(path, []byte("[review]\nchanel = \"#reviews\"\n[deck]\nstate_dir = \""+dir+"\"\ncache_dir = \""+dir+"\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	m := New(&deck.Deck{Cfg: cfg, Store: state.Store{Dir: dir}, Now: func() time.Time { return now }}, Options{})
	if out := plain(m.View()); !strings.Contains(out, "review.chanel: unknown key") {
		t.Fatalf("board hides the unknown key:\n%s", out)
	}
}

// The caution about missing holidays ends the question, so a narrow popup must
// not cut it off.
func TestMergeQuestionShowsItsCautionInANarrowPopup(t *testing.T) {
	m, _ := fixture(t)
	m.width, m.height = 80, 24
	m.view.Rules.Caution = "holidays unknown, feed failing"
	for i := range m.view.Snap.PRs {
		if p := &m.view.Snap.PRs[i]; p.Number == 318 {
			p.Labels = []string{"prod-change"}
		}
	}
	m.view.Now = time.Date(2026, 10, 20, 9, 22, 0, 0, time.Local) // Tuesday, inside a slot
	m.cursor = "acme/infra-config#319"
	press(m, "m")
	out := plain(m.View())
	if got := strings.Join(strings.Fields(out), " "); !strings.Contains(got, "Merge ① first? · holidays unknown, feed failing [y]es [n]o") {
		t.Errorf("the question is cut:\n%s", out)
	}
	if n := strings.Count(out, "\n") + 1; n != 24 {
		t.Errorf("the board takes %d rows of 24", n)
	}
}

func TestCoalescedRunes(t *testing.T) {
	m, _ := fixture(t)
	first := m.cursor
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("jj")})
	ks := m.keys()
	if m.cursor == first || m.cursor != ks[2] {
		t.Fatalf("\"jj\" in one message should move twice: %q (keys %v)", m.cursor, ks)
	}
}

func TestRefusalsAndFlags(t *testing.T) {
	m, _ := fixture(t)
	m.cursor = "acme/runbooks#88"
	press(m, "m")
	if m.mode != modeNormal || !strings.Contains(m.msg, "posted in #team-reviews 6d ago") {
		t.Fatalf("unreviewed merge must be refused with the reason, msg=%q", m.msg)
	}
	before := m.view.Count().Flagged
	press(m, "f")
	if m.view.Count().Flagged != before-1 || !strings.Contains(m.msg, "until tomorrow") {
		t.Fatalf("f should clear the flag: %d→%d %q", before, m.view.Count().Flagged, m.msg)
	}
}

func TestRecallLayoutAndDrawer(t *testing.T) {
	m, _ := fixture(t)
	m.cursor = "acme/infra-config#318"
	press(m, "R")
	out := plain(m.View())
	for _, want := range []string{"PR · purpose", "topic", "Allow bigger uploads", "↳ you asked: \"bump the ingress body size",
		"pair ①● eng #318 → ②◇ prod #319", "· Merge-after trailer", "Bigger uploads on eng first."} {
		if !strings.Contains(out, want) {
			t.Errorf("recall missing %q\n%s", want, out)
		}
	}
	press(m, "s")
	if !strings.Contains(plain(m.View()), "sort: age") {
		t.Fatal("s should cycle the sort")
	}
}

func TestTopicAliasAndFilter(t *testing.T) {
	m, _ := fixture(t)
	m.cursor = "acme/infra-config#318"
	press(m, "t")
	for range []rune(m.view.TopicShort(m.view.Snap.PRs[0])) {
		press(m, "backspace")
	}
	press(m, "U", "p", "l", "o", "a", "d", "s", "enter")
	p, _ := m.selected()
	if got := m.view.TopicShort(p); got != "Uploads" {
		t.Fatalf("alias = %q", got)
	}
	press(m, "/", "r", "u", "n", "enter")
	if ks := m.keys(); len(ks) != 1 || ks[0] != "acme/runbooks#88" {
		t.Fatalf("filter keys = %v", ks)
	}
	press(m, "esc")
	if m.filter != "" {
		t.Fatal("esc should clear the filter")
	}
}

func TestMouseSelectAndFold(t *testing.T) {
	m, _ := fixture(t)
	m.View()
	target := -1
	for i, ln := range m.lines {
		if ln.key == "acme/api-gateway#1042" {
			target = i
		}
	}
	if target < 0 {
		t.Fatal("row not rendered")
	}
	m.Update(tea.MouseMsg{X: 5, Y: m.bodyTop + target - m.offset, Action: tea.MouseActionPress, Button: tea.MouseButtonLeft})
	if m.cursor != "acme/api-gateway#1042" {
		t.Fatalf("click selected %q", m.cursor)
	}
	for i, ln := range m.lines {
		if ln.group == "ABC-412" {
			m.Update(tea.MouseMsg{X: 0, Y: m.bodyTop + i - m.offset, Action: tea.MouseActionPress, Button: tea.MouseButtonLeft})
		}
	}
	if !m.collapsed["ABC-412"] || !strings.Contains(plain(m.View()), "▸ Allow bigger uploads") {
		t.Fatal("clicking a group header should fold it")
	}
}

func TestNarrowWidthStillRenders(t *testing.T) {
	m, _ := fixture(t)
	m.width, m.height = 60, 20
	out := plain(m.View())
	if !strings.Contains(out, "Allow bigger uploads") || !strings.Contains(out, "infra-config#318") {
		t.Fatalf("narrow layout lost content:\n%s", out)
	}
	for _, l := range strings.Split(out, "\n") {
		if w := len([]rune(l)); w > 80 {
			t.Errorf("line too wide (%d): %q", w, l)
		}
	}
}

func TestPurposeGroups(t *testing.T) {
	m, gh := fixture(t)
	add := func(p model.PR) {
		p.State, p.Mergeable, p.CI, p.LastCommitAt = "OPEN", "MERGEABLE", model.CIPass, now
		m.view.Snap.PRs = append(m.view.Snap.PRs, p)
		gh.prs[p.Key()] = p
	}
	add(model.PR{Repo: "acme/infra-live", Number: 7, Purpose: "aws provider bump  ", ReviewDecision: model.ReviewRequired})
	add(model.PR{Repo: "acme/dns", Number: 1, Purpose: "Move the MX records."})
	add(model.PR{Repo: "acme/dns", Number: 2, Purpose: "Then drop the old ones.", Body: "Merge-after: #1"})
	add(model.PR{Repo: "acme/misc", Number: 5, Title: "chore: tidy"})
	m.recompute()
	gs := m.groups()
	byTopic := map[string]group{}
	for _, g := range gs {
		byTopic[g.topic] = g
	}
	if g := byTopic["AWS provider bump"]; len(g.prs) != 2 {
		t.Errorf("same Purpose should share a group: %+v", g.prs)
	}
	if g := byTopic["Move the MX records."]; len(g.prs) != 2 {
		t.Errorf("a Merge-after chain stays in its first PR's Purpose group: %+v", g.prs)
	}
	if last := gs[len(gs)-1]; last.topic != "No ticket" || len(last.prs) != 1 {
		t.Errorf("No ticket group must come last with the PR without a Purpose: %+v", last)
	}
	if !strings.Contains(plain(m.View()), "▾ Move the MX records. no ticket") {
		t.Errorf("purpose header missing:\n%s", plain(m.View()))
	}
	m.cursor = "acme/dns#2"
	press(m, "t")
	m.input = []rune("MX")
	press(m, "enter")
	if p, _ := m.view.Snap.Find("acme/dns#1"); m.view.TopicShort(p) != "MX" {
		t.Errorf("t alias should cover the whole Purpose group, got %q", m.view.TopicShort(p))
	}
	p, _ := m.view.Snap.Find("acme/infra-live#7")
	if out := plain(strings.Join(m.why(p, 120, false), "\n")); strings.Contains(out, "why ") {
		t.Errorf("drawer repeats the Purpose already in the topic line:\n%s", out)
	}
}

func TestPlanMarkAndDrawer(t *testing.T) {
	m, _ := fixture(t)
	m.dk.Cfg.Deck.OpenCmd = []string{"true"}
	key := "acme/infra-config#318"
	for i := range m.view.Snap.PRs {
		if m.view.Snap.PRs[i].Key() == key {
			m.view.Snap.PRs[i].Plans = []model.Plan{
				{Workspace: "eng", Add: 1, Destroy: 2, URL: "https://github.example/c/1", Resources: []model.PlanResource{
					{Action: "-", Address: "aws_s3_bucket.old"}, {Action: "+", Address: `aws_s3_bucket.logs["eu"]`}, {Action: "-/+", Address: "aws_instance.web", Changes: []string{"ami: a -> b", "tags: changed", "type: t3 -> t4", "x: 1 -> 2"}},
				}},
				{Workspace: "modules/dns", Summary: "Plan generated.", URL: "https://github.example/c/2"},
			}
		}
	}
	m.cursor = key
	out := plain(m.View())
	for _, want := range []string{"Δ 2 ws merge", "Δ eng +1 ~0 -2", "Δ modules/dns Plan generated."} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q\n%s", want, out)
		}
	}
	if strings.Contains(out, "aws_s3_bucket.old") {
		t.Errorf("the board drawer lists resources only for the selected workspace\n%s", out)
	}
	press(m, "tab")
	out = plain(m.View())
	if i, j, k := strings.Index(out, `+   aws_s3_bucket.logs["eu"]`), strings.Index(out, "-/+ aws_instance.web"), strings.Index(out, "-   aws_s3_bucket.old"); i < 0 || !(i < j && j < k) {
		t.Fatalf("tab should list the workspace's resources grouped by action:\n%s", out)
	}
	if !strings.Contains(out, "ami: a -> b") || !strings.Contains(out, "type: t3 -> t4") || strings.Contains(out, "x: 1 -> 2") {
		t.Fatalf("changed attributes show under their resource, 3 at most:\n%s", out)
	}
	big := model.Plan{Workspace: "big"}
	for i := 0; i < 11; i++ {
		big.Resources = append(big.Resources, model.PlanResource{Action: "+", Address: fmt.Sprintf("r.n%d", i)})
	}
	if got := plain(strings.Join(planResources(big, 80), "\n")); !strings.Contains(got, "r.n7") || strings.Contains(got, "r.n8") || !strings.Contains(got, "+3 more") {
		t.Fatalf("resources must cap at 8:\n%s", got)
	}
	press(m, "tab")
	if !strings.Contains(plain(m.View()), "▸ Δ modules/dns") {
		t.Fatalf("tab should select the second plan line:\n%s", plain(m.View()))
	}
	press(m, "enter")
	if !strings.Contains(m.msg, "https://github.example/c/2") {
		t.Fatalf("enter should open the selected plan comment, msg=%q", m.msg)
	}
	press(m, "tab")
	press(m, "enter")
	if !strings.Contains(m.msg, "/pull/318") {
		t.Fatalf("after the last plan line enter opens the PR again, msg=%q", m.msg)
	}
}

func TestRerunShowsRerunningUntilNewRuns(t *testing.T) {
	m, gh := fixture(t)
	rerunEvery = 0
	t.Cleanup(func() { rerunEvery = 5 * time.Second })
	key := "acme/api-gateway#1042"
	m.cursor = key
	done := press(m, "r")()
	_, next := m.Update(done)
	if out := plain(m.View()); !strings.Contains(out, "⟳ CI rerun") || !strings.Contains(out, "⟳ CI rerunning") {
		t.Fatalf("a rerun PR still read as failed must show it is rerunning:\n%s", out)
	}
	press(m, "r")
	if !strings.Contains(m.msg, "already rerunning") {
		t.Fatalf("r twice must not rerun again, msg=%q", m.msg)
	}
	p := gh.prs[key]
	p.CI = model.CIRunning
	gh.prs[key] = p
	run(m, next)
	if m.rerunning[key] {
		t.Fatal("the rerunning mark must clear once the new runs appear")
	}
	if got, _ := m.view.Snap.Find(key); got.CI != model.CIRunning || !strings.Contains(plain(m.View()), "CI ◌") {
		t.Fatalf("the PR should now show running CI: %+v", got.CI)
	}
}

type fakeSlack struct{ posts []string }

func (f *fakeSlack) FirstPost(context.Context, string, string) (*time.Time, error) { return nil, nil }
func (f *fakeSlack) Post(_ context.Context, ch, text string) error {
	f.posts = append(f.posts, ch+": "+text)
	return nil
}

func TestPostReviewRequest(t *testing.T) {
	m, _ := fixture(t)
	fs := &fakeSlack{}
	m.dk.Slack = fs
	m.cursor = "acme/terraform-modules#203"
	press(m, "P")
	if m.mode != modeConfirm || m.plan.Kind != deck.PlanPost || !strings.Contains(m.plan.Message, "to #team-reviews?") {
		t.Fatalf("P must ask before posting: mode=%v plan=%+v", m.mode, m.plan)
	}
	run(m, press(m, "y"))
	if len(fs.posts) != 1 || fs.posts[0] != "#team-reviews: AWS provider bump https://github.example/acme/terraform-modules/pull/203" {
		t.Fatalf("posts = %v (msg %q)", fs.posts, m.msg)
	}
	m.cursor = "acme/runbooks#88"
	m.dk.Cfg.Deck.CopyCmd = []string{"true"}
	press(m, "P")
	if m.mode != modeNormal || len(fs.posts) != 1 || !strings.Contains(m.msg, "already posted") {
		t.Fatalf("an already posted PR must not be posted again: posts=%v msg=%q", fs.posts, m.msg)
	}
}

func TestReviewText(t *testing.T) {
	url := "https://github.com/acme/platform-infra/pull/1357"
	got := reviewText("[Example] Move staging workloads to the second region", "ABC-1408", "feat(abc-1408): monitor the staging cache cluster", url)
	if want := "[Example] Move staging workloads to the second region (ABC-1408): monitor the staging cache cluster " + url; got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
	if got := reviewText("Bump the AWS provider", "", "fix!: pin aws 5.x", url); got != "Bump the AWS provider: pin aws 5.x "+url {
		t.Fatalf("no ticket: %q", got)
	}
	title := "fix(abc-0000): run the example HA check and enforce zone spread on pods on staging-a"
	once := "run the example HA check and enforce zone spread on pods on staging-a " + url
	for _, topic := range []string{title, "run the example HA check and enforce zone spread on pods on staging-a", "example HA check"} {
		if got := reviewText(topic, "", title, url); got != once {
			t.Errorf("topic %q: got %q, want the text once", topic, got)
		}
	}
}

func TestFilterPurposeAliasAndSnooze(t *testing.T) {
	m, _ := fixture(t)
	m.dk.Cfg.Deck.RepoAliases = map[string]string{"GW": "api-gateway"}
	m.recompute()
	for f, want := range map[string]string{
		"1042": "acme/api-gateway#1042", "#1042": "acme/api-gateway#1042", "abc398": "acme/api-gateway#1042",
		"gw#": "acme/api-gateway#1042", "rotation steps": "acme/runbooks#88",
	} {
		m.filter = f
		if ks := m.keys(); len(ks) != 1 || ks[0] != want {
			t.Errorf("filter %q keys = %v, want %s", f, ks, want)
		}
	}
	m.filter = ""
	m.dk.Cfg.Deck.RepoIcons = map[string]string{"GW": "\ue69a"}
	m.recompute()
	out := plain(m.View())
	if !strings.Contains(out, "\ue69a  GW#1042") || !strings.Contains(out, "   runbooks#88") {
		t.Errorf("rows need the repo icon, or a blank of the same width:\n%s", out)
	}
	if !strings.Contains(out, "GW#1042") || !strings.Contains(out, "Write the rotation steps down.") {
		t.Errorf("rows need the repo alias and the purpose:\n%s", out)
	}
	m.cursor = "acme/runbooks#88"
	press(m, "z")
	for _, k := range m.keys() {
		if k == "acme/runbooks#88" {
			t.Fatal("z should hide the PR")
		}
	}
	press(m, "Z")
	m.cursor = "acme/runbooks#88"
	press(m, "z", "Z")
	if len(m.keys()) != 5 {
		t.Fatalf("z on a snoozed PR wakes it: keys = %v", m.keys())
	}
}

func TestNewHumanComments(t *testing.T) {
	m, _ := fixture(t)
	m.dk.Cfg.Deck.OpenCmd = []string{"true"}
	m.dk.Cfg.GitHub.IgnoreCommenters = append(m.dk.Cfg.GitHub.IgnoreCommenters, "example-bot")
	m.recompute()
	key := "acme/runbooks#88"
	for i := range m.view.Snap.PRs {
		if m.view.Snap.PRs[i].Key() == key {
			m.view.Snap.PRs[i].Comments = []model.Comment{
				{Author: "lee", Body: "lower burst to 20", Path: "main.tf", Line: 12, URL: "https://github.example/c/9", At: now.Add(-time.Hour)},
				{Author: "example-bot", Body: "deployed", URL: "https://github.example/c/8", At: now.Add(-2 * time.Hour)},
				{Author: "renovate[bot]", Body: "rebased deps", URL: "https://github.example/c/7", At: now.Add(-2 * time.Hour)},
				{Author: "dana", Body: "old one", URL: "https://github.example/c/6", At: now.Add(-72 * time.Hour)},
			}
		}
	}
	m.cursor = key
	out := plain(m.View())
	for _, want := range []string{"💬 1 ", "💬 1 new", "@lee main.tf:12 lower burst to 20"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q\n%s", want, out)
		}
	}
	for _, not := range []string{"deployed", "rebased deps", "old one"} {
		if strings.Contains(out, not) {
			t.Errorf("%q is a bot or older than the last push\n%s", not, out)
		}
	}
	if c := m.view.Count(); c.Commented != 1 {
		t.Fatalf("commented = %d", c.Commented)
	}
	press(m, "c")
	if !strings.Contains(m.msg, "https://github.example/c/9") {
		t.Fatalf("c should open the newest comment, msg=%q", m.msg)
	}
	if strings.Contains(plain(m.View()), "💬") {
		t.Fatal("opening the comment is a look: the mark must clear")
	}
}

func TestHelpShowsTheGuideAndScrolls(t *testing.T) {
	m, _ := fixture(t)
	m.height = 20
	press(m, "?")
	if out := plain(m.View()); !strings.Contains(out, "pr-deck guide") || strings.Contains(out, "FLOWS") {
		t.Fatalf("? shows the top of the guide:\n%s", out)
	}
	for i := 0; i < 60; i++ {
		press(m, "j")
	}
	if out := plain(m.View()); !strings.Contains(out, "prd tutorial") || m.mode != modeHelp {
		t.Fatalf("j scrolls to the end of the guide:\n%s", out)
	}
	press(m, "x")
	if m.mode != modeNormal {
		t.Fatal("any other key closes the guide")
	}
}

func TestViewDiffOpensAHerdrTab(t *testing.T) {
	m, _ := fixture(t)
	sock := filepath.Join(t.TempDir(), "h.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	got := make(chan map[string]any, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		var req map[string]any
		sc := bufio.NewScanner(conn)
		sc.Scan()
		json.Unmarshal(sc.Bytes(), &req)
		got <- req
		fmt.Fprintf(conn, "{\"id\":%q,\"result\":{}}\n", req["id"])
	}()
	m.dk.Cfg.Herdr.SocketPath = sock
	m.cursor = "acme/runbooks#88"
	if cmd := press(m, "v"); cmd != nil {
		t.Fatal("under herdr, v opens a tab, not a subprocess")
	}
	req := <-got
	params, _ := req["params"].(map[string]any)
	env, _ := params["env"].(map[string]any)
	if req["method"] != "plugin.pane.open" || params["entrypoint"] != "pr" || env["PRD_FOCUS"] != "https://github.example/acme/runbooks/pull/88" {
		t.Fatalf("herdr request = %v", req)
	}
	if !strings.Contains(m.msg, "herdr tab") {
		t.Fatalf("msg = %q", m.msg)
	}
}

func TestMergedRowIsStruckNotApproved(t *testing.T) {
	lipgloss.SetColorProfile(termenv.ANSI)
	defer lipgloss.SetColorProfile(termenv.Ascii)
	m, _ := fixture(t)
	for i := range m.view.Snap.PRs {
		if m.view.Snap.PRs[i].Number == 318 {
			m.view.Snap.PRs[i].State = "MERGED"
		}
	}
	m.cursor = "acme/runbooks#88"
	for _, layout := range []string{Board, Recall} {
		m.layout = layout
		m.View()
		for _, ln := range m.lines {
			if ln.key != "acme/infra-config#318" {
				continue
			}
			if txt := plain(ln.text); strings.Contains(txt, "approved") {
				t.Errorf("%s: merged PR shows approved: %q", layout, txt)
			}
			if !strings.Contains(ln.text, ";9m") && !strings.Contains(ln.text, "[9;") && !strings.Contains(ln.text, "[9m") {
				t.Errorf("%s: merged row not struck through: %q", layout, ln.text)
			}
		}
	}
	if got := plain(m.View()); !strings.Contains(got, "✓ merged") {
		t.Fatalf("merged mark missing:\n%s", got)
	}
}
