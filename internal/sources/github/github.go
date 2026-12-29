// Package github reads PR state from the GitHub GraphQL API and performs the
// few writes pr-deck allows: merge and rerun of failed CI jobs. It also reads
// the terraform plan comments dflook/terraform-github-actions posts.
package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/simlf/pr-deck/internal/model"
)

// API is what the rest of pr-deck needs from GitHub. Tests use fakes.
type API interface {
	SearchOpen(ctx context.Context) ([]model.PR, error)
	Get(ctx context.Context, repo string, number int) (model.PR, error)
	Merge(ctx context.Context, p model.PR, method string) error
	RerunFailed(ctx context.Context, p model.PR) (int, error)
	Plans(ctx context.Context, p model.PR) ([]model.Plan, error)
}

// Client talks to api.github.com or a GitHub Enterprise server.
type Client struct {
	HTTP   *http.Client
	APIURL string // REST base, e.g. https://api.github.com
	Token  string
	Query  string // extra search qualifiers

	mu      sync.Mutex
	nodeIDs map[string]string
}

func (c *Client) setID(key, id string) {
	c.mu.Lock()
	c.nodeIDs[key] = id
	c.mu.Unlock()
}

func (c *Client) id(key string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.nodeIDs[key]
}

// New builds a client. apiURL is the REST base.
func New(httpc *http.Client, apiURL, token, query string) *Client {
	return &Client{HTTP: httpc, APIURL: strings.TrimRight(apiURL, "/"), Token: token, Query: query, nodeIDs: map[string]string{}}
}

func (c *Client) graphqlURL() string {
	if strings.HasSuffix(c.APIURL, "/v3") {
		return strings.TrimSuffix(c.APIURL, "/v3") + "/graphql"
	}
	return c.APIURL + "/graphql"
}

const prFields = `
fragment pr on PullRequest {
  id number title url body headRefName isDraft state mergeable mergeStateStatus reviewDecision createdAt updatedAt
  author { login }
  repository { nameWithOwner }
  labels(first: 20) { nodes { name } }
  latestReviews(first: 10) { nodes { author { login } state body submittedAt } }
  comments(last: 20) { nodes { author { __typename login } body createdAt url } }
  reviews(last: 20) { nodes { author { __typename login } state body submittedAt url
    comments(first: 10) { nodes { author { __typename login } body path line originalLine createdAt url } } } }
  commits(last: 1) { nodes { commit { oid committedDate statusCheckRollup { state
    contexts(first: 100) { nodes { __typename
      ... on CheckRun { name conclusion checkSuite { workflowRun { databaseId } } } } } } } } }
}`

const searchQuery = `query($q: String!, $after: String) {
  search(query: $q, type: ISSUE, first: 50, after: $after) {
    pageInfo { hasNextPage endCursor }
    nodes { ... on PullRequest { ...pr } }
  }
}` + prFields

const getQuery = `query($owner: String!, $name: String!, $number: Int!) {
  repository(owner: $owner, name: $name) { pullRequest(number: $number) { ...pr } }
}` + prFields

const mergeMutation = `mutation($id: ID!, $method: PullRequestMergeMethod!, $head: GitObjectID!) {
  mergePullRequest(input: {pullRequestId: $id, mergeMethod: $method, expectedHeadOid: $head}) { pullRequest { state } }
}`

