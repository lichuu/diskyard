import test from 'node:test';
import assert from 'node:assert/strict';

import { buildJobSpec } from '../src/lib/helpers.ts';
import { buildJobUpdatePayload, jobToEditorState } from '../src/lib/jobEdit.ts';
import { choicesFor, jobGroup, jobWhat, movableFolders, moveWords } from '../src/lib/protection.ts';

// A scheduled move of a folder's finished files: where it sits in the new
// job flow, which folders it can pick, the spec it sends, and the line on
// its card.

const rules = [
  { id: 'pl_media', state: 'active', rule: { clientPath: '/srv/media', direction: 'to_secondary', secondary: { directories: ['/mnt/slow/media'] } } },
  { id: 'pl_back', state: 'paused', rule: { clientPath: '/srv/back', direction: 'to_primary', secondary: { directories: ['/mnt/slow/back'] } } },
  { id: 'pl_draft', state: 'draft', rule: { clientPath: '/srv/draft', direction: 'to_secondary', secondary: { directories: ['/mnt/slow/draft'] } } },
  { id: 'pl_off', state: 'active', rule: { clientPath: '/srv/off', direction: 'off', secondary: { directories: ['/mnt/slow/off'] } } },
  { id: 'pl_one', state: 'active', rule: { clientPath: '/srv/one', direction: 'to_secondary' } },
];

test('the move is an upkeep job, asked for in plain words', () => {
  const c = choicesFor('upkeep').find((x) => x.kind === 'placement.move');
  assert.deepEqual(c, {
    goal: 'upkeep',
    kind: 'placement.move',
    label: 'Move finished files to slow storage',
    hint: 'For a folder with fast and slow storage',
  });
  assert.equal(jobGroup('placement.move'), 'upkeep');
});

test('only saved folders with fast and slow storage and a direction can be picked', () => {
  assert.deepEqual(movableFolders(rules).map((r) => r.id), ['pl_media', 'pl_back']);
  assert.deepEqual(movableFolders([]), []);
  assert.equal(moveWords('to_secondary'), 'to slow storage');
  assert.equal(moveWords('to_primary'), 'to fast storage');
  assert.equal(moveWords('off'), '');
});

test('the spec names the rule, and an age only when one is set', () => {
  assert.deepEqual(buildJobSpec({ kind: 'placement.move', placementRuleId: 'pl_media' }, []), { ok: true, spec: { ruleId: 'pl_media' } });
  assert.deepEqual(buildJobSpec({ kind: 'placement.move', placementRuleId: ' pl_media ', placementMinAgeHours: 48 }, []), {
    ok: true,
    spec: { ruleId: 'pl_media', minAgeHours: 48 },
  });
  for (const bad of [
    { placementRuleId: '' },
    { placementRuleId: 'pl_media', placementMinAgeHours: -1 },
    { placementRuleId: 'pl_media', placementMinAgeHours: 1.5 },
    { placementRuleId: 'pl_media', placementMinAgeHours: 87601 },
  ]) {
    const r = buildJobSpec({ kind: 'placement.move', ...bad }, []);
    assert.equal(r.ok, false, JSON.stringify(bad));
  }
});

test('the card says which folder and where its files go', () => {
  assert.equal(jobWhat('placement.move', { ruleId: 'pl_media' }, [], rules), 'Moves finished files in /srv/media to slow storage');
  assert.equal(jobWhat('placement.move', { ruleId: 'pl_back' }, [], rules), 'Moves finished files in /srv/back to fast storage');
  assert.equal(jobWhat('placement.move', { ruleId: 'pl_gone' }, [], rules), 'Moves finished files in a folder');
  assert.equal(jobWhat('placement.move', { ruleId: 'pl_media' }), 'Moves finished files in a folder');
});

test('editing keeps the rule and sets or clears the age', () => {
  const job = { id: 'j1', name: 'Move media', kind: 'placement.move', schedule: '0 3 * * *', enabled: true, spec: { ruleId: 'pl_media', minAgeHours: 24 } };
  const state = jobToEditorState(job, [], []);
  assert.equal(state.placementRuleId, 'pl_media');
  assert.equal(state.placementMinAgeHours, 24);

  let out = buildJobUpdatePayload({ ...state, placementRuleId: 'pl_back', placementMinAgeHours: 0 });
  assert.equal(out.ok, true);
  assert.deepEqual(out.body.spec, { ruleId: 'pl_back' });
  out = buildJobUpdatePayload({ ...state, placementMinAgeHours: 72 });
  assert.deepEqual(out.body.spec, { ruleId: 'pl_media', minAgeHours: 72 });
  assert.equal(buildJobUpdatePayload({ ...state, placementRuleId: '' }).ok, false);
  assert.equal(buildJobUpdatePayload({ ...state, placementMinAgeHours: -3 }).ok, false);
});
