package main

import (
	"encoding/json"
	"errors"
	"flag"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/simlf/pr-deck/internal/config"
	"github.com/simlf/pr-deck/internal/deck"
	"github.com/simlf/pr-deck/internal/model"
	"github.com/simlf/pr-deck/internal/pairs"
)

// Exit codes of prd status.
const (
	exitError    = 1
	exitNotFound = 3
)

type exitCode int

func (e exitCode) Error() string { return "prd status: exit " + strconv.Itoa(int(e)) }

type statusChecks struct {
	Status string   `json:"status"`
	Failed []string `json:"failed,omitempty"`
}

type statusReview struct {
	Decision string `json:"decision"`
	Reviewer string `json:"reviewer,omitempty"`
}

type statusErr struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// statusOut is one line of prd status output: either a PR or an error.
type statusOut struct {
	Input        string        `json:"input"`
	Key          string        `json:"key,omitempty"`
	URL          string        `json:"url,omitempty"`
	Title        string        `json:"title,omitempty"`
	State        string        `json:"state,omitempty"`
	GitHubState  string        `json:"github_state,omitempty"`
	Draft        *bool         `json:"draft,omitempty"`
	Mergeable    string        `json:"mergeable,omitempty"`
	Checks       *statusChecks `json:"checks,omitempty"`
	Review       *statusReview `json:"review,omitempty"`
	Purpose      string        `json:"purpose,omitempty"`
	MergeAfter   []string      `json:"merge_after,omitempty"`
	SnapshotAt   *time.Time    `json:"snapshot_at,omitempty"`
	SnapshotAgeS *int64        `json:"snapshot_age_s,omitempty"`
	Error        *statusErr    `json:"error,omitempty"`
}

var prRefRe = regexp.MustCompile(`^([\w.-]+/[\w.-]+)#(\d+)$`)

// prKey turns a PR URL or owner/repo#N into a snapshot key.
func prKey(in string) (string, bool) {
	if m := prRefRe.FindStringSubmatch(in); m != nil {
		return in, true
	}
	if m := prURLRe.FindStringSubmatch(in); m != nil {
		n, _ := strconv.Atoi(m[2])
		return model.Key(m[1], n), true
	}
	return "", false
}

// runStatus prints one JSON object per input from the cached snapshot, never
// the network. Exit 0 all found, 3 some not found, 1 any error.
func runStatus(cfg config.Config, args []string, w io.Writer) error {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.Bool("json", true, "accepted for clarity: output is always JSON lines")
	if err := fs.Parse(args); err != nil {
		return err
	}
	enc := json.NewEncoder(w)
	inputs := fs.Args()
	fail := func(in, code, msg string) statusOut {
		return statusOut{Input: in, Error: &statusErr{Code: code, Message: msg}}
	}
	if len(inputs) == 0 {
		enc.Encode(fail("", "usage", "prd status [--json] <PR URL | owner/repo#N>..."))
		return exitCode(exitError)
	}
	d := deck.New(cfg)
	snap, ok := d.Cached()
	if !ok {
		for _, in := range inputs {
			enc.Encode(fail(in, "no_data", "no snapshot yet (run prd daemon or prd refresh)"))
		}
		return exitCode(exitError)
	}
	st, _ := d.Store.Load()
	rules, err := d.RulesCached()
	if err != nil {
		enc.Encode(fail("", "error", err.Error()))
		return exitCode(exitError)
	}
	pairs.Link(snap.PRs, cfg.Envs, st.Pairs)
	now := time.Now()
	v := deck.View{Snap: snap, State: st, Rules: rules, Cfg: cfg, Now: now}
	code := 0
	for _, in := range inputs {
		in = strings.TrimSpace(in)
		key, ok := prKey(in)
		if !ok {
			enc.Encode(fail(in, "bad_input", "not a PR URL or owner/repo#N"))
			code = exitError
			continue
		}
		p, found := snap.Find(key)
		if !found {
			enc.Encode(fail(in, "not_found", key+" is not in the deck"))
			if code == 0 {
				code = exitNotFound
			}
			continue
		}
		age := int64(now.Sub(snap.At).Seconds())
		o := statusOut{Input: in, Key: key, URL: p.URL, Title: p.Title, State: v.StateOf(p), GitHubState: p.State,
			Draft: &p.Draft, Mergeable: p.Mergeable, Purpose: p.Purpose, SnapshotAt: &snap.At, SnapshotAgeS: &age,
			Checks: &statusChecks{Status: p.CI, Failed: p.FailedJobs},
			Review: &statusReview{Decision: p.ReviewDecision, Reviewer: p.Reviewer}}
		if p.Pair != nil {
			if p.Pair.After != "" {
				o.MergeAfter = append(o.MergeAfter, p.Pair.After)
			}
			o.MergeAfter = append(o.MergeAfter, p.Pair.Also...)
		}
		enc.Encode(o)
	}
	if code != 0 {
		return exitCode(code)
	}
	return nil
}

func exitOf(err error) (int, bool) {
	var c exitCode
	if errors.As(err, &c) {
		return int(c), true
	}
	return 0, false
}