type gqlPR struct {
	ID             string                                  `json:"id"`
	Number         int                                     `json:"number"`
	Title          string                                  `json:"title"`
	URL            string                                  `json:"url"`
	Body           string                                  `json:"body"`
	HeadRefName    string                                  `json:"headRefName"`
	IsDraft        bool                                    `json:"isDraft"`
	State          string                                  `json:"state"`
	Mergeable      string                                  `json:"mergeable"`
	MergeState     string                                  `json:"mergeStateStatus"`
	ReviewDecision string                                  `json:"reviewDecision"`
	CreatedAt      time.Time                               `json:"createdAt"`
	UpdatedAt      time.Time                               `json:"updatedAt"`
	Author         *struct{ Login string }                 `json:"author"`
	Repository     struct{ NameWithOwner string }          `json:"repository"`
	Labels         struct{ Nodes []struct{ Name string } } `json:"labels"`
	LatestReviews  struct {
		Nodes []struct {
			Author      *struct{ Login string } `json:"author"`
			State       string                  `json:"state"`
			Body        string                  `json:"body"`
			SubmittedAt time.Time               `json:"submittedAt"`
		}
	} `json:"latestReviews"`
	Comments struct{ Nodes []gqlComment } `json:"comments"`
	Reviews  struct {
		Nodes []struct {
			gqlComment
			State    string                       `json:"state"`
			Comments struct{ Nodes []gqlComment } `json:"comments"`
		}
	} `json:"reviews"`
	Commits struct {
		Nodes []struct {
			Commit struct {
				OID               string    `json:"oid"`
				CommittedDate     time.Time `json:"committedDate"`
				StatusCheckRollup *struct {
					State    string `json:"state"`
					Contexts struct {
						Nodes []struct {
							Typename   string `json:"__typename"`
							Name       string `json:"name"`
							Conclusion string `json:"conclusion"`
							CheckSuite *struct {
								WorkflowRun *struct{ DatabaseID int64 } `json:"workflowRun"`
							} `json:"checkSuite"`
						}
					} `json:"contexts"`
				} `json:"statusCheckRollup"`
			} `json:"commit"`
		}
	} `json:"commits"`
}

type gqlComment struct {
	Author *struct {
		Typename string `json:"__typename"`
		Login    string `json:"login"`
	} `json:"author"`
	Body         string    `json:"body"`
	CreatedAt    time.Time `json:"createdAt"`
	SubmittedAt  time.Time `json:"submittedAt"`
	URL          string    `json:"url"`
	Path         string    `json:"path"`
	Line         int       `json:"line"`
	OriginalLine int       `json:"originalLine"`
}

// comments keeps what people other than the author wrote, newest first:
// issue comments, inline comments, and reviews that request changes or say
// something. mine is the author's own latest comment or review.
func (g gqlPR) comments(author string) (out []model.Comment, mine time.Time) {
	add := func(c gqlComment) {
		at := c.CreatedAt
		if at.IsZero() {
			at = c.SubmittedAt
		}
		if c.Author != nil && c.Author.Login == author && author != "" {
			if at.After(mine) {
				mine = at
			}
			return
		}
		if c.Author == nil || c.Author.Typename == "Bot" {
			return
		}
		line := c.Line
		if line == 0 {
			line = c.OriginalLine
		}
		out = append(out, model.Comment{Author: c.Author.Login, Body: firstLine(c.Body, 100), Path: c.Path, Line: line, URL: c.URL, At: at})
	}
	for _, c := range g.Comments.Nodes {
		add(c)
	}
	for _, r := range g.Reviews.Nodes {
		if r.Author != nil && r.Author.Login == author && r.SubmittedAt.After(mine) {
			mine = r.SubmittedAt
		}
		switch {
		case r.State == "CHANGES_REQUESTED" && strings.TrimSpace(r.Body) == "":
			r.Body = "requested changes"
			fallthrough
		case r.State == "CHANGES_REQUESTED", r.State == "COMMENTED" && strings.TrimSpace(r.Body) != "":
			add(r.gqlComment)
		}
		for _, c := range r.Comments.Nodes {
			add(c)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].At.After(out[j].At) })
	return out, mine
}

