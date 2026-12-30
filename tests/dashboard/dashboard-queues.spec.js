const { test, expect } = require('@playwright/test');
const { loadDashboard, dashboardFixture } = require('./harness');

const ago = minutes => new Date(Date.parse('2026-07-20T19:00:00Z') - minutes * 60000).toISOString();

function queuesFixture() {
  const dashboard = dashboardFixture(), base = { ...dashboard.tasks[0], type: 'one_off' };
  const job = (id, state, more = {}) => ({ ...base, id, name: `Job ${id}`, state, enabled: state !== 'disabled', ...more });
  const run = (id, task_id, state, minutes, more = {}) => ({ id, task_id, provider_account_id: 'claude-main', state, started_at: ago(minutes + 5), completed_at: state === 'running' ? undefined : ago(minutes), ...more });
  dashboard.tasks = [
    job('waiting', 'queued'), job('retrying', 'queued'), job('failed', 'failed'), job('running', 'running'), job('draft', 'disabled'),
    job('done', 'completed', { last_completed_at: ago(30) }), job('old', 'completed', { last_completed_at: ago(9000) }),
    job('dropped', 'disabled', { cancelled_at: ago(10) }),
  ];
  dashboard.runs = [
    run('r-running', 'running', 'running', 0), run('r-failed', 'failed', 'failed', 3), run('r-retrying', 'retrying', 'failed', 20),
    run('r-done', 'done', 'completed', 30, { summary: '**Fixed** the `parser`, see [notes](https://example.com).' }), run('r-done-first', 'done', 'failed', 60),
  ];
  dashboard.unread_runs = 0;
  return dashboard;
}
const open = (page, dashboard = queuesFixture()) => loadDashboard(page, { dashboard, waitForReady: false });
const names = (page, list) => page.locator(`${list} .queue-name:visible`).evaluateAll(all => all.map(item => item.firstChild.textContent));

test('every job sits in the queue its state calls for', async ({ page }) => {
  await open(page);
  await expect(page.locator('#task-count')).toHaveText('4 to do · 1 failed');
  await expect(page.locator('#run-count')).toHaveText('2 finished · 1 cancelled');
  await expect(page.locator('.queue-group')).toHaveText(['Needs a look · 1', 'Running now · 1', 'Waiting · 2']);
  expect(await names(page, '#tasks-body')).toEqual(['Job failed', 'Job running', 'Job waiting', 'Job retrying']);
  expect(await names(page, '#runs-list')).toEqual(['Job dropped', 'Job done', 'Job old']);
  await expect(page.locator('#runs-list [data-task-row="dropped"]')).toContainText('Cancelled.');
  await expect(page.locator('#runs-list [data-run="r-done"]')).toContainText('Fixed the parser, see notes.');
  await expect(page.locator('#runs-list [data-task-row="old"]')).toContainText('Older job.');
});

test('drafts and switched-off jobs are folded away, and stay open through updates', async ({ page }) => {
  const dashboard = queuesFixture();
  await open(page, dashboard);
  await expect(page.getByText('Job draft')).toBeHidden();
  await page.getByText('Drafts and switched off · 1').click();
  await expect(page.getByText('Job draft')).toBeVisible();
  await page.evaluate(next => window.__redlineEventSources[0].emit('dashboard', next), { ...dashboard, unread_runs: 1 });
  await expect(page.locator('#run-count')).toContainText('1 new');
  await expect(page.getByText('Job draft')).toBeVisible();
});

test('failed and running jobs open their log, and a waiting job says its last try failed', async ({ page }) => {
  await open(page);
  await expect(page.locator('[data-task-row="retrying"]')).toContainText('Last try failed 20');
  await expect(page.locator('[data-task-row="waiting"]')).not.toContainText('Last try failed');
  for (const [name, run] of [['failed', 'r-failed'], ['running', 'r-running']]) {
    await page.getByRole('button', { name: `View log for Job ${name}` }).click();
    await expect(page.locator('#log-context')).toContainText(run);
    await expect(page.locator('#task-dialog')).toBeHidden();
    await page.locator('#logs-dialog').getByRole('button', { name: 'Close' }).click();
  }
});

test('a failed job that is retried and finishes moves to Outbound', async ({ page }) => {
  const dashboard = queuesFixture();
  await open(page, dashboard);
  await expect(page.locator('#tasks-body [data-task-row="failed"]')).toBeVisible();
  dashboard.tasks.find(task => task.id === 'failed').state = 'completed';
  dashboard.runs.unshift({ ...dashboard.runs[1], id: 'r-second', state: 'completed', completed_at: ago(0), summary: 'Worked the second time.' });
  await page.evaluate(next => window.__redlineEventSources[0].emit('dashboard', next), dashboard);
  await expect(page.locator('#runs-list [data-run="r-second"]')).toContainText('Worked the second time.');
  await expect(page.locator('#tasks-body [data-task-row="failed"]')).toHaveCount(0);
  await expect(page.locator('#task-count')).toHaveText('3 to do');
});

test('a job can be cancelled, and a cancelled job restored', async ({ page }) => {
  const state = await loadDashboard(page), sent = () => state.requests.filter(item => item.method === 'POST').map(item => item.path);
  await page.getByRole('button', { name: 'Manage Audit authentication' }).click();
  await page.getByRole('button', { name: 'Cancel job' }).click();
  await expect(page.locator('#task-dialog')).toBeHidden();
  expect(sent()).toContain('/v1/tasks/audit-auth/cancel');
  await page.getByRole('button', { name: 'Manage Audit authentication' }).click();
  await expect(page.locator('#toggle-task')).toBeHidden();
  await page.getByRole('button', { name: 'Restore job' }).click();
  await expect.poll(sent).toContain('/v1/tasks/audit-auth/restore');
});

test('a finished or running job cannot be cancelled', async ({ page }) => {
  const state = await loadDashboard(page);
  for (const status of ['completed', 'running']) {
    state.tasks['audit-auth'].state = status;
    await page.getByRole('button', { name: 'Manage Audit authentication' }).click();
    await expect(page.locator('#task-dialog')).toBeVisible();
    await expect(page.locator('#drop-task')).toBeHidden();
    await page.locator('#cancel-task').click();
  }
});
