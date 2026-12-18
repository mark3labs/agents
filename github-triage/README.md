# github-triage

A [BONNIE](https://go-bonnie.dev) agent that keeps the pull requests of one or
more GitHub repositories triaged. It polls them on a schedule. It does not use
webhooks or the GitHub channel.

On every PR it:

- **Labels** the type and status.
- **Closes promotional PRs** (spam, ads, link drops) with a polite comment.
- **Closes PRs with no linked issue** (optional) with a comment explaining why.
- **Tracks who it's waiting on.** A PR waits on its author when it has merge
  conflicts, failing CI, or a maintainer or review-bot request that hasn't been
  answered; the author gets one nudge after a week. Otherwise it waits on the
  maintainers, or is **ready for review** once CI is green and nothing is open.
- **Approves CI for outside contributors** when the change looks safe.
- **Flags likely duplicates** of earlier open or recently merged PRs for a
  maintainer to confirm.

## How it works

BONNIE schedules one Go worker per due PR. No chat model or conversational
agent executes actions. The worker:

1. Fetches the PR and checks the repository's rules.
2. Batches any semantic questions into **at most one decision request**.
3. Applies thresholds and saves a plan to SQLite before acting on the PR.
4. Applies labels, then closes the PR or processes CI approval, an author
   reminder and a duplicate notice, in that order, as required by the plan.
5. Records completion only after all required actions succeed. Interrupted
   runs reuse their saved plan and skip actions already recorded.

Messages come from configured comments and Go templates, not generated prose.
A changed head stops stale writes. Before closing, the worker also checks
exemptions, activity and issue links again.

**Decisions.** The worker asks typed questions via BONNIE and Kit:

| Question | Used for |
| --- | --- |
| Is this PR promotional? | Close at P ≥ 0.90; label "triage: possible spam" at P ≥ 0.60 |
| What type of change is it? | The type label (`type: bug`, `type: enhancement`, …) |
| Do the open maintainer and review-bot messages wait on the author? | "status: needs submitter response" |
| Could running this in CI be harmful? Is it obfuscated? | Approve CI only if both are below 0.10 |
| Does this PR make the same change as earlier PR #N? | "status: duplicate" at P ≥ 0.80 |

**Replay.** The SQLite database (`.bonnie/triage.db` by default) caches
validated answers by SHA-256 of the decision model ID, state, ordered
questions/options and provider options, not by run ID or commit alone.
Identical requests across restarts and dry-to-live transitions reuse the
full-precision scores. Policy thresholds and nudge timing are evaluated
again on fresh runs. Cache hits and runs without questions need no inference.
A new input can produce different scores. Use a versioned model ID; a provider
change behind the same ID does not invalidate cached results.

**Upgrading.** The old top-level `model` field is ignored; remove it and any
`--model` flag. Only the decision provider needs credentials. Add `paths` to
area labels you want applied automatically. The new fingerprint format will
make existing open PRs due once. Keep `dry_run: true` for the first poll and
review results before enabling writes. The existing database is upgraded on
open. It contains PR metadata, plans and actions; protect it like the journal.

## Quick start

You need Go and the [BONNIE CLI](https://go-bonnie.dev/installation), a GitHub
token for the repository (see [Token](#token)), and an API key for the
decision model provider. The default is on
[OpenRouter](https://openrouter.ai); use a provider that supports typed decisions (see
[Configuration](#configuration)).

```sh
git clone https://github.com/mark3labs/agents.git
cd agents/github-triage
```

1. **Set the repo** in `triage.yaml`:

   ```yaml
   repo: your-org/your-repo
   ```

   For more than one, see [Several repositories](#several-repositories).

2. **Set credentials:** copy `.env.example` to `.env`, then fill in
   `GITHUB_TOKEN` and your model provider's key. It also lists the optional
   overrides.

   ```sh
   cp .env.example .env
   # GITHUB_TOKEN=...        see "Token" below
   # OPENROUTER_API_KEY=...  or your provider's key, for the decision model in triage.yaml
   ```

3. **Build and run:**

   ```sh
   bonnie build
   ./github-triage
   ```

4. **Check what it did** after the first poll:

   ```sh
   ./github-triage runs                       # one run per triaged PR
   ./github-triage runs show <run-id>         # decision on a miss and action summary
   ```

   `runs` reads the journal directly, so it works whether or not the agent is
   running.

It starts in **dry-run mode**: it works out everything but writes nothing to
GitHub. Check a few results, then set `dry_run: false` (or
`TRIAGE_DRY_RUN=false`). PRs triaged in dry-run mode are triaged again for
real after you switch.

## Token

Use a fine-grained token, ideally from a dedicated bot account, with access to
every repository the agent watches:

| Permission | Why |
| --- | --- |
| Pull requests: write | Read PRs, close them |
| Issues: write | Labels and comments |
| Actions: write | Approve workflow runs |
| Metadata: read | Required |

Maintainers' PRs are never auto-closed. If the token is your personal account,
your own PRs are exempt too. With a GitHub App token, set `GITHUB_BOT_LOGIN`
to the app's login.

## Configuration

Everything lives in [`triage.yaml`](triage.yaml), and each setting is
commented. The ones you're most likely to change:

| Setting | Default | What it does |
| --- | --- | --- |
| `decision_model` | `openrouter/typesafe/jev-1.14` | Decision model for the typed questions |
| `poll_cron` | `*/10 * * * *` | How often to poll (UTC) |
| `dry_run` | `true` | Write nothing to GitHub |
| `linked_issue.enabled` | `true` | Close PRs without a linked issue |
| `promotional.close_threshold` | `0.90` | How sure before closing as spam |
| `awaiting_author.nudge_after_days` | `7` | When to nudge; `0` turns nudges off |
| `ci.auto_approve` | `true` | Approve safe CI runs automatically |
| `ci.never_approve_paths` | `.github/**` | Changes here always need a human |
| `review_bots` | none | Bots whose review threads count, such as `coderabbitai[bot]` |
| `duplicates.enabled` | `true` | Flag likely duplicate PRs |
| `duplicates.comment` | a short note | Posted on a flagged PR; empty means label only |
| `exempt_labels` | `triage: keep open` | Add this label to a PR to stop auto-close |
| `labels` | — | The full label set; add your own area labels here |

Environment overrides: `GITHUB_REPO`, `TRIAGE_DRY_RUN` (applies to every
repository), `TRIAGE_DB` and `TRIAGE_CONFIG` (the config file path).

### Several repositories

To watch more than one repository, replace `repo` with a `repos` list:

```yaml
repos:
  - your-org/first
  - repo: your-org/second
    dry_run: false
    linked_issue: {enabled: false}
    maintainers: [alice]
```

An entry is a name, or a mapping with `repo:` and the settings that differ for
that repository. The rest of `triage.yaml` is shared: it applies to each
repository unless its entry says otherwise.

- Any setting can go in an entry except `decision_model`,
  `poll_cron` and `state_path`, which belong to the whole agent.
- In a section such as `ci:` or `promotional:`, an entry changes only the keys
  it names.
- A list, such as `labels:` or `exempt_labels:`, replaces the shared list
  whole. A repository with its own labels restates the full set, roles
  included.

One poll covers every repository, and each PR still gets its own run.
`max_prs_per_poll` counts per repository. A repository that can't be read (a
typo, or a token without access) doesn't stop the others: the error is logged,
and a poll with nothing else to start fails with it, so it shows in
`schedules history poll-prs`.

`GITHUB_REPO` takes one repository or several separated by commas, and
replaces the list in the file. A repository it names that has an entry under
`repos` keeps that entry's settings.

**Decision model.** `decision_model` is a `provider/model` string. Use a
supported decision model on OpenRouter, Vercel AI Gateway, Cloudflare Workers
AI or local Ollama. `kit update-models` refreshes the available models.

### Default labels

The defaults use a `type: …`, `area: …`, `status: …`, `triage: …` naming
scheme. Labels that already exist in the repo are used as they are; missing
ones are created on the first run that isn't a dry run. There are no area
labels by default. Add entries like these to the existing `labels` list:

```yaml
  - {name: "area: api", group: area, paths: ["api/**"]}
  - {name: "area: docs", group: area, paths: ["docs/**", "**/*.md"]}
```

Any matching changed file adds the area; existing areas are never removed.
`**` matches zero or more path segments. An existing configured type wins
(first in configuration order if several are present). Otherwise the worker
uses the sole configured type or asks the decision model to choose one.

### Renaming labels

No label name is hard-coded. The labels the agent applies itself are found by
their `role`, so you can rename one, or reuse a label your repo already has,
by editing its entry:

```yaml
labels:
  - {name: "waiting on author", role: awaiting-author, group: status, color: fbca04}
  - {name: "needs review",      role: awaiting-review, group: status, color: 0e8a16}
  - {name: "spam?",             role: possible-spam,   group: triage, color: e99695}
```

Each of these roles must be on exactly one label: `awaiting-author`, `awaiting-review`,
`possible-spam`, `ci-needs-review`, `closed-promotional`, `closed-no-issue`.
The agent won't start if one is missing or listed twice, and the error names
the role. Two more roles are optional:

- `ready-for-review`: without it, PRs that are ready get the awaiting-review
  label instead.
- `duplicate`: required while `duplicates.enabled` is true. The agent only
  ever adds this label, so one a maintainer put on stays.

Type and area labels have no role; the `type` and `area` groups mark them.

Two things to watch when adapting the label set to an existing repo:

- **Quote names that contain `": "` or a `?`**, for example
  `{name: "status: needs submitter response", role: awaiting-author, group: status}`.
  Unquoted, YAML can't read it.
- **Leave out labels you manage by hand** (such as "wontfix"), or put them in a
  group like `manual`. The agent removes labels in the `status` and `triage`
  groups when they no longer apply.

## Rules in detail

**Who is exempt from closing:** bots (such as dependabot), maintainers
(OWNER/MEMBER/COLLABORATOR or anyone listed in `maintainers`), anyone in
`exempt_authors`, and PRs carrying an `exempt_labels` label. Exempt PRs are
still labelled.

**What counts as a linked issue:** an issue GitHub links to the PR ("Fixes
#12" or the sidebar). With `accept_mentions: true`, a plain `#12`, `org/repo#12`
or an issue URL in the description also counts. Draft PRs aren't checked until
they're marked ready.

**Status** is set on every open PR that isn't a draft:

| Status | When |
| --- | --- |
| awaiting-author | Merge conflicts, failing CI, "changes requested", or open messages that the decision model judges are waiting on the author |
| awaiting-review | CI hasn't finished (or is waiting for approval), or the author has asked the maintainers a question that nobody has answered (`awaiting_review.threshold`) |
| ready-for-review | CI green, merges cleanly, nothing open. An author's reply that only says what changed counts as nothing open |

"Open messages" are maintainer comments, reviews and review threads newer than
the author's last commit or comment. They also include unresolved threads from
a `review_bots` account that the author hasn't replied to and that a newer
commit hasn't made outdated. Labels you change by hand stay until the PR
changes again.

**Duplicates.** Each PR is compared with older open PRs and with PRs merged in
the last `merged_lookback_days` days. The ones with the most overlap (shared
issue, changed files, title words), up to `max_candidates`, go to the decision
model. A likely duplicate is labelled and, unless `comment` is empty, gets one
comment naming the earlier PRs. It is never closed.

**CI approval** applies to workflow runs that GitHub holds for a maintainer to
approve, which happens with outside contributors' fork PRs. A run is approved
only when:

- the PR is not being closed,
- no file matches `ci.never_approve_paths`,
- the whole diff fits in `ci.max_diff_bytes`, so the model saw all of it,
- P(harmful) and P(obfuscated) are both below `ci.max_risk`.

Anything else gets "triage: ci needs review" for a human.

## HTTP API

The agent serves no HTTP API by default: it only polls GitHub, so nothing
needs to reach it, and no port is opened. The schedule clock still runs, and
`runs` still works, because it reads the journal directly.

Manual schedule triggers need the API. Chat is disabled. For local work, turn it on with `TRIAGE_HTTP_API=true`:

```sh
TRIAGE_HTTP_API=true ./github-triage --addr 127.0.0.1:8080
./github-triage schedules trigger poll-prs   # poll now; loopback callers only
./github-triage schedules history poll-prs
```

## Run it as a service

[`deploy/github-triage.service`](deploy/github-triage.service) is a sample
systemd unit. It runs the agent as its own user, restarts it on failure, and
stops it cleanly: on SIGTERM BONNIE drains the runs in progress, and anything
cut short resumes from the journal on the next start.

1. **Install the agent** in its own directory, owned by a dedicated user:

   ```sh
   sudo useradd --system --home /opt/github-triage --shell /usr/sbin/nologin triage
   sudo mkdir -p /opt/github-triage
   sudo cp github-triage triage.yaml .env /opt/github-triage/
   sudo chown -R triage:triage /opt/github-triage
   sudo chmod 600 /opt/github-triage/.env
   ```

2. **Install and start the unit:**

   ```sh
   sudo cp deploy/github-triage.service /etc/systemd/system/
   sudo systemctl daemon-reload
   sudo systemctl enable --now github-triage
   ```

3. **Check on it:**

   ```sh
   systemctl status github-triage
   journalctl -u github-triage -f                       # agent log
   sudo -u triage /opt/github-triage/github-triage runs # triage runs
   ```

   Run `runs` from inside `/opt/github-triage`, or pass `--journal
   /opt/github-triage/.bonnie`, so it finds the journal.

**Updating:** copy the new binary over the old one, then
`sudo systemctl restart github-triage`. Bump `Revision` in `main.go` first if
the rules changed (see Development).

**A different directory or user:** change `User`, `Group`, `WorkingDirectory`,
`ExecStart` and `ReadWritePaths` in the unit. If the directory is under
`/home`, also change `ProtectHome=yes` to `ProtectHome=read-only`, or the
service can't see its own files.

**Without root:** run it as a user service instead. Copy the unit to
`~/.config/systemd/user/`, delete the `User=` and `Group=` lines, set the
paths to your directory, change `WantedBy=` to `default.target`, then:

```sh
systemctl --user daemon-reload
systemctl --user enable --now github-triage
sudo loginctl enable-linger "$USER"   # keep it running after you log out
```

## Project layout

```
main.go               scheduler and host worker registration
triage.yaml           configuration and label set
deploy/               sample systemd unit
internal/triage/      Go worker, policy, decision cache, GitHub client and executor
```

## Development

```sh
go test -race ./...  # fake decision model, temporary SQLite, mock GitHub
go vet ./...
bonnie build
```

When changing the policy or dispatch format, bump the schedule revision
in `main.go` so BONNIE will not finish an old poll under new rules.

## Limits worth knowing

- Every repository shares one token. A fine-grained token belongs to one
  owner, so repositories under different owners need a token that reaches all
  of them, or one copy of the agent per owner.
- Each poll starts at most `max_prs_per_poll` (default 10) runs, so a large
  backlog drains over several polls.
- CI results and merge conflicts don't change a PR's "last updated" time, so
  every poll reads them for every open PR: about three REST calls per PR.
  It also checks thread and issue state via GraphQL per PR and normally makes
  one pending-workflow query per repository.
  With 100 open PRs and a 10-minute poll, the REST checks alone use about 1,800 of the token's
  5,000 calls per hour. Open PRs in every watched repository count together.
- With the API off (the default) there's no way to trigger a poll by hand;
  the next one runs on the cron. See [HTTP API](#http-api).
- The decision cache has no automatic expiry. To force a fresh assessment,
  stop the worker, back up the database, and clear `decision_cache`. This
  does not itself make unchanged PRs due.
- Comments and closes are safe to retry: before posting, it checks for its own
  hidden marker comment. GitHub delivery is still at least once, not exactly
  once.
