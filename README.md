# pr-deck

> **Abandoned.** I no longer develop or use pr-deck: Infinitary replaced it for me.
>
> It was a terminal board for my open pull requests: grouped by the ticket they serve, with eng → prod merge order, review state, Terraform plan summaries and merges guarded by merge windows.
>
> It stays public as a finished experiment in Go: a Bubble Tea interface, a background daemon, and GitHub, Jira and Slack integrations, all tested against fakes instead of the real services. No support, no updates.

Terminal overlay to see work in progress: open PRs grouped by the topic (Jira ticket) they serve, merge order across environments, review state, and a quick "why does this PR exist" recall.

`prd` shows your open GitHub PRs:

- **Grouped by topic, not by key.** A group reads "Allow bigger uploads (ingress 25 MB)", with `ABC-412` small and grey after it. Topics come from the Jira summary, and `t` renames the short form used in tight spots. A PR with no ticket is grouped under its `Topic:` line, else its `Purpose:` line (a `Merge-after:` chain under the first PR's), with a grey `no ticket` tag; PRs with neither land in the last "No ticket" group.
- **Eng → prod chains in merge order.** `┌①` and `└②` connect the two halves of a pair, and the prod half shows `◇ waits ①` until eng merges.
- **Review state on every PR:** ✓ approved, ✎ changes requested, ◌ posted, ◔ overdue (posted in the review channel and still unreviewed after 5h), ○ not posted.
- **Why the PR exists:** the `Purpose:` line from the PR body plus the exact prompt you gave the agent that opened it, read from Claude Code transcripts.
- **Terraform plans with changes:** read from the per-workspace plan comments of `dflook/terraform-github-actions`. The list shows `Δ 2 ws`, and the drawer shows one line per changed workspace with add/change/destroy counts, then its changed resources grouped by action (`+` create, `~` update, `-/+` replace, `-` destroy; replace and destroy in red; 8 per workspace, then "+N more"). Under an update or a replace, up to 3 changed attributes show as `attr: old -> new`; sensitive values read `(sensitive)`. On the board, `tab` picks the workspace to list. "No changes" plans are skipped.
- **💬 new human comments:** comments, inline review comments and reviews (changes requested, or a comment with text) by someone other than you since your last push or your last pr-deck action on the PR. Bots (`*[bot]`, GitHub Apps) and `github.ignore_commenters` (default `github-actions`, `claude-review`, `renovate`) never count. The list shows `💬 N` and sorts the PR first in recall; the drawer shows the 3 newest (author, `file:line` when inline, first line).
- **⚑ needs you:** PRs that need you and that you have not touched since midnight. A push, your own comment or review on GitHub, or a pr-deck action counts as a touch. Held PRs and PRs waiting on a sibling, on CI, on a scheduled merge or on reviewers (posted, not overdue yet) are skipped.
- **Age, stale and blockers:** the age turns yellow past `deck.stale_after` (default `14d`), and recall sorts by `stale` (`s`). The next action says "behind base" when GitHub needs an up-to-date branch, and `⊟ blocked` marks an approved, green PR that branch protection still blocks.
- **CI:** a run cancelled by a newer push is rerun only when nothing else failed. Checks listed in `ci.known_flaky` show as `CI ✗~ flaky`.
- **Offline:** when GitHub cannot be reached, the strip and the board header show `offline since HH:MM` over the cached data.

It also does a few light actions, all with a confirmation:

- open in the browser
- copy the link or a chat summary
- post a review request to the review channel (refused once it is posted)
- rerun failed CI
- merge in the right order, inside prod merge windows, or **scheduled** for the next window

## Install

### Prerequisites

- **Go 1.24 or newer** (`go.mod` declares `go 1.24.0`).
- **GitHub access.** The simplest setup is the GitHub CLI, logged in with `gh auth login`: pr-deck runs `gh auth token` when neither `GITHUB_TOKEN` nor `GH_TOKEN` is set.
- **Optional:** a Jira API token (`JIRA_API_TOKEN`) for ticket topics, and a Slack user token with `search:read` and `chat:write` (`SLACK_TOKEN`) for review tracking and posting review requests. Without them, pr-deck runs on GitHub alone.

### Get the binary

```sh
go install github.com/simlf/pr-deck/cmd/prd@latest   # or `go install ./cmd/prd` from a clone
```

The binary goes to `$(go env GOPATH)/bin` (usually `~/go/bin`). If `prd` is not found afterwards, add that directory to your `PATH`, for example in `~/.zshrc` or `~/.bashrc`:

```sh
export PATH="$(go env GOPATH)/bin:$PATH"
```

### First run

```sh
prd doctor     # shows what is configured and which tokens resolve; never prints tokens
prd refresh    # fetch once and print a summary
prd            # open the board
prd tutorial   # keys, marks and typical flows (? in the board shows the same)
```

### Configuration

pr-deck reads `$PRD_CONFIG` if set, else `$XDG_CONFIG_HOME/pr-deck/config.toml`, else `~/.config/pr-deck/config.toml`. With no config at all, it still works with GitHub alone. The full annotated example is [`docs/config.example.toml`](docs/config.example.toml); copy it and replace the example values:

```sh
mkdir -p ~/.config/pr-deck
cp docs/config.example.toml ~/.config/pr-deck/config.toml
```

A minimal config only needs the sections you use. Every value below is a placeholder:

```toml
envs = ["eng", "prod"]

[github]
query = "org:example-org"          # optional extra search qualifiers

[jira]
base_url = "https://example.atlassian.net"
email = "you@example.com"
projects = ["ABC"]

[review]
channel = "#team-reviews"          # "" turns review tracking off
```

Tokens are never read from the config file:

| Source | Token from | Scope |
|---|---|---|
| GitHub | `token_env` (default `GITHUB_TOKEN`, `GH_TOKEN`) or `token_cmd` (default `gh auth token`) | repo read, merge, actions rerun |
| Jira | `jira.token_env` (default `JIRA_API_TOKEN`) or `jira.token_cmd` | read issues |
| Slack | `review.token_env` (default `SLACK_TOKEN`) or `review.token_cmd` (default on macOS: the Keychain item from `prd slack login`) | user token with `search:read` (posted marks) and `chat:write` (`P` posts the review request). Without `chat:write`, `P` says the scope is missing |

Run `prd doctor` again after editing the config. A key pr-deck does not know is reported with the closest match, by `prd doctor`, `prd refresh`, the daemon log and the board. pr-deck stops with an error instead when the key is or looks like `[merge_windows]` or one of its settings, because a typo there would let critical PRs merge at any time. With merge windows set, a misspelled `production_label`, `production_label_is_critical` or `envs` stops it too.

#### Slack token in 1 minute

Slack accepts only HTTPS redirect URLs, so there is no browser login with a local callback. Instead:

1. Open <https://api.slack.com/apps>, then **Create New App → From a manifest**, pick your workspace and paste [`docs/slack-app-manifest.yml`](docs/slack-app-manifest.yml) (user scopes `search:read` and `chat:write`, no bot).
2. **Install to Workspace**, then copy the **User OAuth Token** (`xoxp-…`) from **OAuth & Permissions**.
3. Run `prd slack login` and paste the token. It checks the token and its scopes with `auth.test`, then stores it in the macOS Keychain. `SLACK_TOKEN` still wins when set. `pbpaste | prd slack login --token` skips the steps.

### herdr plugin

`herdr-plugin.toml` at the repo root makes the repo a herdr plugin (herdr 0.9.3 or newer, macOS or Linux). Its build step runs `go install ./cmd/prd`, so Go must be installed and `$(go env GOPATH)/bin` must be on the `PATH` herdr sees.

```sh
herdr plugin install simlf/pr-deck     # from GitHub
herdr plugin link /path/to/pr-deck     # or from a local clone
herdr plugin list                      # check that pr-deck is enabled
```

Then bind the actions to keys in herdr's config with `type = "plugin_action"` (see [herdr](#herdr-primary) below).

### tmux (fallback)

Without herdr, start the daemon yourself (`prd daemon --detach`, for example from your shell profile) and add these lines to `~/.tmux.conf`:

```tmux
set -g status 3                     # keep tmux's own line, add two pr-deck lines
set -g status-interval 15
set -g status-format[1] '#(prd strip --line 1 --format tmux)'
set -g status-format[2] '#(prd strip --line 2 --format tmux --cwd "#{pane_current_path}")'
bind-key p display-popup -E -w 90% -h 85% prd board
bind-key R display-popup -E -w 95% -h 90% prd recall
```

### Update

```sh
go install github.com/simlf/pr-deck/cmd/prd@latest
herdr plugin update pr-deck            # if installed as a herdr plugin from GitHub
```

Restart the daemon afterwards so it runs the new binary: stop the running `prd daemon` process (for example `pkill -f 'prd daemon'`), then run `prd daemon --detach` again. Under herdr, the plugin's startup hook starts it again on the next herdr start.

### Uninstall

```sh
herdr plugin uninstall pr-deck         # if installed as a herdr plugin (or `herdr plugin unlink`)
pkill -f 'prd daemon'                  # stop the background daemon
rm "$(go env GOPATH)/bin/prd"
```

Optionally remove pr-deck's files: the config (`~/.config/pr-deck`), the state (`~/.local/state/pr-deck`) and the cache (`~/.cache/pr-deck`), or their `$XDG_*_HOME` equivalents. Remove the tmux lines too if you added them.

## Hosts

The same `prd` binary runs everywhere. A background daemon keeps one cache, which every view reads:

```sh
prd daemon --detach    # refresh, scheduled merges, reminders, herdr tokens (single instance)
```

### herdr (primary)

`herdr-plugin.toml` at the repo root is a herdr plugin:

- A startup hook starts the daemon.
- An agent-status event hook (`prd poke`) refreshes soon after an agent goes idle, which is usually just after `gh pr create`.
- A tab pane `pr` holds the diff pager that `v` opens (`prd pr <url>` outside herdr).
- Popup panes `board` and `recall` hold the TUI, and actions `pr-deck: board`, `pr-deck: end-of-day recall` and `pr-deck: why this PR` open them. Bind an action to a key in herdr's config with `type = "plugin_action"`, for example `ctrl+b p` for the board.
- A **link handler** catches a ctrl/cmd-click on any PR URL in a pane (with `ui.mouse_capture` on) and opens that PR's why in pr-deck instead of the browser.
- **Sidebar tokens:** each agent's row gets a `pr` token listing the PRs it opened (`①#318● ②#319◇`), matched by herdr's agent session id or working directory. Workspaces get `prdeck` counts, `prwin` merge-window state and `prsched` scheduled merges. Tokens have a TTL, so they disappear if the daemon stops.
- **Toasts** (`notification.show`), each sent once:
  - a prod PR is unblocked because its eng sibling merged
  - a review is overdue
  - the prod window opens
  - 10 minutes before a scheduled merge, and its result
  - the daily recall nudge (`herdr.recall_at`, default 17:30)

### tmux (fallback)

Add the status-line and popup lines from [Install](#tmux-fallback).

`prd strip` reads only the cache, so it is cheap to run from a status line:

- Line 1 shows counts, the most relevant eng → prod chain and the merge window.
- Line 2 shows "this session": the PR for the branch checked out in that pane.

### Plain terminal

`prd` (board) or `prd recall`. Without herdr, toasts can go through `herdr.notify_cmd`, for example `terminal-notifier` or `notify-send`.

## Keys (mouse works too)

| Key | Action |
|---|---|
| `j`/`k`, `↑`/`↓`, wheel | move (click a row to select it) |
| `enter`/`o`, double-click | open the PR in the browser |
| `tab`, then `enter` | select a terraform plan workspace in the drawer (lists its changed resources), then open that plan comment |
| `c` | open the newest human comment; this counts as a look and clears `💬` |
| `v` | read the PR diff in a pager (a new herdr tab under herdr): `j`/`k`, `n`/`N` next/prev file, `c` sends a `file:line` note to firstmate |
| `J`, click the grey key | open the Jira ticket |
| `w` | full why: purpose, the prompt that created the PR, pair, review |
| `y` / `Y` | copy link / copy "topic (KEY) · PR · purpose" |
| `P` | post a review request ("topic (KEY): title url") to the review channel after a confirmation; once posted, copy a nudge. Without a Slack token, copy the request |
| `r` | rerun failed CI jobs; the PR shows `⟳ CI rerun` until GitHub reports the new runs |
| `m` | merge, with every guard below; on a scheduled PR, cancel the schedule |
| `p` | pair: pick the PR that must merge first (`u` unpairs) |
| `f` | reviewed: clear ⚑ until tomorrow |
| `z` / `Z` | snooze the PR for a day (`z` again wakes it) / show snoozed PRs |
| `t` | rename the topic's short form |
| `R` / `s` | switch board ↔ recall / cycle the recall sort (needs you, age, repo) |
| `h`/`l`, click a header | fold / unfold topic groups |
| `/` | filter by topic, purpose, repo or its alias, ticket (`abc1234` finds `ABC-1234`), PR number (`1234`, `#1234`) or title |
| `ctrl+r`, `?`, `q` | refresh now, the guide (keys, marks, flows; `j`/`k` scroll), quit |

### Typical flows

`prd tutorial` prints the full guide. The common flows:

- **Ask for a review:** select the PR, press `P`, then `y`. pr-deck posts once; press `P` again later to copy a nudge.
- **Merge in order:** select ①, press `m`, then `y`. Then select ②: `m` merges it, or offers a schedule when the prod window is closed.
- **Fix a red CI:** press `r`. The PR shows `⟳ CI rerun` until the new runs start.
- **Read a plan:** press `tab` to pick a workspace and list its changed resources, `enter` to open its plan comment.
- **Answer a comment:** on a PR with `💬`, press `c` to open the newest comment.
- **End of day:** press `R` for recall, `s` to sort, `f` on each PR you checked.

### Merge guards

`m` runs these in order and always asks `y`/`n` before acting:

1. **Pair order.** If the earlier sibling is not merged, pr-deck offers to merge it first.
2. **CI, draft, conflicts, review.** A PR without approval is refused with the reason, for example "posted in #team-reviews 6d ago, still no review".
3. **Merge windows** (`[merge_windows]`) for *critical* PRs: `applies_to` env/label selectors, plus the production label when `production_label_is_critical`. Windows are configurable weekdays and slots, the holidays from a team `.ics` feed, and the day before each holiday. Outside a window, `m` offers to **schedule** the merge for the next opening.

A merge, now or scheduled, only goes through on the commit whose CI pr-deck read. If the branch got a new commit since, nothing is merged, pr-deck says so, and the board refreshes.

A scheduled merge (◷) behaves as follows:

- It is stored in pr-deck's local state, not as GitHub auto-merge, because auto-merge would ignore the window.
- A toast arrives 10 minutes before it fires, so you can cancel it.
- At fire time it re-checks CI, approval, pair order, the window and mergeability on fresh data. If any check fails it skips the merge, keeps the schedule and says why once.
- The prod half of a pair can only be scheduled once its eng sibling has merged.
- If the machine was asleep at the opening, it catches up on wake while the window is still open, and otherwise rolls over to the next window with a toast.

### Diff notes to firstmate

`v` opens `prd pr`, a read-only diff pager that shows each line's `file:line`. On a line, `c` asks for a note, and `enter` sends `<PR url> <file>:<line> <text>` to firstmate with `fm-inbox.sh note`. Set `[firstmate] home` and `bin` in the config (see [`docs/config.example.toml`](docs/config.example.toml)); without them, `c` says notes are off. pr-deck never posts these notes to GitHub.

## Conventions for agents that open PRs

pr-deck works without them, but a few body lines make it precise. Ask your agent to write them when it runs `gh pr create`:

```text
Purpose: one plain-language sentence saying why this PR exists
Merge-after: #318              # this PR merges after #318 in the same repo
Merge-after: owner/repo#318    # ...or after a PR in another repo
Merge-after: https://github.com/owner/repo/pull/318
Topic: prod PDB                # groups the PRs of one initiative across repos
Hold-until: 2026-10-29 19:00 Europe/Paris   # do not merge before this time
Hold: waiting for the vendor   # held with no date, until you delete the line
```

Every line may also be a list bullet (`- Purpose: …`) or bold (`**Hold:** …`). Write one `Merge-after:` line per PR that must merge first: the PR waits for all of them.

- `Purpose:` is the one-liner shown everywhere, so pr-deck makes no LLM calls.
- `Merge-after:` declares an eng → prod (or any ordered) chain. Without it, pr-deck infers pairs from the same ticket and the same branch stem with a different env suffix (`abc-412-body-size-eng` and `-prod`). It draws inferred pairs with a dashed `┆` until you confirm them with `p`.
- `Topic:` groups ticketless PRs: write the same short name on every PR of one task. It wins over `Purpose:` for grouping; a ticket still wins over both.
- `Hold-until:` takes a date, an optional `HH:MM` and an optional IANA zone (local time by default). Until then the PR shows `‖ held`: it is not flagged, not counted ready and not named in window-open toasts, and `m` offers a schedule at the hold time (or the next merge window after it). A bare `Hold:` (or a date pr-deck cannot read) holds with no date: `m` refuses. Delete the line on GitHub to lift a hold.
- Put the env in the branch suffix (`-eng`, `-prod`), a title tag (`(prod)`) or an `env:prod` label.

## Where the data comes from

- **GitHub GraphQL:** `author:@me is:open` plus `github.query`. It provides CI rollup, review decision, reviewers, the last 20 comments and reviews, labels, mergeability and last commit. Merge and rerun use the same API, and the PR comments give the terraform plans.
- **Jira REST:** the summary and status for each ticket key found in the branch, title or body.
- **Slack `search.messages`:** the first post of each PR URL in `review.channel`. `P` posts with `chat.postMessage` after it checks the PR is not posted yet.
- **Claude Code transcripts** (`~/.claude/projects/*/*.jsonl`): the user prompt before the `gh pr create` that printed the PR URL. The index is incremental and cached.
- **Team `.ics` feed:** holidays, fetched at most daily and cached. When a read fails, the last good list stays in use, the feed is tried again after 15 minutes, and `prd doctor`, `prd refresh` and the daemon log give the reason. The window line, and every question that merges or schedules a critical PR, also carry a caution when the feed was never read or its list is at least 7 days old.

Local files:

- state: `$XDG_STATE_HOME/pr-deck`, or herdr's plugin state dir. It holds schedules, reviewed marks, aliases, manual pairs and sent reminders.
- cache: `$XDG_CACHE_HOME/pr-deck`. It holds the snapshot, the why index and holidays. The snapshot records the build that wrote it (`prd version`); a different build drops the snapshot and the why index and fetches everything again.

## Related

- [captain-cards](https://github.com/simlf/captain-cards): a herdr plugin that turns firstmate's long replies into answerable cards (decisions, commands for you to run, FYI), on `prefix+m` in herdr or `cmd+shift+m` in herdr-app. pr-deck shows what to merge and when; captain-cards is where you answer the agent that opened those PRs. Both read the same Claude Code transcripts. Planned: a landing tab in captain-cards that reads pr-deck's ready-to-merge order, runs a PR's `Verify-after-merge:` check after the merge and offers a rollback when it fails.

## Development

```sh
go test ./...
```

Tests use fixtures and fakes (httptest servers, a fake herdr socket) and never call GitHub, Jira or Slack.

## CI cost

The `test` workflow runs only on pull requests (and manual `workflow_dispatch`); it does not re-run on push to `main`, since every change already passed it on its PR.

Any workflow that runs on push to `main` (such as a future deploy) debounces bursts of merges: it sets `concurrency: { group: ${{ github.workflow }}-${{ github.ref }}, cancel-in-progress: true }` and its first job is a no-op `debounce` gate with `environment: main-debounce` that every other job `needs:`. The environment's wait timer holds the run without using runner minutes, and each newer merge cancels the waiting run, so a burst produces one run for the last merge. The `main-debounce` environment must have a 10-minute wait timer, set once with:

```sh
gh api -X PUT repos/<owner>/<repo>/environments/main-debounce -F wait_timer=10
```

Renovate opens one monthly PR grouping all non-major updates, which auto-merges once required CI passes; major updates stay manual.
