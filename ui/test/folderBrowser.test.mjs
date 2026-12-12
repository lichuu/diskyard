import test from 'node:test';
import assert from 'node:assert/strict';
import {
  folderBreadcrumbs,
  parentFolderPath,
} from '../src/lib/folderBrowser.ts';

test('folderBreadcrumbs builds multi-level navigation back to the share roots', () => {
  const roots = ['/srv', '/mnt'];
  assert.deepEqual(folderBreadcrumbs('', roots), [{ label: 'Share roots', path: '' }]);

  assert.deepEqual(folderBreadcrumbs('/mnt/tank', roots), [
    { label: 'Share roots', path: '' },
    { label: '/mnt/tank', path: '/mnt/tank' },
  ]);

  assert.deepEqual(folderBreadcrumbs('/mnt/tank/family/photos', roots), [
    { label: 'Share roots', path: '' },
    { label: '/mnt/tank', path: '/mnt/tank' },
    { label: 'family', path: '/mnt/tank/family' },
    { label: 'photos', path: '/mnt/tank/family/photos' },
  ]);
});

test('parentFolderPath steps up one level and stops at the share roots', () => {
  const roots = ['/srv', '/mnt'];
  assert.equal(parentFolderPath('', roots), '');
  assert.equal(parentFolderPath('/mnt/tank', roots), '');
  assert.equal(parentFolderPath('/mnt/tank/family', roots), '/mnt/tank');
  assert.equal(parentFolderPath('/mnt/tank/family/photos', roots), '/mnt/tank/family');
});
