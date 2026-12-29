// Package deck is pr-deck's core: it builds a snapshot from GitHub, Jira,
// Slack and agent transcripts, derives each PR's state, and plans merges
// under the pair-order and merge-window guards.
package deck

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime/debug"
	"sort"
	"sync"
	"time"

	"github.com/simlf/pr-deck/internal/cache"
	"github.com/simlf/pr-deck/internal/config"
	"github.com/simlf/pr-deck/internal/model"
	"github.com/simlf/pr-deck/internal/pairs"
	"github.com/simlf/pr-deck/internal/review"
	"github.com/simlf/pr-deck/internal/sources/github"
	"github.com/simlf/pr-deck/internal/sources/ics"
	"github.com/simlf/pr-deck/internal/sources/jira"
	"github.com/simlf/pr-deck/internal/sources/slack"
	"github.com/simlf/pr-deck/internal/sources/transcript"
	"github.com/simlf/pr-deck/internal/state"
	"github.com/simlf/pr-deck/internal/ticket"
	"github.com/simlf/pr-deck/internal/trailer"
	"github.com/simlf/pr-deck/internal/window"
)

// Deck wires sources, state and rules together.
type Deck struct {
	Cfg   config.Config
	GH    github.API
	Jira  jira.API  // nil when Jira is not configured
	Slack slack.API // nil when review tracking is off
	HTTP  *http.Client
	Store state.Store
	Now   func() time.Time
	// Build stamps the snapshot; a cache written by another build is not reused.
	Build string
}

// Build identifies this binary: module version plus VCS revision.
func Build() string {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return "dev"
	}
	b := bi.Main.Version
	for _, s := range bi.Settings {
		switch {
		case s.Key == "vcs.revision":
			b += " " + s.Value
		case s.Key == "vcs.modified" && s.Value == "true":
			b += "+dirty"
		}
	}
	return b
}

// New builds a Deck with real clients from cfg. Missing optional sources
// (Jira, Slack) are left nil and simply produce less enrichment.
func New(cfg config.Config) *Deck {
	httpc := &http.Client{Timeout: 20 * time.Second}
	d := &Deck{Cfg: cfg, HTTP: httpc, Store: state.Store{Dir: cfg.Deck.StateDir}, Now: time.Now, Build: Build()}
	d.GH = github.New(httpc, cfg.GitHub.APIURL, config.Secret(cfg.GitHub.TokenEnv, cfg.GitHub.TokenCmd), cfg.GitHub.Query)
	if cfg.Jira.BaseURL != "" {
		d.Jira = &jira.Client{HTTP: httpc, BaseURL: cfg.Jira.BaseURL, Email: cfg.Jira.Email,
			Token: config.Secret([]string{cfg.Jira.TokenEnv}, cfg.Jira.TokenCmd)}
	}
	if cfg.Review.Channel != "" {
		if tok := config.Secret([]string{cfg.Review.TokenEnv}, cfg.Review.TokenCmd); tok != "" {
			d.Slack = &slack.Client{HTTP: httpc, APIURL: cfg.Review.APIURL, Token: tok}
		}
	}
	return d
}

// SnapshotPath is where the cached snapshot lives.
func (d *Deck) SnapshotPath() string { return cache.SnapshotPath(d.Cfg.Deck.CacheDir) }

// Cached returns the last snapshot (ok=false when none yet).
func (d *Deck) Cached() (model.Snapshot, bool) {
	s, ok, _ := cache.Load(d.SnapshotPath())
	return s, ok
}

