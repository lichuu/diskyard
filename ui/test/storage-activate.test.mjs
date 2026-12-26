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
  // Ordinary non-destructive storage plans need no phrase.
  const scrubPlan = {
    kind: 'zfs',
    action: 'scrub_pool',
    destructive: false,
    confirmPhrase: 'scrub tank',
  };
  assert.equal(planRequiresTypedPhrase(scrubPlan), false);
  assert.equal(canExecutePlan(scrubPlan, '', now), true);

  // A missing plan never executes.
  assert.equal(canExecutePlan(null, 'activate /srv/imports', now), false);
});
