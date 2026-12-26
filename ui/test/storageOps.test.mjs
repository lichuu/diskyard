import test from 'node:test';
import assert from 'node:assert/strict';

import {
  activityLabel,
  followOperation,
  opStatusClass,
  opStatusLabel,
  opStepLabel,
  progressLabel,
  progressPercent,
  visibleOperations,
} from '../src/lib/storageOps.ts';

test('an operation status reads in plain words', () => {
  assert.equal(opStatusLabel('running'), 'Running');
  assert.equal(opStatusLabel('ok'), 'Finished');
  assert.equal(opStatusLabel('interrupted'), 'Interrupted');
  assert.equal(opStatusClass('failed'), 'bad');
  assert.equal(opStatusClass('running'), 'warn');
  assert.equal(opStatusClass('stopped'), '');
});

test('progress shows percent, time left and detail only when known', () => {
  assert.equal(progressLabel({ percent: 45.6, eta: '1h 2m', detail: '12G of 40G checked' }), '45.6% done, 1h 2m left · 12G of 40G checked');
  assert.equal(progressLabel({ percent: 25 }), '25% done');
  assert.equal(progressLabel({ detail: 'waiting' }), 'waiting');
  assert.equal(progressLabel(null), '');
  assert.equal(progressPercent({ percent: 130 }), 100);
  assert.equal(progressPercent({ eta: '1m' }), null);
});

test('the running step is named with its place in the plan', () => {
  const op = { id: 'a', status: 'running', summary: 'Scrub', step: 'Wait for the scrub to finish', stepIndex: 2, stepCount: 2, startedAt: '' };
  assert.equal(opStepLabel(op), 'Step 2 of 2: Wait for the scrub to finish');
  assert.equal(opStepLabel({ ...op, stepCount: 1, stepIndex: 1, step: 'Sync' }), 'Sync');
  assert.equal(opStepLabel({ ...op, status: 'ok' }), '');
});

test('pool activity from the machine reads in plain words', () => {
  assert.equal(activityLabel({ what: 'recovery', percent: 31, eta: '2h 3m' }), 'Rebuild: 31% done, 2h 3m left');
  assert.equal(activityLabel({ what: 'resync', detail: 'waiting for another array on the same disks' }), 'Resync running (waiting for another array on the same disks)');
  assert.equal(activityLabel(null), '');
});

test('running operations are always shown, then the latest finished ones', () => {
  const mk = (id, status) => ({ id, status, summary: id, stepCount: 1, startedAt: '' });
  const ops = [mk('a', 'ok'), mk('b', 'running'), mk('c', 'failed'), mk('d', 'ok')];
  assert.deepEqual(visibleOperations(ops, 2).map((o) => o.id), ['b', 'a']);
  const many = [mk('r1', 'running'), mk('r2', 'running'), mk('r3', 'running'), mk('x', 'ok')];
  assert.deepEqual(visibleOperations(many, 2).map((o) => o.id), ['r1', 'r2', 'r3']);
});

test('a running operation is read soon after the start, then every two seconds', async (t) => {
  t.mock.timers.enable({ apis: ['setTimeout', 'setInterval'] });
  let now = 0;
  const at = [];
  const stop = followOperation(async () => void at.push(now));
  const advance = async (ms) => {
    for (const end = now + ms; now < end; ) {
      now += 100;
      t.mock.timers.tick(100);
      await null;
      await null;
    }
  };
  await advance(6000);
  assert.deepEqual(at, [200, 400, 700, 1200, 2000, 4000, 6000]);
  stop();
  await advance(4000);
  assert.equal(at.length, 7);
});

test('early reads wait for an answer, the two-second reads do not', async (t) => {
  t.mock.timers.enable({ apis: ['setTimeout', 'setInterval'] });
  let reads = 0;
  const stop = followOperation(() => {
    reads += 1;
    return new Promise(() => {});
  });
  t.mock.timers.tick(1900);
  assert.equal(reads, 1);
  t.mock.timers.tick(2200);
  assert.equal(reads, 3);
  stop();
});