// Refresh rebuilds the snapshot from every source and caches it. Source
// failures are recorded in Snapshot.Errors; only a GitHub failure is fatal.
func (d *Deck) Refresh(ctx context.Context) (model.Snapshot, error) {
	now := d.Now()
	prev, _ := d.Cached()
	if prev.Build != d.Build {
		prev = model.Snapshot{}
		_ = os.Remove(d.whyPath())
	}
	st, err := d.Store.Load()
	if err != nil {
		return model.Snapshot{}, fmt.Errorf("state: %w", err)
	}
	open, err := d.GH.SearchOpen(ctx)
	if err != nil {
		d.markOffline(now)
		return model.Snapshot{}, err
	}
	snap := model.Snapshot{At: now, Build: d.Build}
	for i := range open {
		d.enrichBasic(&open[i])
	}
	slow, cancel := context.WithTimeout(ctx, slowBudget)
	defer cancel()
	// Fetch PRs referenced by Merge-after or manual pairs (often merged).
	missing := pairs.ReferencedMissing(open, st.Pairs)
	sibs := make([]*model.PR, len(missing))
	var mu sync.Mutex
	each(len(missing), func(i int) {
		repo, n, ok := splitKey(missing[i])
		if !ok {
			return
		}
		sib, err := d.GH.Get(slow, repo, n)
		if err != nil {
			mu.Lock()
			snap.Errors = append(snap.Errors, fmt.Sprintf("sibling %s: %v", missing[i], err))
			mu.Unlock()
			return
		}
		d.enrichBasic(&sib)
		sib.Sibling = true
		sibs[i] = &sib
	})
	for _, s := range sibs {
		if s != nil {
			open = append(open, *s)
		}
	}
	snap.Errors = append(snap.Errors, d.enrichTickets(ctx, open, prev, now)...)
	snap.Errors = append(snap.Errors, d.enrichWhy(open)...)
	snap.Errors = append(snap.Errors, d.enrichPosted(ctx, open, prev, now)...)
	snap.Errors = append(snap.Errors, d.enrichPlans(slow, open, prev, now)...)
	if hc := d.loadHolidays(ctx, holidayRetry); hc.Err != "" {
		snap.Errors = append(snap.Errors, "holidays: "+hc.Err)
	}
	pairs.Link(open, d.Cfg.Envs, st.Pairs)
	sort.SliceStable(open, func(i, j int) bool { return open[i].Key() < open[j].Key() })
	snap.PRs = open
	err = cache.Update(d.SnapshotPath(), func(cur model.Snapshot, ok bool) (model.Snapshot, bool) {
		if ok && cur.Build == snap.Build && cur.At.After(snap.At) {
			return cur, false // a refresh that started later already saved
		}
		for i := range snap.PRs {
			// A post recorded while this refresh ran (PostReview) never changes.
			if old, found := cur.Find(snap.PRs[i].Key()); found && old.Posted != nil && snap.PRs[i].Posted == nil {
				snap.PRs[i].Posted, snap.PRs[i].PostedKnown, snap.PRs[i].PostedChecked = old.Posted, true, old.PostedChecked
			}
		}
		return snap, true
	})
	if err != nil {
		snap.Errors = append(snap.Errors, "cache: "+err.Error())
	}
	return snap, nil
}

// slowBudget caps the per-PR GitHub calls (siblings, plans) of one refresh.
const slowBudget = 45 * time.Second

// workers is how many per-PR GitHub calls run at once.
const workers = 4

// each runs fn(0..n-1) on a small worker pool.
func each(n int, fn func(i int)) {
	jobs := make(chan int)
	var wg sync.WaitGroup
	for w := 0; w < min(workers, n); w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				fn(i)
			}
		}()
	}
	for i := 0; i < n; i++ {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
}

// markOffline stamps the cached snapshot with when refreshes started failing.
func (d *Deck) markOffline(now time.Time) {
	_ = cache.Update(d.SnapshotPath(), func(snap model.Snapshot, ok bool) (model.Snapshot, bool) {
		if !ok || !snap.OfflineSince.IsZero() {
			return snap, false
		}
		snap.OfflineSince = now
		return snap, true
	})
}

// RefreshPR re-reads key's CI from GitHub and writes it into the cached
// snapshot, for a quick look without a full refresh.
func (d *Deck) RefreshPR(ctx context.Context, key string) (model.PR, error) {
	repo, n, ok := splitKey(key)
	if !ok {
		return model.PR{}, fmt.Errorf("bad PR key %q", key)
	}
	fresh, err := d.GH.Get(ctx, repo, n)
	if err != nil {
		return model.PR{}, err
	}
	return fresh, cache.Update(d.SnapshotPath(), func(snap model.Snapshot, ok bool) (model.Snapshot, bool) {
		for i := range snap.PRs {
			if snap.PRs[i].Key() == key {
				snap.PRs[i].CI, snap.PRs[i].FailedRuns = fresh.CI, fresh.FailedRuns
				if snap.PRs[i].HeadSHA != fresh.HeadSHA {
					// The approval and mergeability here are the old commit's: no
					// merge until a full refresh reads them for the new one.
					snap.PRs[i].HeadSHA = ""
				}
			}
		}
		return snap, ok
	})
}

func (d *Deck) enrichBasic(p *model.PR) {
	p.Ticket = ticket.Extract(d.Cfg.Jira.Projects, p.Branch, p.Title, p.Body)
	p.Env = pairs.DetectEnv(d.Cfg.Envs, p.Branch, p.Title, p.Labels)
	p.Purpose = trailer.Purpose(p.Body)
	p.TopicLine = trailer.Topic(p.Body)
	p.HoldUntil, p.HoldReason, p.Held = trailer.Hold(p.Body)
}

// Re-ask Jira and Slack at most this often; GitHub is asked every refresh.
const (
	ticketTTL = 15 * time.Minute
	postedTTL = 10 * time.Minute
	plansTTL  = 5 * time.Minute
)

