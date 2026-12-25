// gc-snsf.481: the /rerun-failed workflow. Each limit is run against its own script, with a fake GitHub
// that records every call.
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import test from 'node:test';

const workflow = readFileSync(new URL('../rerun-failed.yml', import.meta.url), 'utf8');
const script = workflow.split('          script: |\n')[1].replace(/^ {12}/gm, '');
const AsyncFunction = (async () => {}).constructor;
const main = new AsyncFunction('github', 'context', 'core', script);

const REPO = 'o/r';
const app = { login: 'hotxair-gascity[bot]', type: 'Bot' };
const person = { login: 'someone', type: 'User' };
const run = (over = {}) => ({
  id: 1, workflow_id: 10, name: 'tools-ci', event: 'pull_request', head_sha: 'a'.repeat(40), head_branch: 'fix/x',
  head_repository: { full_name: REPO }, status: 'completed', conclusion: 'failure', run_attempt: 1, html_url: 'https://run/1', ...over,
});
const jobs = [
  { name: 'ci / test', conclusion: 'failure', html_url: 'https://job/1', steps: [{ name: 'run tests', conclusion: 'failure' }] },
  { name: 'ci / lint', conclusion: 'success', html_url: 'https://job/2', steps: [] },
];

async function ask({ user = app, body = '/rerun-failed', runs = [run()], head = REPO, state = 'open', permission = 'read', onPr = true } = {}) {
  const calls = [];
  const answers = [];
  const api = (name, result) => Object.assign(async args => {
    calls.push([name, args]);
    return result(args);
  }, { result });
  const github = {
    paginate: async (method, args) => method(args),
    rest: {
      repos: { getCollaboratorPermissionLevel: api('permission', () => ({ data: { permission } })) },
      pulls: { get: api('pr', () => ({ data: { state, head: { sha: 'a'.repeat(40), ref: 'fix/x', repo: { full_name: head } } } })) },
      issues: { createComment: api('comment', ({ body }) => answers.push(body)) },
      actions: {
        listWorkflowRunsForRepo: api('runs', () => [...runs]),
        listJobsForWorkflowRunAttempt: api('jobs', () => jobs),
        reRunWorkflowFailedJobs: api('rerun', () => ({})),
      },
    },
  };
  const context = { repo: { owner: 'o', repo: 'r' }, payload: { issue: { number: 7, ...(onPr && { pull_request: {} }) }, comment: { body, user } } };
  await main(github, context, { info() {}, setFailed: message => assert.fail(message) });
  return { calls, answer: answers.join('\n'), reran: calls.filter(([n]) => n === 'rerun').map(([, a]) => a.run_id) };
}

test('the App reruns the failed jobs of the present head and is told the first failure', async () => {
  const { reran, answer, calls } = await ask();
  assert.deepEqual(reran, [1]);
  assert.equal(calls.find(([n]) => n === 'runs')[1].head_sha, 'a'.repeat(40));
  assert.equal(calls.find(([n]) => n === 'jobs')[1].attempt_number, 1);
  assert.match(answer, /Started the failed jobs[\s\S]*tools-ci[\s\S]*first failure: \[`ci \/ test`\]\(https:\/\/job\/1\) failure at step `run tests`/);
  assert.doesNotMatch(answer, /ci \/ lint/);
});

test('a repo member with write may ask; a stranger, another bot and a near miss get nothing', async () => {
  for (const permission of ['admin', 'write']) assert.deepEqual((await ask({ user: person, permission })).reran, [1]);
  for (const refused of [
    { user: person, permission: 'read' },
    { user: person, permission: 'none' },
    { user: { login: 'other-app[bot]', type: 'Bot' } },
    { user: { login: app.login, type: 'User' }, permission: 'read' },
    { body: '/Rerun-Failed' },
    { body: '/rerun-failed now' },
    { body: '/rerun-failed; rm -rf /' },
    { onPr: false },
  ]) {
    const { reran, answer } = await ask(refused);
    assert.deepEqual([reran, answer], [[], ''], JSON.stringify(refused));
  }
});

test('never for a fork or a closed PR', async () => {
  for (const [over, why] of [[{ head: 'stranger/r' }, /fork/], [{ state: 'closed' }, /not open/]]) {
    const { reran, answer } = await ask(over);
    assert.deepEqual(reran, []);
    assert.match(answer, why);
  }
  // Nor a run that came from a fork, from another branch, another head or another kind of event.
  const runs = [run({ head_repository: { full_name: 'stranger/r' } }), run({ head_branch: 'other' }),
    run({ head_sha: 'b'.repeat(40) }), run({ event: 'workflow_dispatch' }), run({ event: 'issue_comment' })];
  assert.deepEqual((await ask({ runs })).reran, []);
});

test('once for each run: a second failure is reported, with the first, and left standing', async () => {
  const { reran, answer } = await ask({ runs: [run({ run_attempt: 2 })] });
  assert.deepEqual(reran, []);
  assert.match(answer, /attempt 2, and a run is rerun once[\s\S]*first failure: \[`ci \/ test`\]/);
});

test('never cancels and never starts another workflow', async () => {
  // A replaced or still running workflow is left alone: a rerun there could cancel the newer run.
  for (const later of [{ conclusion: 'success' }, { status: 'in_progress', conclusion: null },
    { status: 'queued', conclusion: null, event: 'push' }]) {
    assert.deepEqual((await ask({ runs: [run(), run({ id: 2, ...later })] })).reran, [], JSON.stringify(later));
  }
  const { calls, reran } = await ask({ runs: [run(), run({ id: 3, workflow_id: 11, conclusion: 'success' }),
    run({ id: 4, workflow_id: 12, conclusion: 'cancelled' })] });
  assert.deepEqual(reran, [1, 4]);
  // Every call it makes: reads, one comment and the rerun of failed jobs.
  assert.deepEqual([...new Set(calls.map(([name]) => name))].sort(), ['comment', 'jobs', 'pr', 'rerun', 'runs']);
  assert.match((await ask({ runs: [run({ conclusion: 'success' })] })).answer, /Nothing to rerun/);
});

test('the workflow: a comment only, the two permissions, no checkout, no shell and no comment text in code', () => {
  assert.match(workflow, /\non:\n {2}issue_comment:[^\n]*\n {4}types: \[created\]\n\n/);
  assert.match(workflow, /\npermissions:\n {2}actions: write\n {2}pull-requests: write\n\njobs:\n/);
  assert.equal(workflow.match(/permissions:/g).length, 1);
  assert.equal(workflow.match(/uses:/g).length, 1);
  assert.match(workflow, /uses: actions\/github-script@[0-9a-f]{40} /);
  assert.doesNotMatch(workflow, /actions\/checkout|\brun:/);
  // No expression is pasted into the script, so comment text stays data.
  assert.equal(script.includes('${{'), false);
  assert.match(workflow, /cancel-in-progress: false\n/);
  assert.match(workflow, /timeout-minutes: 5\n/);
});
