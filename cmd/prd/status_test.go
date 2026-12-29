package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/simlf/pr-deck/internal/cache"
	"github.com/simlf/pr-deck/internal/model"
)

func statusEnv(t *testing.T, withSnap bool) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	os.WriteFile(cfgPath, []byte(`
envs = ["eng", "prod"]
[deck]
state_dir = "`+filepath.Join(dir, "state")+`"
cache_dir = "`+filepath.Join(dir, "cache")+`"
[github]
token_env = ["PRD_TEST_NO_SUCH_TOKEN"]
token_cmd = []
`), 0o600)
	t.Setenv("PRD_CONFIG", cfgPath)
	if !withSnap {
		return
	}
	snap := model.Snapshot{At: time.Now().Add(-time.Minute), PRs: []model.PR{
		{Repo: "acme/x", Number: 1, URL: "https://github.com/acme/x/pull/1", Title: "Do it", State: "OPEN", CI: model.CIPass,
			Mergeable: "MERGEABLE", ReviewDecision: model.ReviewApproved, Reviewer: "bob", LastCommitAt: time.Now(), Purpose: "Do the thing",
			Body: "Merge-after: #2"},
		{Repo: "acme/x", Number: 2, URL: "https://github.com/acme/x/pull/2", Title: "First", State: "OPEN", CI: model.CIFail,
			FailedJobs: []string{"lint"}, ReviewDecision: model.ReviewRequired, LastCommitAt: time.Now()},
	}}
	if err := cache.Save(cache.SnapshotPath(filepath.Join(dir, "cache")), snap); err != nil {
		t.Fatal(err)
	}
}

func runStatusLines(t *testing.T, args ...string) ([]statusOut, int) {
	t.Helper()
	var out, errb bytes.Buffer
	err := run(append([]string{"status", "--json"}, args...), &out, &errb)
	code := 0
	if err != nil {
		c, ok := exitOf(err)
		if !ok {
			t.Fatalf("unexpected error %v", err)
		}
		code = c
	}
	var res []statusOut
	for _, l := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		var o statusOut
		if err := json.Unmarshal([]byte(l), &o); err != nil {
			t.Fatalf("bad JSON line %q: %v", l, err)
		}
		res = append(res, o)
	}
	return res, code
}

func TestStatusFromCache(t *testing.T) {
	statusEnv(t, true)
	res, code := runStatusLines(t, "https://github.com/acme/x/pull/1", "acme/x#2")
	if code != 0 || len(res) != 2 {
		t.Fatalf("code=%d res=%v", code, res)
	}
	a, b := res[0], res[1]
	if a.State != "waiting" || a.Checks.Status != "pass" || a.Review.Decision != "APPROVED" || a.Purpose != "Do the thing" ||
		a.Draft == nil || *a.Draft || a.Mergeable != "MERGEABLE" || len(a.MergeAfter) != 1 || a.MergeAfter[0] != "acme/x#2" {
		t.Errorf("pr 1 = %+v", a)
	}
	if b.State != "fail" || len(b.Checks.Failed) != 1 || b.Checks.Failed[0] != "lint" {
		t.Errorf("pr 2 = %+v", b)
	}
}

func TestStatusExitCodes(t *testing.T) {
	statusEnv(t, true)
	res, code := runStatusLines(t, "acme/x#1", "acme/x#99")
	if code != exitNotFound || res[0].Error != nil || res[1].Error == nil || res[1].Error.Code != "not_found" {
		t.Errorf("not found: code=%d res=%+v", code, res)
	}
	res, code = runStatusLines(t, "nonsense")
	if code != exitError || res[0].Error.Code != "bad_input" {
		t.Errorf("bad input: code=%d res=%+v", code, res)
	}
	statusEnv(t, false)
	res, code = runStatusLines(t, "acme/x#1")
	if code != exitError || res[0].Error.Code != "no_data" {
		t.Errorf("no snapshot: code=%d res=%+v", code, res)
	}
}
