package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDefaultsAreNeutral(t *testing.T) {
	c := Default()
	if c.Review.Channel != "" || c.Jira.BaseURL != "" || len(c.MergeWindows.Days) != 0 || c.ProductionLabel != "" {
		t.Fatalf("defaults must not name any organisation: %+v", c)
	}
	if c.Review.RemindAfter.Duration != 5*time.Hour || c.MergeWindows.RemindBefore.Duration != 10*time.Minute {
		t.Fatalf("approved defaults: remind_after=%v remind_before=%v", c.Review.RemindAfter, c.MergeWindows.RemindBefore)
	}
	if c.MergeWindows.OutsideWindow != "schedule" || c.MergeWindows.MissedWindow != "next_window" || !c.ProductionLabelIsCritical {
		t.Fatalf("approved scheduling defaults changed: %+v", c.MergeWindows)
	}
}

func TestExampleConfigLoads(t *testing.T) {
	c, err := Load(filepath.Join("..", "..", "docs", "config.example.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if c.Review.Channel == "" || len(c.MergeWindows.Slots) != 2 || c.Review.RemindAfter.Duration != 5*time.Hour {
		t.Fatalf("example config: %+v", c)
	}
	if u := c.Unknown(); len(u) != 0 {
		t.Fatalf("the example documents keys that do nothing: %v", u)
	}
	sel := strings.Join(c.CriticalSelectors(), ",")
	if !strings.Contains(sel, "label:"+c.ProductionLabel) {
		t.Fatalf("production label should count as critical: %s", sel)
	}
}

func TestValidation(t *testing.T) {
	p := filepath.Join(t.TempDir(), "c.toml")
	os.WriteFile(p, []byte("[merge_windows]\noutside_window = \"later\"\n"), 0o600)
	if _, err := Load(p); err == nil {
		t.Fatal("bad outside_window must fail")
	}
	os.WriteFile(p, []byte("[github]\nmerge_method = \"octopus\"\n"), 0o600)
	if _, err := Load(p); err == nil {
		t.Fatal("bad merge_method must fail")
	}
}

// A typo must be reported, and one that could switch the merge windows off must
// stop pr-deck: critical PRs could otherwise merge at any time.
func TestUnknownKeys(t *testing.T) {
	const windows = "[merge_windows]\ndays = [\"mon\"]\nslots = [\"08:00-10:00\"]\n"
	for _, tc := range []struct{ name, toml, stops, warns string }{
		{"misspelled windows table", "[merge_window]\ndays = [\"mon\"]\nslots = [\"08:00-10:00\"]\n", "merge_window: unknown key (did you mean merge_windows?)", ""},
		{"windows table by another name", "[windows]\ndays = [\"mon\"]\n", "windows: unknown key (did you mean merge_windows?)", ""},
		{"windows header forgotten", "[review]\nchannel = \"#r\"\ndays = [\"mon\"]\n", "review.days: unknown key (did you mean merge_windows.days?)", ""},
		{"unknown windows setting", "[merge_windows]\nweekdays = [\"mon\"]\n", "merge_windows.weekdays: unknown key", ""},
		{"production label", "production_lable = \"prod-change\"\n" + windows, "production_lable: unknown key (did you mean production_label?)", ""},
		{"production label without windows", "production_lable = \"prod-change\"\n", "", "production_lable: unknown key (did you mean production_label?)"},
		{"production label switch", "production_label_critical = true\n" + windows, "production_label_critical: unknown key (did you mean production_label_is_critical?)", ""},
		{"production label switch without windows", "production_label_critical = true\n", "", "production_label_critical: unknown key (did you mean production_label_is_critical?)"},
		{"environments", "env = [\"staging\", \"live\"]\n" + windows, "env: unknown key (did you mean envs?)", ""},
		{"environments without windows", "env = [\"staging\", \"live\"]\n", "", "env: unknown key (did you mean envs?)"},
		{"misspelled channel", "[review]\nchanel = \"#r\"\n", "", "review.chanel: unknown key (did you mean review.channel?)"},
		{"unknown table", "[slack]\ntoken_env = \"T\"\n", "", "slack: unknown key"},
		{"any case and free-form names", "[Review]\nChannel = \"#r\"\n[deck.repo_aliases]\nINFRA = \"infrastructure\"\n", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "c.toml")
			if err := os.WriteFile(p, []byte(tc.toml), 0o600); err != nil {
				t.Fatal(err)
			}
			c, err := Load(p)
			if tc.stops == "" && err != nil || tc.stops != "" && (err == nil || !strings.Contains(err.Error(), tc.stops)) {
				t.Errorf("Load error = %v, want %q", err, tc.stops)
			}
			if got := strings.Join(c.Unknown(), "\n"); got != tc.warns {
				t.Errorf("Unknown = %q, want %q", got, tc.warns)
			}
		})
	}
}

func TestSecretPrefersEnvAndNeverConfig(t *testing.T) {
	t.Setenv("PRD_TEST_TOKEN", " abc ")
	if got := Secret([]string{"PRD_TEST_UNSET", "PRD_TEST_TOKEN"}, []string{"echo", "cmd"}); got != "abc" {
		t.Fatalf("env first: %q", got)
	}
	if got := Secret([]string{"PRD_TEST_UNSET"}, []string{"echo", "from-cmd"}); got != "from-cmd" {
		t.Fatalf("cmd fallback: %q", got)
	}
	if got := Secret(nil, nil); got != "" {
		t.Fatalf("nothing configured: %q", got)
	}
}

func TestDurationDays(t *testing.T) {
	var d Duration
	if err := d.UnmarshalText([]byte("14d")); err != nil || d.Duration != 14*24*time.Hour {
		t.Fatalf("14d = %v, %v", d.Duration, err)
	}
	if err := d.UnmarshalText([]byte("90m")); err != nil || d.Duration != 90*time.Minute {
		t.Fatalf("90m = %v, %v", d.Duration, err)
	}
	if Default().Deck.StaleAfter.Duration != 14*24*time.Hour {
		t.Fatal("stale_after defaults to 14d")
	}
}
