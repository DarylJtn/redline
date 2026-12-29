const { test, expect } = require('@playwright/test');
const { loadDashboard, loadMobileDashboard, dashboardFixture, candidatesFixture } = require('./harness');

const sharedProfiles = [
  { id: 'claude-worktree', provider_account_id: 'claude-main', harness_type: 'claude-code', workspace_provider: 'git-worktree' },
  { id: 'codex-full', provider_account_id: 'codex-main', harness_type: 'codex-cli', workspace_provider: 'git-worktree' },
  { id: 'elsewhere', provider_account_id: 'codex-main', harness_type: 'codex-cli', workspace_provider: 'git-worktree' },
];

function sharedDashboard() {
  const dashboard = dashboardFixture();
  dashboard.shared_profiles = ['claude-worktree', 'codex-full'];
  Object.assign(dashboard.tasks[0], { execution_profile_id: 'claude-worktree', provider_account_id: 'claude-main', harness_type: 'claude-code', shared_account_ids: ['claude-main', 'codex-main'] });
  return dashboard;
}

async function openShared(page, allowed) {
  const state = await loadDashboard(page, { dashboard: sharedDashboard(), profiles: sharedProfiles });
  Object.assign(state.tasks['audit-auth'], { execution_profile_id: 'claude-worktree', allowed_profile_ids: allowed });
  return state;
}
const saved = (state, method) => state.requests.find(item => item.method === method && item.path.startsWith('/v1/tasks'))?.body;

test('the AI choice is absent when no profiles are shared', async ({ page }) => {
  const state = await loadDashboard(page);
  await expect(page.locator('#tasks-body')).not.toContainText('Either AI');
  await expect(page.locator('#runs-list')).not.toContainText('ChatGPT');
  await page.locator('[data-task="audit-auth"]').click();
  await expect(page.locator('#task-ai-field')).toBeHidden();
  await page.getByRole('button', { name: 'Save changes' }).click();
  await expect.poll(() => saved(state, 'PATCH')).toBeTruthy();
  expect(saved(state, 'PATCH')).not.toHaveProperty('shared');
});

test('a shared job is one row naming both accounts, and runs name the AI', async ({ page }) => {
  await openShared(page, ['claude-worktree', 'codex-full']);
  await expect(page.locator('#tasks-body tr')).toHaveCount(1);
  await expect(page.locator('#tasks-body .tag')).toHaveText(['Either AI', 'claude-main', 'codex-main']);
  await expect(page.locator('#runs-list .activity-meta')).toContainText('ChatGPT · openai-codex');
});

test('a failed shared job gives sign-in advice for the AI that ran it', async ({ page }) => {
  const dashboard = sharedDashboard();
  dashboard.tasks[0].state = 'failed';
  Object.assign(dashboard.runs[0], { state: 'failed', error: '' });
  await loadDashboard(page, { dashboard, profiles: sharedProfiles });
  await expect(page.locator('#failure-alert')).toContainText('codex login');
});

test('new jobs start as Either AI', async ({ page }) => {
  const state = await openShared(page);
  await page.getByRole('button', { name: '+ New job' }).click();
  await expect(page.locator('#task-ai option')).toHaveText(['Either AI', 'Only Claude', 'Only ChatGPT']);
  await expect(page.locator('#task-ai')).toHaveValue('either');
  await page.locator('#task-name').fill('Shared');
  await page.locator('#task-prompt').fill('Go');
  await page.locator('#save-task').click();
  await expect.poll(() => saved(state, 'POST')).toMatchObject({ execution_profile_id: 'claude-worktree', shared: true });
});

test('Only ChatGPT moves the job to that profile and keeps it there', async ({ page }) => {
  const state = await openShared(page, ['claude-worktree', 'codex-full']);
  await page.locator('[data-task="audit-auth"]').click();
  await expect(page.locator('#task-ai')).toHaveValue('either');
  await page.locator('#task-ai').selectOption({ label: 'Only ChatGPT' });
  await expect(page.locator('#task-profile')).toHaveValue('codex-full');
  await page.getByRole('button', { name: 'Save changes' }).click();
  await expect.poll(() => saved(state, 'PATCH')).toMatchObject({ execution_profile_id: 'codex-full', shared: false });
});

test('an existing job kept to one AI stays that way as its profile changes', async ({ page }) => {
  await openShared(page);
  await page.locator('[data-task="audit-auth"]').click();
  await expect(page.locator('#task-ai')).toHaveValue('claude-worktree');
  await page.locator('#task-profile').selectOption('codex-full');
  await expect(page.locator('#task-ai')).toHaveValue('codex-full');
  await page.locator('#task-profile').selectOption('elsewhere');
  await expect(page.locator('#task-ai-field')).toBeHidden();
});

test('the phone page shows shared jobs, who runs them by hand, and who ran them', async ({ page }) => {
  const queue = candidatesFixture('codex-main', { eligible: true });
  queue.candidates[0].shared = true;
  await loadMobileDashboard(page, { dashboard: sharedDashboard(), candidates: { 'codex-main': queue, 'claude-main': queue } });
  await page.locator('#m-tab-queue').click();
  await expect(page.locator('[data-testid="candidate-audit-auth"]')).toContainText('Either AI · audit-auth');
  await expect(page.locator('[data-testid="candidate-fix-perf"]')).not.toContainText('Either AI');
  await page.locator('[data-testid="candidate-audit-auth"] [data-action="candidate-run"]').click();
  await expect(page.locator('#m-run-confirm-body')).toHaveText("Provider: claude-main (this job's first choice)");
  await page.keyboard.press('Escape');
  await page.locator('#m-tab-runs').click();
  await expect(page.locator('[data-testid="run-item-run-1"]')).toContainText('ChatGPT · openai-codex');
});
