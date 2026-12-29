// Command prd is pr-deck: see your open PRs grouped by topic, eng → prod
// merge order, review state and "why does this PR exist", from a terminal
// pane, a herdr popup or a tmux status line.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/simlf/pr-deck/internal/config"
	"github.com/simlf/pr-deck/internal/daemon"
	"github.com/simlf/pr-deck/internal/deck"
	"github.com/simlf/pr-deck/internal/herdr"
	"github.com/simlf/pr-deck/internal/pairs"
	"github.com/simlf/pr-deck/internal/prview"
	"github.com/simlf/pr-deck/internal/sources/github"
	"github.com/simlf/pr-deck/internal/sources/jira"
	"github.com/simlf/pr-deck/internal/strip"
	"github.com/simlf/pr-deck/internal/tui"
)

const usage = `prd: pr-deck, your open PRs by topic, merge order and why

usage:
  prd [board]                 board layout (topics, pairs, review, next action)
  prd recall                  end-of-day recall layout
  prd open [--layout L] [--url URL | --from-link]
                              open the TUI on one PR (herdr link handler)
  prd strip [--line 1|2] [--format plain|tmux|ansi] [--cwd DIR]
                              status-line output from the cache (no network)
  prd daemon [--once|--detach] refresh, scheduled merges, reminders, herdr tokens
  prd poke                    ask the running daemon to refresh soon
  prd herdr-open <pane> [--focus-from-context | --url URL]
                              open a pr-deck pane in herdr (used by plugin actions)
  prd pr [URL]                PR diff pager; c sends a file:line note to firstmate
                              (URL defaults to $PRD_FOCUS; herdr opens it in a tab)
  prd status [--json] URL...  live PR state as JSON lines from the cache (no network);
                              exit 0 found, 3 not found, 1 error
  prd refresh                 refresh the cache once and print a summary
  prd doctor                  check configuration and credentials (never prints tokens)
  prd tutorial                keys, marks and typical flows (also ? in the TUI)
  prd slack login [--token]   save a Slack user token in the macOS Keychain (pasted on stdin)
  prd version

config: $PRD_CONFIG or ~/.config/pr-deck/config.toml (see docs/config.example.toml)
`

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		if c, ok := exitOf(err); ok {
			os.Exit(c)
		}
		fmt.Fprintln(os.Stderr, "prd:", err)
		os.Exit(1)
	}
}