func (d *Deck) enrichTickets(ctx context.Context, prs []model.PR, prev model.Snapshot, now time.Time) []string {
	known := map[string]model.PR{}
	for _, p := range prev.PRs {
		if p.Ticket != "" && p.Topic != "" {
			known[p.Ticket] = p
		}
	}
	type info struct {
		topic, status, url string
		fetched            time.Time
	}
	got := map[string]info{}
	var errs []string
	for _, p := range prs {
		if p.Ticket == "" {
			continue
		}
		if _, done := got[p.Ticket]; done {
			continue
		}
		if d.Jira == nil {
			got[p.Ticket] = info{}
			continue
		}
		k, haveOld := known[p.Ticket]
		if haveOld && now.Sub(k.TicketFetched) < ticketTTL {
			got[p.Ticket] = info{k.Topic, k.TicketStatus, k.TicketURL, k.TicketFetched}
			continue
		}
		t, err := d.Jira.Get(ctx, p.Ticket)
		if err != nil {
			errs = append(errs, "jira: "+err.Error())
			if haveOld { // keep the last good topic
				got[p.Ticket] = info{k.Topic, k.TicketStatus, k.TicketURL, k.TicketFetched}
			} else {
				got[p.Ticket] = info{url: d.Jira.BrowseURL(p.Ticket)}
			}
			continue
		}
		got[p.Ticket] = info{t.Summary, t.Status, d.Jira.BrowseURL(p.Ticket), now}
	}
	for i := range prs {
		if in, ok := got[prs[i].Ticket]; ok {
			prs[i].Topic, prs[i].TicketStatus, prs[i].TicketURL, prs[i].TicketFetched = in.topic, in.status, in.url, in.fetched
		}
	}
	return dedupe(errs)
}

func (d *Deck) whyPath() string { return filepath.Join(d.Cfg.Deck.CacheDir, "why.json") }

func (d *Deck) enrichWhy(prs []model.PR) []string {
	path := d.whyPath()
	ix := transcript.Load(path)
	if _, err := os.Stat(d.Cfg.Why.TranscriptsDir); err == nil {
		changed, err := ix.Scan(d.Cfg.Why.TranscriptsDir, d.Cfg.GitHub.WebHost)
		if err != nil {
			return []string{"transcripts: " + err.Error()}
		}
		if changed {
			if err := ix.Save(path); err != nil {
				return []string{"transcripts: " + err.Error()}
			}
		}
	}
	for i := range prs {
		if w, ok := ix.Lookup(prs[i].Key()); ok {
			w := w
			prs[i].Why = &w
		}
	}
	return nil
}

func (d *Deck) enrichPosted(ctx context.Context, prs []model.PR, prev model.Snapshot, now time.Time) []string {
	if d.Slack == nil || d.Cfg.Review.Channel == "" {
		return nil
	}
	var errs []string
	for i := range prs {
		p := &prs[i]
		if p.Merged() || p.Sibling || p.ReviewDecision == model.ReviewApproved || (p.Draft && d.Cfg.Review.SkipDrafts) {
			continue
		}
		if old, ok := prev.Find(p.Key()); ok && old.PostedKnown {
			if old.Posted != nil || now.Sub(old.PostedChecked) < postedTTL {
				// The first post never changes; "not posted" is re-checked
				// every postedTTL.
				p.Posted, p.PostedKnown, p.PostedChecked = old.Posted, true, old.PostedChecked
				continue
			}
		}
		at, err := d.Slack.FirstPost(ctx, d.Cfg.Review.Channel, p.URL)
		if err != nil {
			errs = append(errs, "slack: "+err.Error())
			continue
		}
		p.Posted, p.PostedKnown, p.PostedChecked = at, true, now
	}
	return dedupe(errs)
}

// enrichPlans re-reads plan comments when the PR changed or plansTTL passed.
func (d *Deck) enrichPlans(ctx context.Context, prs []model.PR, prev model.Snapshot, now time.Time) []string {
	var errs []string
	var mu sync.Mutex
	each(len(prs), func(i int) {
		p := &prs[i]
		if p.Merged() || p.Sibling {
			return
		}
		old, had := prev.Find(p.Key())
		if had && old.UpdatedAt.Equal(p.UpdatedAt) && now.Sub(old.PlansChecked) < plansTTL {
			p.Plans, p.PlansChecked = old.Plans, old.PlansChecked
			return
		}
		pl, err := d.GH.Plans(ctx, *p)
		if err != nil {
			if had { // keep the last plans until a fetch works
				p.Plans, p.PlansChecked = old.Plans, old.PlansChecked
			}
			mu.Lock()
			errs = append(errs, "plans: "+err.Error())
			mu.Unlock()
			return
		}
		p.Plans, p.PlansChecked = pl, now
	})
	return dedupe(errs)
}

