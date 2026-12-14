import test from 'node:test';
import assert from 'node:assert/strict';
import { driftConfirmOptions, driftExplanation, formatApplySharesOutcome } from '../src/lib/drift.ts';

test('drift explanation offers the action to admins only', () => {
  assert.equal(driftExplanation(true), 'Shares on this server do not match what is saved here.');
  assert.match(driftExplanation(false), /An administrator can put them back/);
  assert.doesNotMatch(driftExplanation(true), /administrator/);
});

test('confirm says what files change and what does not', () => {
  const one = driftConfirmOptions(1);
  assert.equal(one.confirmLabel, 'Put them back');
  assert.match(one.message, /from the 1 saved share\./);
  assert.match(one.message, /Changes made by hand to those settings are replaced/);
  assert.match(driftConfirmOptions(3).message, /3 saved shares/);
});

test('apply outcome reports success, warnings, failure and remaining drift', () => {
  assert.deepEqual(formatApplySharesOutcome({ applied: true, warnings: [] }, true), {
    ok: true,
    summary: 'Shares put back. They match again.',
    warnings: [],
  });

  const warned = formatApplySharesOutcome({ applied: true, warnings: ['  reload warning  ', ''] }, true);
  assert.equal(warned.ok, false);
  assert.match(warned.summary, /with 1 warning\./);
  assert.deepEqual(warned.warnings, ['reload warning']);

  const still = formatApplySharesOutcome({ applied: true, warnings: null }, false);
  assert.equal(still.ok, false);
  assert.match(still.summary, /still differs/);

  assert.equal(formatApplySharesOutcome({ applied: false }, false).summary, 'The shares were not put back.');
  assert.equal(formatApplySharesOutcome(null, true).ok, false);
});
