package deck

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// calendar is a holiday feed that can be broken and repaired.
type calendar struct {
	body string // "" answers HTTP 500
	hits int
}

const wed21Oct = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VEVENT\r\nSUMMARY:Team holiday\r\n" +
	"DTSTART;VALUE=DATE:20261021\r\nDTEND;VALUE=DATE:20261022\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"

// feedDeck is a deck whose only holidays come from c, with a movable clock. Prod
// #319 can merge, #320 waits on it and #321 is held until the evening.
func feedDeck(t *testing.T, c *calendar, now *time.Time) *Deck {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.hits++
		if c.body == "" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Write([]byte(c.body))
	}))
	t.Cleanup(srv.Close)
	gh := scenario()
	eng := gh.prs["acme/infra-config#318"]
	eng.State = "MERGED"
	gh.prs[eng.Key()] = eng
	for n, body := range map[int]string{320: "Merge-after: #319", 321: "Hold-until: 2026-10-20 19:00"} {
		p := gh.prs["acme/infra-config#319"]
		p.Number, p.Body, p.Branch, p.Title = n, body, "follow-up", "follow-up"
		gh.prs[p.Key()] = p
	}
	d := newDeck(t, gh, *now)
	d.HTTP, d.Now = srv.Client(), func() time.Time { return *now }
	d.Cfg.MergeWindows.Holidays = nil
	d.Cfg.MergeWindows.HolidaysICS = srv.URL + "/team.ics"
	return d
}

// With the feed down and never read, critical PRs can merge on a holiday: every
// place that leads to a merge must say so, without asking the feed each tick.
func TestFailingHolidayFeedIsReported(t *testing.T) {
	c, now := &calendar{}, tue0922
	d := feedDeck(t, c, &now)
	for i := 0; i < 5; i++ {
		if v := view(t, d, now); !strings.Contains(strings.Join(v.Snap.Errors, "\n"), "holidays: HTTP 500") {
			t.Fatalf("refresh %d does not report the feed: %v", i, v.Snap.Errors)
		}
		now = now.Add(time.Minute)
	}
	if c.hits != 1 {
		t.Errorf("a dead feed was read %d times in 5 minutes", c.hits)
	}
	v := view(t, d, now)
	prod := get(t, v, "acme/infra-config#319")
	if pl := v.PlanMerge(prod); pl.Kind != PlanMerge || !strings.Contains(pl.Message, "holidays unknown") {
		t.Errorf("the merge question hides the missing holidays: %+v", pl)
	}
	if got := v.Window().Describe(now); !strings.Contains(got, "holidays unknown") {
		t.Errorf("the window line hides the missing holidays: %q", got)
	}
	for key, kind := range map[string]string{"acme/infra-config#320": PlanSibling, "acme/infra-config#321": PlanSchedule} {
		if pl := v.PlanMerge(get(t, v, key)); pl.Kind != kind || strings.Count(pl.Message, "holidays unknown") != 1 {
			t.Errorf("the %s question hides the missing holidays: %s %q", kind, pl.Kind, pl.Message)
		}
	}
	if err := d.Schedule(prod, now); err != nil {
		t.Fatal(err)
	}
	ev, err := d.FireDue(context.Background(), v.Rules, now)
	if err != nil || len(ev) != 1 || !strings.Contains(ev[0].Body, "holidays unknown") {
		t.Errorf("the scheduled merge hides the missing holidays: %+v %v", ev, err)
	}

	c.body, now = wed21Oct, now.Add(20*time.Minute)
	v = view(t, d, now)
	if w := v.Window(); w.Open || !strings.HasPrefix(w.Reason, "eve of holiday") || w.Caution != "" {
		t.Errorf("repaired feed: %+v", w)
	}
	if got := strings.Join(v.Snap.Errors, "\n"); strings.Contains(got, "holidays") {
		t.Errorf("repaired feed still reported: %q", got)
	}
}

func TestFailingHolidayFeedKeepsTheLastList(t *testing.T) {
	c, now := &calendar{body: wed21Oct}, tue0922.AddDate(0, 0, -8)
	d := feedDeck(t, c, &now)
	view(t, d, now)
	c.body, now = "", tue0922
	w := view(t, d, now).Window()
	if w.Open || !strings.HasPrefix(w.Reason, "eve of holiday") || !strings.Contains(w.Caution, "8d old") {
		t.Errorf("after 8 days without the feed: %+v", w)
	}
	if got := d.HolidayReport(context.Background()); got != "FAILING (HTTP 500), 1 dates, read 8d ago" {
		t.Errorf("doctor says %q", got)
	}

	// Another feed that never worked: its holidays are unknown, the old dates still block.
	d.Cfg.MergeWindows.HolidaysICS += "?v=2"
	if w := view(t, d, now).Window(); w.Open || !strings.Contains(w.Caution, "holidays unknown") {
		t.Errorf("a new link that fails: %+v", w)
	}
}