func (g gqlPR) toModel() model.PR {
	p := model.PR{
		Repo: g.Repository.NameWithOwner, Number: g.Number, Title: g.Title, URL: g.URL, Body: g.Body,
		Branch: g.HeadRefName, Draft: g.IsDraft, State: g.State, Mergeable: g.Mergeable,
		MergeState: g.MergeState, ReviewDecision: g.ReviewDecision, CreatedAt: g.CreatedAt, UpdatedAt: g.UpdatedAt, CI: model.CINone,
	}
	if g.Author != nil {
		p.Author = g.Author.Login
	}
	for _, l := range g.Labels.Nodes {
		p.Labels = append(p.Labels, l.Name)
	}
	p.Comments, p.AuthorActiveAt = g.comments(p.Author)
	want := map[string]string{model.ReviewApproved: "APPROVED", model.ReviewChanges: "CHANGES_REQUESTED"}[g.ReviewDecision]
	reviews := g.LatestReviews.Nodes
	sort.Slice(reviews, func(i, j int) bool { return reviews[i].SubmittedAt.After(reviews[j].SubmittedAt) })
	for _, r := range reviews {
		if want != "" && r.State == want && r.Author != nil {
			p.Reviewer = "@" + r.Author.Login
			p.ReviewNote = firstLine(r.Body, 80)
			break
		}
	}
	if n := len(g.Commits.Nodes); n > 0 {
		c := g.Commits.Nodes[n-1].Commit
		p.HeadSHA, p.LastCommitAt = c.OID, c.CommittedDate
		if c.StatusCheckRollup != nil {
			switch c.StatusCheckRollup.State {
			case "SUCCESS":
				p.CI = model.CIPass
			case "FAILURE", "ERROR":
				p.CI = model.CIFail
			case "PENDING", "EXPECTED":
				p.CI = model.CIRunning
			}
			var failed, cancelled []int64
			var failedJobs, cancelledJobs []string
			for _, ctx := range c.StatusCheckRollup.Contexts.Nodes {
				if ctx.Typename != "CheckRun" || ctx.CheckSuite == nil || ctx.CheckSuite.WorkflowRun == nil {
					continue
				}
				id := ctx.CheckSuite.WorkflowRun.DatabaseID
				switch ctx.Conclusion {
				case "FAILURE", "TIMED_OUT", "STARTUP_FAILURE":
					failed, failedJobs = addRun(failed, id), append(failedJobs, ctx.Name)
				case "CANCELLED":
					cancelled, cancelledJobs = addRun(cancelled, id), append(cancelledJobs, ctx.Name)
				}
			}
			// A run cancelled by a newer push is not a failure; rerun it only when nothing else failed.
			p.FailedRuns, p.FailedJobs = failed, failedJobs
			if len(failed) == 0 {
				p.FailedRuns, p.FailedJobs = cancelled, cancelledJobs
			}
		}
	}
	return p
}

func addRun(ids []int64, id int64) []int64 {
	for _, x := range ids {
		if x == id {
			return ids
		}
	}
	return append(ids, id)
}

func firstLine(s string, max int) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = strings.TrimSpace(s[:i])
	}
	r := []rune(s)
	if len(r) > max {
		return string(r[:max-1]) + "…"
	}
	return s
}

func (c *Client) do(ctx context.Context, method, url string, body any, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, rd)
	if err != nil {
		return err
	}
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("github %s %s: HTTP %d: %s", method, url, resp.StatusCode, firstLine(string(b), 200))
	}
	if out == nil || len(b) == 0 {
		return nil
	}
	return json.Unmarshal(b, out)
}

