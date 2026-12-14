import test from 'node:test';
import assert from 'node:assert/strict';

import {
  affectedShares,
  bestUnit,
  buildRuleFormBody,
  detachPlanBody,
  directionWords,
  drainChoices,
  drainPlanBody,
  emptyRuleForm,
  isStale,
  keepTierWords,
  movePlanBody,
  rowActions,
  ruleToForm,
  stateWords,
  toBytes,
  validateRuleForm,
} from '../src/lib/placementRules.ts';

test('sizes convert with the unit picker', () => {
  assert.equal(toBytes(16, 'GiB'), 16 * 1024 ** 3);
  assert.equal(toBytes(512, 'MiB'), 512 * 1024 ** 2);
  assert.deepEqual(bestUnit(16 * 1024 ** 3), { value: 16, unit: 'GiB' });
  assert.deepEqual(bestUnit(512 * 1024 ** 2), { value: 512, unit: 'MiB' });
  assert.deepEqual(bestUnit(0), { value: 0, unit: 'MiB' });
});

test('directions and states read as plain words', () => {
  assert.match(directionWords('off'), /Keep files where they land/);
  assert.match(directionWords('to_secondary'), /slower storage/);
  assert.match(directionWords('to_primary'), /fast storage/);
  assert.equal(directionWords('weird'), 'weird');
  assert.equal(stateWords('draft'), 'Draft — not applied');
  assert.equal(stateWords('active'), 'Active');
});

test('a complete form builds exactly the rule the API takes', () => {
  const form = {
    ...emptyRuleForm(),
    clientPath: '/srv/imports',
    primaryDirs: ['/mnt/fast/imports', '  '],
    secondaryDirs: ['/mnt/archive/imports'],
    direction: 'to_secondary',
  };
  const { body, errors } = buildRuleFormBody(form);
  assert.deepEqual(errors, []);
  assert.deepEqual(body, {
    clientPath: '/srv/imports',
    primary: { directories: ['/mnt/fast/imports'], reserveBytes: 16 * 1024 ** 3 },
    secondary: { directories: ['/mnt/archive/imports'], reserveBytes: 16 * 1024 ** 3 },
    direction: 'to_secondary',
  });
});

test('reverse movement carries a recovery target, forward movement does not', () => {
  const base = {
    ...emptyRuleForm(),
    clientPath: '/srv/imports',
    primaryDirs: ['/mnt/fast/imports'],
    secondaryDirs: ['/mnt/archive/imports'],
  };
  const back = buildRuleFormBody({ ...base, direction: 'to_primary' });
  assert.deepEqual(back.errors, []);
  assert.equal(back.body.recoveryTargetBytes, 32 * 1024 ** 3);
  const forward = buildRuleFormBody({ ...base, direction: 'to_secondary' });
  assert.equal('recoveryTargetBytes' in forward.body, false);
});

test('the form catches the mistakes the server would refuse', () => {
  const base = {
    ...emptyRuleForm(),
    clientPath: '/srv/imports',
    primaryDirs: ['/mnt/fast/imports'],
  };
  assert.match(validateRuleForm({ ...base, direction: 'to_secondary' }).join('\n'), /second storage location/);
  assert.match(validateRuleForm({ ...base, clientPath: 'srv/imports' }).join('\n'), /full path/);
  assert.match(
    validateRuleForm({ ...base, clientPath: '/mnt/fast/imports', direction: 'off', primaryDirs: ['/mnt/fast/imports/inner'] }).join('\n'),
    /same folder or inside one another/,
  );
  assert.match(validateRuleForm({ ...base, primaryReserve: 0, secondaryDirs: ['/mnt/archive/imports'] }).join('\n'), /reserve above zero/);
  assert.match(
    validateRuleForm({
      ...base,
      secondaryDirs: ['/mnt/archive/imports'],
      direction: 'to_primary',
      recoveryTarget: 8,
    }).join('\n'),
    /recovery target/,
  );
  // A single fixed location may state no reserve at all.
  assert.deepEqual(validateRuleForm({ ...base, primaryReserve: 0 }), []);
});

