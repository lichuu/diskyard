import test from 'node:test';
import assert from 'node:assert/strict';
import { DirtyRegistry, formatUnsavedConfirm } from '../src/lib/dirtyState.ts';

test('DirtyRegistry tracks scoped and global dirty state', () => {
  const reg = new DirtyRegistry();
  assert.equal(reg.has(), false);
  assert.deepEqual(reg.labels(), []);

  reg.set('share-editor', true, 'Share editor');
  reg.set('system-config', true, 'Server settings');
  assert.equal(reg.has(), true);
  assert.equal(reg.has(['share-editor']), true);
  assert.equal(reg.has(['job-edit']), false);
  assert.equal(reg.has([]), false, 'an empty scope matches nothing');
  assert.deepEqual(reg.labels(['share-editor']), ['Share editor']);

  reg.discard(['share-editor']);
  assert.equal(reg.has(['share-editor']), false);
  assert.deepEqual(reg.labels(), ['Server settings']);

  reg.set('system-config', false, 'Server settings');
  assert.equal(reg.has(), false);
});

test('discard runs the callbacks of the discarded forms only', () => {
  const reg = new DirtyRegistry();
  const closed = [];
  reg.set('a', true, 'A', () => closed.push('a'));
  reg.set('b', true, 'B', () => closed.push('b'));
  reg.discard(['b']);
  assert.deepEqual(closed, ['b']);
  assert.equal(reg.has(['a']), true);
  reg.discard();
  assert.deepEqual(closed, ['b', 'a']);
  assert.equal(reg.has(), false);
});

test('clear and clearAll forget without running callbacks', () => {
  const reg = new DirtyRegistry();
  let ran = false;
  reg.set('a', true, 'A', () => { ran = true; });
  reg.set('b', true, 'B');
  reg.clear('a');
  assert.deepEqual(reg.labels(), ['B']);
  reg.clearAll();
  assert.equal(reg.has(), false);
  assert.equal(ran, false);
});

test('formatUnsavedConfirm names the forms once each', () => {
  const one = formatUnsavedConfirm(['Share editor']);
  assert.equal(one.title, 'Discard unsaved changes?');
  assert.match(one.message, /in Share editor\./);
  assert.equal(one.confirmLabel, 'Discard Changes');
  assert.equal(one.cancelLabel, 'Keep Editing');
  assert.equal(one.danger, true);

  const many = formatUnsavedConfirm(['Share editor', 'Folder permissions', 'Share editor']);
  assert.match(many.message, /in Share editor, Folder permissions\./);
  assert.equal(formatUnsavedConfirm([]).message, 'You have unsaved changes. If you leave now, they are lost.');
});