func run(args []string, stdout, stderr io.Writer) error {
	cmd := "board"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd, args = args[0], args[1:]
	}
	switch cmd {
	case "-h", "--help":
		fmt.Fprint(stdout, usage)
		return nil
	case "help", "tutorial":
		fmt.Fprint(stdout, usage+"\n"+tui.Guide)
		return nil
	case "version":
		fmt.Fprintln(stdout, "prd", deck.Build())
		return nil
	}
	cfg, err := config.Load("")
	if err != nil {
		return err
	}
	switch cmd {
	case "board", "recall":
		return runTUI(cfg, tui.Options{Layout: cmd})
	case "open":
		fs := flag.NewFlagSet("open", flag.ContinueOnError)
		layout := fs.String("layout", "board", "board or recall")
		url := fs.String("url", "", "PR URL or owner/repo#N to focus")
		fromLink := fs.Bool("from-link", false, "read the clicked URL from HERDR_PLUGIN_CONTEXT_JSON")
		if err := fs.Parse(args); err != nil {
			return err
		}
		focus := *url
		if focus == "" {
			focus = os.Getenv("PRD_FOCUS")
		}
		if *fromLink && focus == "" {
			focus = clickedURL(os.Getenv("HERDR_PLUGIN_CONTEXT_JSON"))
		}
		return runTUI(cfg, tui.Options{Layout: *layout, Focus: strings.TrimSpace(focus)})
	case "strip":
		fs := flag.NewFlagSet("strip", flag.ContinueOnError)
		ln := fs.Int("line", 0, "1, 2, or 0 for both")
		format := fs.String("format", strip.Plain, "plain, tmux or ansi")
		cwd := fs.String("cwd", "", "directory whose checked-out branch is 'this session'")
		if err := fs.Parse(args); err != nil {
			return err
		}
		return runStrip(cfg, *ln, *format, *cwd, stdout)
	case "daemon":
		fs := flag.NewFlagSet("daemon", flag.ContinueOnError)
		once := fs.Bool("once", false, "run a single tick and exit")
		detach := fs.Bool("detach", false, "start in the background (logs to the state dir) and return")
		if err := fs.Parse(args); err != nil {
			return err
		}
		if *detach {
			return detachDaemon(cfg, stdout)
		}
		return runDaemon(cfg, *once, stderr)
	case "poke":
		return daemon.Poke(cfg.Deck.CacheDir)
	case "herdr-open":
		fs := flag.NewFlagSet("herdr-open", flag.ContinueOnError)
		focusURL := fs.String("url", "", "PR URL or owner/repo#N to focus")
		fromCtx := fs.Bool("focus-from-context", false, "focus the PR URL herdr passed (link handler / selection)")
		if err := fs.Parse(args); err != nil {
			return err
		}
		pane := "board"
		if fs.NArg() > 0 {
			pane = fs.Arg(0)
		}
		env := map[string]string{}
		if *focusURL != "" {
			env["PRD_FOCUS"] = strings.TrimSpace(*focusURL)
		} else if *fromCtx {
			if u := clickedURL(os.Getenv("HERDR_PLUGIN_CONTEXT_JSON")); u != "" {
				env["PRD_FOCUS"] = u
			}
		}
		id := os.Getenv("HERDR_PLUGIN_ID")
		if id == "" {
			id = "pr-deck"
		}
		return (&herdr.Client{Socket: cfg.Herdr.SocketPath}).OpenPane(id, pane, env)
	case "pr":
		u := os.Getenv("PRD_FOCUS")
		if len(args) > 0 {
			u = args[0]
		}
		return runPR(cfg, strings.TrimSpace(u))
	case "status":
		return runStatus(cfg, args, stdout)
	case "refresh":
		return runRefresh(cfg, stdout)
	case "doctor":
		return runDoctor(cfg, stdout)
	case "slack":
		return runSlack(cfg, args, stdout)
	}
	fmt.Fprint(stderr, usage)
	return fmt.Errorf("unknown command %q", cmd)
}

func runTUI(cfg config.Config, opt tui.Options) error {
	m := tui.New(deck.New(cfg), opt)
	p := tea.NewProgram(m, tea.WithAltScreen(), tea.WithMouseCellMotion())
	_, err := p.Run()
	return err
}

var prURLRe = regexp.MustCompile(`/([^/]+/[^/]+)/pull/(\d+)`)

func runPR(cfg config.Config, url string) error {
	m := prURLRe.FindStringSubmatch(url)
	if m == nil {
		return fmt.Errorf("prd pr needs a PR URL, got %q", url)
	}
	n, _ := strconv.Atoi(m[2])
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	gh := github.New(&http.Client{Timeout: 30 * time.Second}, cfg.GitHub.APIURL, config.Secret(cfg.GitHub.TokenEnv, cfg.GitHub.TokenCmd), "")
	diff, err := gh.Diff(ctx, m[1], n)
	if err != nil {
		return err
	}
	var send func(string) error
	if cfg.Firstmate.Home != "" && cfg.Firstmate.Bin != "" {
		send = func(text string) error { return prview.Note(cfg.Firstmate, text) }
	}
	_, err = tea.NewProgram(prview.New(url, diff, send), tea.WithAltScreen()).Run()
	return err
}

// clickedURL pulls the PR URL out of herdr's invocation context.
func clickedURL(ctxJSON string) string {
	if ctxJSON == "" {
		return ""
	}
	var c struct {
		ClickedURL   string `json:"clicked_url"`
		SelectedText string `json:"selected_text"`
	}
	if json.Unmarshal([]byte(ctxJSON), &c) == nil {
		if c.ClickedURL != "" {
			return c.ClickedURL
		}
		if m := prURL.FindString(c.SelectedText); m != "" {
			return m
		}
	}
	return prURL.FindString(ctxJSON)
}