test('a saved rule reads back into the form at its own units', () => {
  const form = ruleToForm({
    clientPath: '/srv/imports',
    primary: { directories: ['/mnt/fast'], reserveBytes: 2 * 1024 ** 3 },
    secondary: { directories: ['/mnt/archive'], reserveBytes: 1024 ** 3 },
    direction: 'to_secondary',
  });
  assert.equal(form.unit, 'GiB');
  assert.equal(form.primaryReserve, 2);
  assert.equal(form.secondaryReserve, 1);
  const miB = ruleToForm({
    clientPath: '/srv/imports',
    primary: { directories: ['/mnt/fast'], reserveBytes: 512 * 1024 ** 2 },
    direction: 'off',
  });
  assert.equal(miB.unit, 'MiB');
  assert.equal(miB.primaryReserve, 512);
});

// --- operating saved rules ---

test('each state offers exactly the actions the server would allow', () => {
  assert.deepEqual(rowActions('draft'), ['activate', 'edit', 'preview', 'delete']);
  assert.deepEqual(rowActions('active'), ['move', 'pause', 'drain', 'detach', 'preview']);
  assert.deepEqual(rowActions('paused'), ['resume', 'drain', 'detach', 'preview']);
  assert.deepEqual(rowActions('draining'), ['detach', 'preview']);
  // An unknown state offers nothing: the server is the authority.
  assert.deepEqual(rowActions('weird'), []);
});

test('affected shares are the folder’s own share and any inside it', () => {
  const shares = [
    { name: 'imports', path: '/srv/imports' },
    { name: 'nested', path: '/srv/imports/old' },
    { name: 'sibling', path: '/srv/import' },
    { name: 'parent', path: '/srv' },
  ];
  const hit = affectedShares(shares, '/srv/imports').map((s) => s.name);
  assert.deepEqual(hit, ['imports', 'nested']);
});

test('the drain choices name the directories each tier keeps', () => {
  const rule = {
    primary: { directories: ['/mnt/tank/imports'] },
    secondary: { directories: ['/mnt/disk1/imports'] },
  };
  const choices = drainChoices(rule);
  assert.deepEqual(choices.map((c) => c.value), ['primary', 'secondary']);
  assert.match(choices[0].label, /\/mnt\/tank\/imports/);
  assert.match(choices[1].label, /\/mnt\/disk1\/imports/);
});

test('a draining row says which tier keeps receiving new files', () => {
  const rule = {
    primary: { directories: ['/mnt/tank/imports'] },
    secondary: { directories: ['/mnt/disk1/imports'] },
  };
  assert.equal(
    keepTierWords(rule, 'secondary'),
    'New files keep landing on /mnt/disk1/imports.',
  );
  assert.equal(keepTierWords(rule, 'primary'), 'New files keep landing on /mnt/tank/imports.');
});

test('the operate plan bodies carry only what the server does not load itself', () => {
  const rec = { id: 'pl_1', revision: 4 };
  assert.deepEqual(movePlanBody(rec, false), {
    kind: 'placement',
    action: 'move',
    placement: { ruleId: 'pl_1', revision: 4, disconnectClients: true },
  });
  assert.deepEqual(movePlanBody(rec, true), {
    kind: 'placement',
    action: 'move',
    placement: { ruleId: 'pl_1', revision: 4, disconnectClients: true, stopNfsv3Exports: true },
  });
  assert.deepEqual(drainPlanBody(rec, 'secondary'), {
    kind: 'placement',
    action: 'drain',
    placement: { ruleId: 'pl_1', revision: 4, keepTier: 'secondary' },
  });
  assert.deepEqual(detachPlanBody(rec), {
    kind: 'placement',
    action: 'detach',
    placement: { ruleId: 'pl_1', revision: 4 },
  });
});

test('a 409 response is stale, anything else is not', () => {
  assert.equal(isStale({ response: { status: 409 } }), true);
  assert.equal(isStale({ response: { status: 400 } }), false);
  assert.equal(isStale({}), false);
  assert.equal(isStale(undefined), false);
});