func (c *Client) graphql(ctx context.Context, query string, vars map[string]any, out any) error {
	var env struct {
		Data   json.RawMessage `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := c.do(ctx, http.MethodPost, c.graphqlURL(), map[string]any{"query": query, "variables": vars}, &env); err != nil {
		return err
	}
	if len(env.Errors) > 0 {
		return fmt.Errorf("github graphql: %s", env.Errors[0].Message)
	}
	return json.Unmarshal(env.Data, out)
}

// SearchOpen lists open PRs authored by the token's user.
func (c *Client) SearchOpen(ctx context.Context) ([]model.PR, error) {
	q := strings.TrimSpace("is:pr is:open author:@me archived:false " + c.Query)
	var out []model.PR
	var after *string
	for page := 0; page < 10; page++ {
		var data struct {
			Search struct {
				PageInfo struct {
					HasNextPage bool   `json:"hasNextPage"`
					EndCursor   string `json:"endCursor"`
				} `json:"pageInfo"`
				Nodes []gqlPR `json:"nodes"`
			} `json:"search"`
		}
		vars := map[string]any{"q": q}
		if after != nil {
			vars["after"] = *after
		}
		if err := c.graphql(ctx, searchQuery, vars, &data); err != nil {
			return nil, err
		}
		for _, n := range data.Search.Nodes {
			if n.Number == 0 {
				continue
			}
			p := n.toModel()
			c.setID(p.Key(), n.ID)
			out = append(out, p)
		}
		if !data.Search.PageInfo.HasNextPage {
			break
		}
		cur := data.Search.PageInfo.EndCursor
		after = &cur
	}
	return out, nil
}

// Get fetches one PR in any state (used for merged siblings).
func (c *Client) Get(ctx context.Context, repo string, number int) (model.PR, error) {
	owner, name, ok := strings.Cut(repo, "/")
	if !ok {
		return model.PR{}, fmt.Errorf("bad repo %q", repo)
	}
	var data struct {
		Repository struct {
			PullRequest *gqlPR `json:"pullRequest"`
		} `json:"repository"`
	}
	if err := c.graphql(ctx, getQuery, map[string]any{"owner": owner, "name": name, "number": number}, &data); err != nil {
		return model.PR{}, err
	}
	if data.Repository.PullRequest == nil {
		return model.PR{}, fmt.Errorf("%s#%d not found", repo, number)
	}
	p := data.Repository.PullRequest.toModel()
	c.setID(p.Key(), data.Repository.PullRequest.ID)
	return p, nil
}

// ErrStale marks a merge that did not happen because p may no longer be at
// the commit its checks were read for. Refresh p before trying again.
var ErrStale = errors.New("nothing merged, check it again")

// Merge merges p with method (squash | merge | rebase), only while its head
// is still p.HeadSHA.
func (c *Client) Merge(ctx context.Context, p model.PR, method string) error {
	if p.HeadSHA == "" {
		return fmt.Errorf("the commit its checks ran on is unknown (%w)", ErrStale)
	}
	id := c.id(p.Key())
	if id == "" {
		fresh, err := c.Get(ctx, p.Repo, p.Number)
		if err != nil {
			return err
		}
		id = c.id(fresh.Key())
	}
	var out json.RawMessage
	err := c.graphql(ctx, mergeMutation, map[string]any{"id": id, "method": strings.ToUpper(method), "head": p.HeadSHA}, &out)
	if err == nil {
		return nil
	}
	// GitHub does not document the error it answers for a moved head, so compare the commits.
	if fresh, getErr := c.Get(ctx, p.Repo, p.Number); getErr == nil && fresh.HeadSHA != p.HeadSHA {
		return fmt.Errorf("it has new commits since its checks were read (%w)", ErrStale)
	}
	return err
}

// RerunFailed reruns the failed jobs of every failed workflow run on p's
// head commit and returns how many runs were restarted.
func (c *Client) RerunFailed(ctx context.Context, p model.PR) (int, error) {
	n := 0
	for _, id := range p.FailedRuns {
		url := fmt.Sprintf("%s/repos/%s/actions/runs/%d/rerun-failed-jobs", c.APIURL, p.Repo, id)
		if err := c.do(ctx, http.MethodPost, url, nil, nil); err != nil {
			return n, err
		}
		n++
	}
	if n == 0 {
		return 0, fmt.Errorf("no failed GitHub Actions runs on %s", p.Ref())
	}
	return n, nil
}

// Diff returns p's unified diff.
func (c *Client) Diff(ctx context.Context, repo string, number int) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/repos/%s/pulls/%d", c.APIURL, repo, number), nil)
	if err != nil {
		return "", err
	}
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	req.Header.Set("Accept", "application/vnd.github.diff")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if resp.StatusCode/100 != 2 {
		return "", fmt.Errorf("github diff %s#%d: HTTP %d: %s", repo, number, resp.StatusCode, firstLine(string(b), 200))
	}
	return string(b), nil
}

var (
	planHeaderRe  = regexp.MustCompile(`<!--\s*dflook/terraform-github-actions\s+(\{.*?\})\s*-->`)
	planPathRe    = regexp.MustCompile(`Terraform plan in __(.+?)__`)
	planSummaryRe = regexp.MustCompile(`(?s)<summary>(.*?)</summary>`)
	planCountsRe  = regexp.MustCompile(`(\d+) to add, (\d+) to change, (\d+) to destroy`)
	planResRe     = regexp.MustCompile(`^\s*# (.+?)(?: \(deposed object \w+\))? (will be created|will be updated in-place|is tainted, so must be replaced|must be replaced|will be replaced|will be destroyed)`)
	planActions   = map[string]string{"will be created": "+", "will be updated in-place": "~", "will be destroyed": "-"}
	// An attribute or block changed in place: "!~ name = old -> new" (diff format) or "~ name = ..." (hcl).
	planAttrRe     = regexp.MustCompile(`^(?:!~|\s*~)\s+([\w.-]+|"[^"]*")\s*(=.*|\{)$`)
	planSecretRe   = regexp.MustCompile(`(?i)password|secret|token|private_key|credential`)
	planChangesMax = 4
)

// attrChange reads one changed attribute as "name: old -> new", masking secrets.
func attrChange(name, rest string) string {
	v := strings.TrimSpace(strings.TrimPrefix(rest, "="))
	switch {
	case strings.Contains(v, "(sensitive") || planSecretRe.MatchString(name):
		v = "(sensitive)"
	case v == "{" || v == "[" || strings.HasSuffix(v, "= [") || v == "":
		v = "changed"
	default:
		if o, n, ok := strings.Cut(v, " -> "); ok {
			v = clip(o, 40) + " -> " + clip(n, 40)
		} else {
			v = clip(v, 80)
		}
	}
	return name + ": " + v
}

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}