func dedupe(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func splitKey(key string) (string, int, bool) {
	for i := len(key) - 1; i >= 0; i-- {
		if key[i] == '#' {
			var n int
			if _, err := fmt.Sscanf(key[i+1:], "%d", &n); err != nil {
				return "", 0, false
			}
			return key[:i], n, true
		}
	}
	return "", 0, false
}

// Holiday feed timing. A failed read is retried less often than a tick, so a
// dead link does not hold up every refresh.
const (
	holidayTTL     = 24 * time.Hour
	holidayRetry   = 15 * time.Minute
	holidayTimeout = 10 * time.Second
	// holidayOld is when a list that can no longer be refreshed gets a caution.
	holidayOld = 7 * 24 * time.Hour
)

// holidayCache is the last good holiday list, and how the last read failed.
type holidayCache struct {
	Source    string    `json:"source"`
	Fetched   time.Time `json:"fetched"` // zero until Source was read once
	Dates     []string  `json:"dates"`
	Attempted time.Time `json:"attempted"`
	Err       string    `json:"err,omitempty"` // "" once a read works again
}

// Rules compiles the merge-window rules, reading the holiday feed first when
// it is due.
func (d *Deck) Rules(ctx context.Context) (window.Rules, error) {
	return d.compile(d.loadHolidays(ctx, holidayRetry))
}

// RulesCached compiles the rules from cached holidays only, never touching
// the network (for the tmux strip, which runs every few seconds).
func (d *Deck) RulesCached() (window.Rules, error) {
	return d.compile(d.cachedHolidays())
}

func (d *Deck) compile(hc holidayCache) (window.Rules, error) {
	r, err := window.Compile(d.Cfg.MergeWindows, hc.Dates)
	if src := d.Cfg.MergeWindows.HolidaysICS; src != "" && (r.BlockHol || r.BlockHolEve) {
		switch age := d.Now().Sub(hc.Fetched); {
		case hc.Source != src:
			r.Caution = "holidays not read yet"
		case hc.Fetched.IsZero():
			r.Caution = "holidays unknown, feed failing"
		case hc.Err != "" && age >= holidayOld:
			r.Caution = "holidays " + review.Age(age) + " old, feed failing"
		}
	}
	return r, err
}

// HolidayReport reads the holiday feed now if it is failing or due, and says
// how that went. "" when no feed is configured.
func (d *Deck) HolidayReport(ctx context.Context) string {
	if d.Cfg.MergeWindows.HolidaysICS == "" {
		return ""
	}
	hc := d.loadHolidays(ctx, 0)
	list := "never read"
	if !hc.Fetched.IsZero() {
		list = fmt.Sprintf("%d dates, read %s ago", len(hc.Dates), review.Age(d.Now().Sub(hc.Fetched)))
	}
	if hc.Err != "" {
		return "FAILING (" + hc.Err + "), " + list
	}
	return list
}

func (d *Deck) holidayPath() string { return filepath.Join(d.Cfg.Deck.CacheDir, "holidays.json") }

func (d *Deck) cachedHolidays() holidayCache {
	var hc holidayCache
	if b, err := os.ReadFile(d.holidayPath()); err == nil {
		_ = json.Unmarshal(b, &hc)
	}
	return hc
}

// loadHolidays returns the cached list, after reading the feed when the list
// is due or its last read failed at least retry ago.
func (d *Deck) loadHolidays(ctx context.Context, retry time.Duration) holidayCache {
	src := d.Cfg.MergeWindows.HolidaysICS
	if src == "" {
		return holidayCache{}
	}
	now := d.Now()
	fresh := func(hc holidayCache) bool {
		if hc.Err != "" {
			return hc.Source == src && now.Sub(hc.Attempted) < retry
		}
		return hc.Source == src && now.Sub(hc.Fetched) < holidayTTL
	}
	hc := d.cachedHolidays()
	if fresh(hc) {
		return hc
	}
	readCtx, cancel := context.WithTimeout(ctx, holidayTimeout)
	defer cancel()
	dates, err := ics.Load(readCtx, d.HTTP, src)
	switch {
	case err == nil:
		hc = holidayCache{Source: src, Fetched: now, Dates: dates}
	case ctx.Err() != nil:
		return hc // pr-deck is stopping or out of time: the feed is not at fault
	default:
		if hc = d.cachedHolidays(); hc.Err == "" && fresh(hc) {
			return hc // the daemon or a board read it meanwhile
		}
		if hc.Source != src {
			hc.Fetched = time.Time{} // the dates kept are another feed's
		}
		hc.Source, hc.Attempted, hc.Err = src, now, err.Error()
	}
	if b, err := json.Marshal(hc); err == nil {
		_ = cache.WriteFile(d.holidayPath(), b)
	}
	return hc
}
