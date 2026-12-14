import test from 'node:test';
import assert from 'node:assert/strict';

import { canExecutePlan, planRequiresTypedPhrase } from '../src/lib/storage.ts';

const now = Date.parse('2026-12-14T12:00:00Z');

// Activation changes what the machine serves without destroying anything, so
// the plan is labelled NON-DESTRUCTIVE but still always takes the typed
// confirmation phrase, and only an exact match may execute.
test('a placement activation plan requires the typed confirmation phrase', () => {
  const activatePlan = {
    kind: 'placement',
    action: 'activate',
    destructive: false,
    confirmPhrase: 'activate /srv/imports',
    expiresAt: '2026-12-14T12:10:00Z',
  };
  assert.equal(planRequiresTypedPhrase(activatePlan), true);
  assert.equal(canExecutePlan(activatePlan, '', now), false);
  assert.equal(canExecutePlan(activatePlan, 'activate', now), false);
  assert.equal(canExecutePlan(activatePlan, 'ACTIVATE /SRV/IMPORTS', now), false);
  assert.equal(canExecutePlan(activatePlan, '  activate /srv/imports  ', now), true);

  // An expired activation plan never executes, phrase or not.
  const expired = { ...activatePlan, expiresAt: '2026-12-14T11:59:00Z' };
  assert.equal(canExecutePlan(expired, 'activate /srv/imports', now), false);
});

test('other plans keep their existing phrase rules', () => {
  // Placement preview and ordinary non-destructive storage plans need no phrase.
  const previewPlan = {
    kind: 'placement',
    action: 'preview',
    destructive: false,
    confirmPhrase: 'preview /srv/imports',
  };
  const scrubPlan = {
    kind: 'zfs',
    action: 'scrub_pool',
    destructive: false,
    confirmPhrase: 'scrub tank',
  };
  assert.equal(planRequiresTypedPhrase(previewPlan), false);
  assert.equal(canExecutePlan(previewPlan, '', now), true);
  assert.equal(planRequiresTypedPhrase(scrubPlan), false);
  assert.equal(canExecutePlan(scrubPlan, '', now), true);

  // Destructive plans still require the phrase whatever the kind.
  const destroyPlan = {
    kind: 'zfs',
    action: 'destroy_pool',
    destructive: true,
    confirmPhrase: 'destroy tank',
  };
  assert.equal(planRequiresTypedPhrase(destroyPlan), true);
  assert.equal(canExecutePlan(destroyPlan, 'destroy tank', now), true);

  // A missing plan never executes.
  assert.equal(canExecutePlan(null, 'activate /srv/imports', now), false);
});

// Move, drain and detach all change what the machine serves or where its
// files live, so each takes the typed phrase even though nothing is
// destroyed. Pause and resume are saved-state changes, never plans.
test('the placement operate plans require the typed confirmation phrase', () => {
  for (const action of ['move', 'drain', 'detach']) {
    const plan = {
      kind: 'placement',
      action,
      destructive: false,
      confirmPhrase: `${action} /srv/imports`,
      expiresAt: '2026-12-14T12:10:00Z',
    };
    assert.equal(planRequiresTypedPhrase(plan), true, action);
    assert.equal(canExecutePlan(plan, '', now), false, action);
    assert.equal(canExecutePlan(plan, `${action} /srv/imports`, now), true, action);
  }
});