var prURL = regexp.MustCompile(`https?://[^\s"]+/pull/\d+`)

func runStrip(cfg config.Config, ln int, format, cwd string, w io.Writer) error {
	d := deck.New(cfg)
	snap, ok := d.Cached()
	if !ok {
		fmt.Fprintln(w, "pr-deck: no data yet (run prd daemon)")
		return nil
	}
	st, _ := d.Store.Load()
	rules, err := d.RulesCached()
	if err != nil {
		return err
	}
	pairs.Link(snap.PRs, cfg.Envs, st.Pairs) // reflect pairs set since the last refresh
	v := deck.View{Snap: snap, State: st, Rules: rules, Cfg: cfg, Now: time.Now()}
	if ln == 0 || ln == 1 {
		fmt.Fprintln(w, strip.Line1(v, format))
	}
	if ln == 0 || ln == 2 {
		fmt.Fprintln(w, strip.Line2(v, cwd, format))
	}
	return nil
}

func detachDaemon(cfg config.Config, w io.Writer) error {
	lock, ok, err := daemon.Lock(cfg.Deck.CacheDir)
	if err != nil {
		return err
	}
	if !ok {
		fmt.Fprintln(w, "prd daemon already running")
		return nil
	}
	lock.Close() // the child takes it again
	if err := os.MkdirAll(cfg.Deck.StateDir, 0o700); err != nil {
		return err
	}
	logf, err := os.OpenFile(filepath.Join(cfg.Deck.StateDir, "daemon.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer logf.Close()
	self, err := os.Executable()
	if err != nil {
		return err
	}
	c := exec.Command(self, "daemon")
	c.Stdout, c.Stderr = logf, logf
	c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := c.Start(); err != nil {
		return err
	}
	fmt.Fprintln(w, "prd daemon started, pid", c.Process.Pid, "log", logf.Name())
	return c.Process.Release()
}

func runDaemon(cfg config.Config, once bool, logw io.Writer) error {
	if !once {
		lock, ok, err := daemon.Lock(cfg.Deck.CacheDir)
		if err != nil {
			return err
		}
		if !ok {
			fmt.Fprintln(logw, "prd daemon already running")
			return nil
		}
		defer lock.Close()
	}
	for _, u := range cfg.Unknown() {
		fmt.Fprintln(logw, "config:", u)
	}
	d := &daemon.Daemon{Deck: deck.New(cfg), Log: logw}
	if cfg.Herdr.SocketPath != "" && !cfg.Herdr.Disabled {
		c := &herdr.Client{Socket: cfg.Herdr.SocketPath}
		d.Host = c
		if cfg.Herdr.Toasts {
			d.Notify = daemon.HerdrNotifier{Client: c, Position: cfg.Herdr.Position}
		}
	}
	if d.Notify == nil && len(cfg.Herdr.Notify) > 0 {
		d.Notify = daemon.CmdNotifier{Cmd: cfg.Herdr.Notify}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if once {
		return d.Tick(ctx)
	}
	err := d.Run(ctx)
	if ctx.Err() != nil {
		return nil
	}
	return err
}

func runRefresh(cfg config.Config, w io.Writer) error {
	d := deck.New(cfg)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	snap, err := d.Refresh(ctx)
	if err != nil {
		return err
	}
	st, _ := d.Store.Load()
	rules, err := d.Rules(ctx)
	if err != nil {
		return err
	}
	v := deck.View{Snap: snap, State: st, Rules: rules, Cfg: cfg, Now: time.Now()}
	fmt.Fprintln(w, strip.Line1(v, strip.Plain))
	for _, p := range snap.PRs {
		if p.Sibling {
			continue
		}
		s := v.StateOf(p)
		fmt.Fprintf(w, "  %s %-28s %-24s %s\n", deck.Glyph(s), p.Ref(), v.TopicShort(p), v.Next(p))
	}
	for _, e := range snap.Errors {
		fmt.Fprintln(w, "  warning:", e)
	}
	for _, u := range cfg.Unknown() {
		fmt.Fprintln(w, "  warning: config:", u)
	}
	return nil
}

func runDoctor(cfg config.Config, w io.Writer) error {
	yes := func(b bool) string {
		if b {
			return "ok"
		}
		return "missing"
	}
	path := cfg.Path()
	if path == "" {
		path = config.DefaultPath() + " (not found, using defaults)"
	}
	fmt.Fprintln(w, "config:      ", path)
	for _, u := range cfg.Unknown() {
		fmt.Fprintln(w, "             ", u)
	}
	fmt.Fprintln(w, "github:      ", cfg.GitHub.APIURL, "token", yes(config.Secret(cfg.GitHub.TokenEnv, cfg.GitHub.TokenCmd) != ""))
	d := deck.New(cfg)
	if jc, ok := d.Jira.(*jira.Client); !ok {
		fmt.Fprintln(w, "jira:         not configured (topics fall back to Purpose: lines and titles)")
	} else if jc.Token == "" {
		fmt.Fprintln(w, "jira:        ", cfg.Jira.BaseURL, "token missing")
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		name, err := jc.Me(ctx)
		cancel()
		if err != nil {
			fmt.Fprintln(w, "jira:        ", cfg.Jira.BaseURL, "token rejected:", err)
		} else {
			fmt.Fprintln(w, "jira:        ", cfg.Jira.BaseURL, "token ok, logged in as", name)
		}
	}
	if cfg.Review.Channel == "" {
		fmt.Fprintln(w, "review:       no channel (posted/overdue tracking off)")
	} else {
		fmt.Fprintln(w, "review:      ", cfg.Review.Channel, "remind after", cfg.Review.RemindAfter, "slack token", yes(config.Secret([]string{cfg.Review.TokenEnv}, cfg.Review.TokenCmd) != ""))
	}
	holidays := d.HolidayReport(context.Background())
	rules, err := d.RulesCached()
	switch {
	case err != nil:
		fmt.Fprintln(w, "windows:      error:", err)
	case !rules.Enabled():
		fmt.Fprintln(w, "windows:      none (critical PRs merge any time)")
	default:
		fmt.Fprintln(w, "windows:     ", strings.Join(cfg.MergeWindows.Days, ","), strings.Join(cfg.MergeWindows.Slots, ","),
			"applies to", strings.Join(cfg.CriticalSelectors(), ","), "outside:", cfg.MergeWindows.OutsideWindow)
		fmt.Fprintln(w, "             ", rules.At(time.Now()).Describe(time.Now()))
	}
	if holidays != "" {
		fmt.Fprintln(w, "holidays:    ", holidays)
	}
	_, statErr := os.Stat(cfg.Why.TranscriptsDir)
	fmt.Fprintln(w, "transcripts: ", cfg.Why.TranscriptsDir, yes(statErr == nil))
	if cfg.Herdr.SocketPath == "" {
		fmt.Fprintln(w, "herdr:        not detected (HERDR_SOCKET_PATH unset)")
	} else {
		_, err := (&herdr.Client{Socket: cfg.Herdr.SocketPath, Timeout: 2 * time.Second}).Agents()
		status := "reachable"
		if err != nil {
			status = "unreachable: " + err.Error()
		}
		fmt.Fprintln(w, "herdr:       ", cfg.Herdr.SocketPath, status)
	}
	fmt.Fprintln(w, "state:       ", cfg.Deck.StateDir)
	fmt.Fprintln(w, "cache:       ", cfg.Deck.CacheDir)
	if snap, ok := d.Cached(); ok {
		fmt.Fprintf(w, "snapshot:     %d PRs, %s old\n", len(snap.PRs), time.Since(snap.At).Round(time.Second))
	} else {
		fmt.Fprintln(w, "snapshot:     none yet (prd refresh or prd daemon)")
	}
	return nil
}