// Plans returns p's terraform plan comments that have changes, one per
// workspace (the latest comment wins).
func (c *Client) Plans(ctx context.Context, p model.PR) ([]model.Plan, error) {
	// ponytail: first 100 comments only; page if PRs grow longer threads.
	url := fmt.Sprintf("%s/repos/%s/issues/%d/comments?per_page=100", c.APIURL, p.Repo, p.Number)
	var cs []struct {
		Body    string `json:"body"`
		HTMLURL string `json:"html_url"`
	}
	if err := c.do(ctx, http.MethodGet, url, nil, &cs); err != nil {
		return nil, err
	}
	var out []model.Plan
	at := map[string]int{}
	for _, cm := range cs {
		pl, ok := parsePlan(cm.Body, cm.HTMLURL)
		if !ok {
			continue
		}
		if i, seen := at[pl.Workspace]; seen {
			out[i] = pl
			continue
		}
		at[pl.Workspace] = len(out)
		out = append(out, pl)
	}
	return out, nil
}

// parsePlan reads one plan comment; ok is false for other comments and for
// plans with no changes or struck out as outdated.
func parsePlan(body, url string) (model.Plan, bool) {
	hdr := planHeaderRe.FindStringSubmatch(body)
	path := planPathRe.FindStringSubmatch(body)
	if hdr == nil && path == nil {
		return model.Plan{}, false
	}
	sm := planSummaryRe.FindStringSubmatch(body)
	if sm == nil {
		return model.Plan{}, false
	}
	summary := strings.TrimSpace(sm[1])
	if !strings.HasPrefix(summary, "Plan") {
		return model.Plan{}, false
	}
	pl := model.Plan{Summary: summary, URL: url}
	if hdr != nil {
		var h struct {
			Workspace string `json:"workspace"`
		}
		_ = json.Unmarshal([]byte(hdr[1]), &h)
		if h.Workspace != "default" {
			pl.Workspace = h.Workspace
		}
	}
	if pl.Workspace == "" && path != nil {
		pl.Workspace = path[1]
	}
	if m := planCountsRe.FindStringSubmatch(summary); m != nil {
		pl.Add, _ = strconv.Atoi(m[1])
		pl.Change, _ = strconv.Atoi(m[2])
		pl.Destroy, _ = strconv.Atoi(m[3])
	}
	var cur *model.PlanResource
	for _, ln := range strings.Split(body, "\n") {
		if m := planResRe.FindStringSubmatch(ln); m != nil {
			act, ok := planActions[m[2]]
			if !ok {
				act = "-/+"
			}
			pl.Resources = append(pl.Resources, model.PlanResource{Action: act, Address: m[1]})
			cur = &pl.Resources[len(pl.Resources)-1]
			continue
		}
		if strings.HasPrefix(ln, "Plan: ") {
			cur = nil
		}
		if cur != nil && cur.Action != "+" && len(cur.Changes) < planChangesMax {
			if m := planAttrRe.FindStringSubmatch(ln); m != nil {
				cur.Changes = append(cur.Changes, attrChange(m[1], m[2]))
			}
		}
	}
	return pl, true
}
