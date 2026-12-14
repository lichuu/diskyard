import test from 'node:test';
import assert from 'node:assert/strict';

import { canExecutePlan, planRequiresTypedPhrase } from '../src/lib/storage.ts';

const now = Date.parse('2026-12-14T12:00:00Z');

// Folder-rule actions erase nothing, so they take one button, not a typed
// phrase. An expired plan still never runs.
test('a placement activation plan runs from one button', () => {
  const activatePlan = {
    kind: 'placement',
    action: 'activate',
    destructive: false,
    confirmPhrase: 'activate /srv/imports',
    expiresAt: '2026-12-14T12:10:00Z',
  };
  assert.equal(planRequiresTypedPhrase(activatePlan), false);
  assert.equal(canExecutePlan(activatePlan, '', now), true);
  const expired = { ...activatePlan, expiresAt: '2026-12-14T11:59:00Z' };
  assert.equal(canExecutePlan(expired, '', now), false);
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

test('move, drain and detach plans run from one button too', () => {
  for (const action of ['move', 'drain', 'detach']) {
    const plan = { kind: 'placement', action, destructive: false, confirmPhrase: `${action} /srv/imports`, expiresAt: '2026-12-14T12:10:00Z' };
    assert.equal(planRequiresTypedPhrase(plan), false, action);
    assert.equal(canExecutePlan(plan, '', now), true, action);
  }
});
