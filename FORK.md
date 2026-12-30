# About this fork

This is DarylJtn's fork of [croutoncreations/redline](https://github.com/croutoncreations/redline).
It runs on a home server with Docker and Portainer.

## Goal: stay level with the latest upstream release

- **Follow releases only.** The base is the commit of the newest upstream release tag
  (`vX.Y.Z`). Do not merge unreleased commits from upstream `main`.
- **Current base: v0.1.14** (`f0810f0e`, 21 December 2026).
- **Work on `working`.** It holds the release plus this fork's changes.
  `main` is an old copy of upstream's unreleased code: do not build on it, and do not use
  GitHub's **Sync fork** button.
- **Keep the fork's own changes few and small,** so each new release is easy to move to. If a
  release includes the same fix, drop ours.

To see whether there is a newer release:

```bash
git ls-remote --tags https://github.com/croutoncreations/redline.git 'v*'
```

To see what this fork adds: `git log --oneline v0.1.14..working` (fetch upstream tags first).

## What this fork adds

| Change | Why |
|---|---|
| Dashboard access over HTTP from the private home network | It runs in a container and is opened from other devices |
| Job logs that update while a job runs | The log was blank until the job ended |
| Optional late-window rule: jobs wait until near the end of the 5-hour window | The owner's own work gets the allowance first. Its database column has no migration number on purpose |
| Optional shared jobs: Claude or ChatGPT can take the same queued job | One queue, done by whichever has allowance to spare. Its two database columns have no migration numbers either |
| Optional limited keys for assistants, with MCP over HTTP at `/mcp` | Hermes can read the backlog and add drafts without a key that controls everything. Its two tables have no migration numbers either |
| Password sign-in for the dashboard, with a page of signed-in devices | Pairing needed a one-time link made inside the container. Its table has no migration number either |
| Homepage split into Inbound (to do) and Outbound (done), with Cancel and Restore for jobs | One mixed table was hard to read. A cancelled job is a disabled job with a time in `cancelled_at`, which has no migration number either |
| Docker image with both Codex and Claude Code | Jobs use both |
| Automatic build and Portainer deployment | Pushing is the only step |

## Moving to a new release

1. Read the release notes, and check for new database migrations in `internal/store`.
2. On a test branch, put this fork's changes on top of the new release tag.
3. Run the tests. The home network access has few tests, so also check it by hand.
4. If there are migrations, copy Redline's data folder before deploying. There is no undo.
5. Update **Current base** above, then update `working`.

## Deployment

Pushing to `working` tests, publishes `:latest` and tells Portainer to update.
**This restarts Redline and fails any running job,** so ask before pushing. Changes to
Markdown files alone do not deploy. Setup and going back: [deploy/portainer/README.md](deploy/portainer/README.md).

Keep it simple: one stack, one container, no extra helper services.

**Wanted later:** Redline finishes its running job before restarting for an update.

This repository is public. Keep server addresses, tokens and personal details out of it.
