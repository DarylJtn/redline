# Hermes integration

Redline can dispatch deferred work to a remote Hermes Gateway instead of a local harness. The
Gateway owns the remote session and filesystem; Redline owns admission, allowance accounting, and
run history.

## Connect

Choose **Hermes** as the harness in an execution profile and import the current Hermes Desktop
connection. Redline reuses the Desktop-authenticated remote Gateway session, discovers its
profiles, projects, authenticated model catalogs, and existing scheduled jobs, and persists the
selected execution context.

Connection and agent-context records can be created, edited, and removed through the dashboard,
HTTP API, or MCP. Referenced records cannot be deleted.

## Run a task

A task can either start a new isolated Hermes session from its prompt or select an existing Hermes
job from the dashboard. Existing jobs should remain paused in Hermes while Redline owns admission;
this avoids Hermes' native schedule racing Redline's allowance-aware scheduler.

After triggering either form, Redline follows the remote session to a terminal state rather than
treating the initial Gateway response as completion. The external job and session IDs, actual
provider/model, final assistant output, lifecycle events, and reported input/output/cache token
totals are retained with the Redline run. Those observations are attributed to the provider and
model allowance selected by the execution profile, including separate model pools such as Fable.

Because the Gateway owns the remote filesystem, local prepare/finalize commands are disabled for
runtime-owned workspaces.

## Hermes versions

Redline asks the Gateway what it supports when it connects. Gateways that keep durable receipts
(tested with Hermes 1.1.2 and its default `dashboard.sessions: gateway`) get the behavior below.
Older versions, and `dashboard.sessions: legacy`, use the older protocol: a dropped connection ends
the run as unconfirmed.

- **Long work.** A run has no time limit. Redline reconnects when the connection drops and gives up
  after Hermes has been unreachable for 10 minutes.
- **Offline.** If Hermes cannot be reached at the start, the run fails with `no work was started`.
  While Hermes reports that its gateway is starting, Redline waits up to 90 seconds.
- **Retry.** A run whose ending Redline did not see fails with `Hermes outcome unconfirmed`.
  Retrying the task looks that session or job run up and follows it or returns its result. It starts
  again only if the earlier attempt ended without finishing. If Hermes itself lost track of the
  work, retries keep failing; check the session, then edit the prompt or create a new task. On the
  older protocol the first retry stops with a message to check, and the second starts again.
  If Redline stopped before it recorded which job run it started, any run of that job that has
  finished since then counts as the work.
- **Cancel.** `POST /v1/runs/{id}/cancel` stops the Hermes turn or job, then ends the run as failed.
  Work that had already finished when the stop reached Hermes is kept and recorded as completed.
  Hermes cancels a job, not one run of it, so Redline first checks that the live run is its own.
- **Hermes crashes.** A chat that was working when Hermes died ends as unconfirmed. An existing job
  ends with the verdict Hermes gives it after its restart, normally failed.
- **Sign-ins.** Hermes allows ten password sign-ins a minute from one address. A Redline run needs
  one, plus one for each reconnection. Above the limit a new run fails with `HTTP 429; no work was
  started`; a run already under way keeps trying.
- **Approvals.** Nobody watches a dispatched session. If Hermes asks for approval, a choice or a
  password, Redline refuses, stops the session and fails the run with the question in the error. It
  never approves. Hermes' own settings decide what it asks about: `approvals.mode: off`, `smart`
  mode and allowlists can let a command through without asking.

Sessions carry the Hermes source label `tool`, so Hermes leaves them out of its usual chat lists.

## Concurrency

Remote Hermes jobs must satisfy the selected runtime connection and agent context limits in
addition to provider and allowance-pool limits. The effective concurrency is the strictest
applicable provider, pool, connection, or context limit.

## Standalone credentials

Hermes connections can also reference standalone credentials without storing their contents in
Redline. Choose an environment-variable name or a protected JSON file (`0600`) containing one of:

```json
{"session_token":"the Hermes dashboard session token"}
```

```json
{"provider":"basic","username":"redline","password":"a strong password"}
```

Session-token connections use Hermes' `X-Hermes-Session-Token` HTTP contract and authenticated
WebSocket query. Basic credentials are exchanged through `/auth/password-login`; Redline retains
only the resulting in-memory cookie jar for that operation. Environment variables must be present
in the service process - launchd installations will usually find a protected credential file
simpler.

## Related

- [Execution profiles and tasks](profiles-and-tasks.md)
- [Scheduling](scheduling.md#automatic-dispatch)
