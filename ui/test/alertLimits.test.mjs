import test from 'node:test';
import assert from 'node:assert/strict';
import { DEFAULT_LIMITS, limitsToForm, parseLimitsForm } from '../src/lib/alertLimits.ts';

const form = (over = {}, diskErrors = true) => {
  const f = limitsToForm(DEFAULT_LIMITS, 24);
  return { ...f, values: { ...f.values, ...over }, diskErrors };
};

test('a limit at 0 reads as an empty field, which the form shows as Off', () => {
  const f = limitsToForm({ ...DEFAULT_LIMITS, ssdWarnC: 0, scrubDays: 0, poolFullDays: 0 }, 0);
  assert.equal(f.values.ssdWarnC, '');
  assert.equal(f.values.poolFullDays, '');
  assert.equal(f.values.scrubDays, '');
  assert.equal(f.values.remindHours, '');
  assert.equal(f.values.hddWarnC, '55');
  assert.equal(f.diskErrors, true);
  // No settings stored yet: the defaults.
  assert.equal(limitsToForm(undefined, 24).values.poolCriticalPct, '95');
});

test('the defaults parse back to themselves', () => {
  const p = parseLimitsForm(form());
  assert.ok(p.ok);
  assert.deepEqual(p.limits, DEFAULT_LIMITS);
  assert.equal(p.remindHours, 24);
});

test('an empty field or 0 turns that limit off', () => {
  const p = parseLimitsForm(form({ hddWarnC: '', ssdCriticalC: '0', scrubDays: '  ', poolFullDays: '', remindHours: '' }, false));
  assert.ok(p.ok);
  assert.equal(p.limits.hddWarnC, 0);
  assert.equal(p.limits.hddCriticalC, 60);
  assert.equal(p.limits.ssdCriticalC, 0);
  assert.equal(p.limits.scrubDays, 0);
  assert.equal(p.limits.poolFullDays, 0);
  assert.equal(p.limits.diskErrors, false);
  assert.equal(p.remindHours, 0);
});

test('a value out of range or not a whole number is caught at its field', () => {
  const p = parseLimitsForm(form({ hddWarnC: '24', ssdCriticalC: '121', poolWarnPct: '101', poolFullDays: '400', scrubDays: '366', remindHours: '1.5' }));
  assert.equal(p.ok, false);
  assert.deepEqual(p.errors, {
    hddWarnC: '25–100°C',
    ssdCriticalC: '25–120°C',
    poolWarnPct: '1–100%',
    poolFullDays: '1–365 days',
    scrubDays: '1–365 days',
    remindHours: 'Whole number',
  });
  // The edges are fine.
  assert.ok(parseLimitsForm(form({ hddWarnC: '25', hddCriticalC: '100', ssdCriticalC: '120', remindHours: '720' })).ok);
});

test('critical must be above warning when both are on', () => {
  const same = parseLimitsForm(form({ hddWarnC: '60', hddCriticalC: '60' }));
  assert.equal(same.ok, false);
  assert.deepEqual(same.errors, { hddCriticalC: 'Above warning' });
  const below = parseLimitsForm(form({ poolWarnPct: '95', poolCriticalPct: '90' }));
  assert.deepEqual(below.errors, { poolCriticalPct: 'Above warning' });
  // With either one off there is nothing to compare.
  assert.ok(parseLimitsForm(form({ hddWarnC: '70', hddCriticalC: '' })).ok);
  assert.ok(parseLimitsForm(form({ hddWarnC: '', hddCriticalC: '40' })).ok);
});
