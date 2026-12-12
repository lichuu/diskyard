import test from 'node:test';
import assert from 'node:assert/strict';
import { driftConfirmOptions, driftExplanation, formatApplySharesOutcome } from '../src/lib/drift.ts';

test('drift explanation offers the action to admins only', () => {
  assert.match(driftExplanation(true), /Re-applying writes the saved shares back/);
  assert.match(driftExplanation(false), /An administrator can re-apply/);
  assert.doesNotMatch(driftExplanation(false), /Re-applying writes/);
});

test('confirm says what files change and what does not', () => {
  const one = driftConfirmOptions(1);
  assert.equal(one.confirmLabel, 'Re-apply Shares');
  assert.match(one.message, /from the 1 saved share,/);
  assert.match(one.message, /Edits made by hand to those two files are replaced/);
  assert.match(driftConfirmOptions(3).message, /3 saved shares/);
});

test('apply outcome reports success, warnings, failure and remaining drift', () => {
  assert.deepEqual(formatApplySharesOutcome({ applied: true, warnings: [] }, true), {
    ok: true,
    summary: 'Shares re-applied. Samba and NFS now match the saved shares.',
    warnings: [],
  });

  const warned = formatApplySharesOutcome({ applied: true, warnings: ['  reload warning  ', ''] }, true);
  assert.equal(warned.ok, false);
  assert.match(warned.summary, /with 1 warning\./);
  assert.deepEqual(warned.warnings, ['reload warning']);

  const still = formatApplySharesOutcome({ applied: true, warnings: null }, false);
  assert.equal(still.ok, false);
  assert.match(still.summary, /still differ/);

  assert.equal(formatApplySharesOutcome({ applied: false }, false).summary, 'The shares were not applied.');
  assert.equal(formatApplySharesOutcome(null, true).ok, false);
});
