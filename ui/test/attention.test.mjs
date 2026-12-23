import test from 'node:test';
import assert from 'node:assert/strict';
import { thingsToLookAt } from '../src/lib/overview.ts';
import {
  FAILURE_HIDE_MS,
  alertHref,
  alertSubject,
  backAt,
  dismiss,
  isDismissed,
  keepCurrent,
  mergeAttention,
  noticeSubject,
  restore,
  revealOf,
} from '../src/lib/attention.ts';

const now = Date.parse('2026-12-14T12:00:00Z');
const well = { inSync: true, includeActive: true, smbActive: true, nfsActive: true, problems: [], shares: [] };
const unprotected = (n) => Array.from({ length: n }, (_, i) => ({ name: `s${i}`, status: 'at_risk' }));
const never = (n) => Array.from({ length: n }, (_, i) => `Btrfs filesystem fs${i} has never been scrubbed`);
const full = (level = 'critical') => ({
  key: 'pool:btrfs:btrfs-5509e150:space',
  source: 'storage',
  level,
  message: `Pool cache (btrfs) is ${level === 'critical' ? 98 : 91}% full (10.2 GiB free).`,
});

test('the bell holds the notices and the alerts, worst first', () => {
  const looks = thingsToLookAt({ ...well, problems: never(3), shares: unprotected(13) });
  const bell = mergeAttention(looks, [full()]);
  assert.deepEqual(
    bell.map((i) => [i.tone, i.text, i.href]),
    [
      ['broken', 'Pool cache (btrfs) is 98% full (10.2 GiB free).', '#/storage'],
      ['hold', '3 filesystems have never been scrubbed.', '#/storage'],
      ['hold', '13 shares are not backed up.', '#/protection'],
    ],
  );
});

test('an alert that says what a notice says is shown once, with the worse tone and the notice’s fix', () => {
  const looks = thingsToLookAt({ ...well, smbActive: false, inSync: false, problems: ['Disk sdc is failing: 8 reallocated sectors'] });
  const bell = mergeAttention(looks, [
    { key: 'service:samba:stopped', source: 'services', level: 'critical', message: 'Samba (smbd) is stopped, so 3 shares over SMB can’t be reached.' },
    { key: 'files:drift', source: 'services', level: 'warning', message: 'The Samba or NFS files don’t match the stored shares.' },
    { key: 'disk:sdc:failing', source: 'storage', level: 'critical', message: 'Disk sdc failed its SMART health check. Replace it.' },
    { key: 'job:j1:failed', source: 'jobs', level: 'warning', message: 'Job "Nightly" failed: exit 1' },
  ]);
  assert.equal(bell.length, 4);
  assert.deepEqual(
    bell.map((i) => [i.tone, i.text]),
    [
      ['broken', 'Disk sdc failed its SMART health check. Replace it.'],
      ['broken', 'Samba (smbd) is stopped, so 3 shares over SMB can’t be reached.'],
      ['hold', 'The Samba or NFS files don’t match the stored shares.'],
      ['hold', 'Job "Nightly" failed: exit 1'],
    ],
  );
  const drift = bell.find((i) => i.text.startsWith('The Samba'));
  assert.equal(drift.fix, 'shares');
  assert.equal(bell.find((i) => i.text.startsWith('Job')).href, '#/protection/jobs');
  // A warning alert does not soften a notice that already says it is broken.
  const softer = mergeAttention(thingsToLookAt({ ...well, problems: ['Disk sdc is failing: worn'] }), [
    { key: 'disk:sdc:warning', source: 'storage', level: 'warning', message: 'Disk sdc shows early signs of failure.' },
  ]);
  assert.deepEqual(softer.map((i) => i.tone), ['broken']);
});

test('filesystems never scrubbed stay one chore across both sources', () => {
  const zfs = { key: 'pool:zfs:tank:scrub-never', source: 'storage', level: 'warning', message: 'Pool tank (zfs) has never been scrubbed. Start a scrub.' };
  const three = mergeAttention(thingsToLookAt({ ...well, problems: never(3) }), [zfs]);
  assert.deepEqual(three.map((i) => i.text), ['4 filesystems have never been scrubbed.']);
  const two = mergeAttention(thingsToLookAt({ ...well, problems: never(1) }), [zfs]);
  assert.deepEqual(two.map((i) => i.text), ['2 filesystems have never been scrubbed.']);
  const one = mergeAttention([], [zfs]);
  assert.deepEqual(one.map((i) => i.text), [zfs.message]);
  // The same filesystem from both sources is still one.
  const same = mergeAttention(thingsToLookAt({ ...well, problems: never(1) }), [
    { ...zfs, key: 'pool:btrfs:fs0:scrub-never', message: 'Pool fs0 (btrfs) has never been scrubbed. Start a scrub.' },
  ]);
  assert.equal(same.length, 1);
});

test('what each source says is matched to the same subject', () => {
  for (const [text, subject] of [
    ['Windows and Mac sharing (SMB) is stopped.', 'service:samba'],
    ['Linux sharing (NFS) is stopped.', 'service:nfs'],
    ['Shares on this server do not match what is saved here.', 'files:drift'],
    ['Sharing is not set up yet. Run "diskyard setup" on the server.', 'samba:include'],
    ['Disk sda (serial X1) is failing: bad', 'disk:sda:health'],
    ['Disk sda shows early signs of failure: worn', 'disk:sda:health'],
    ['Disk sda temperature is high (58°C)', 'disk:sda:temp'],
    ['Btrfs filesystem btrfs-5509e150 was last scrubbed 40 days ago', 'pool:btrfs-5509e150:scrub-overdue'],
    ['ZFS pool tank: One or more devices has been removed', 'pool:tank:state'],
    ['3 shares are not backed up.', null],
    ['The backup of 2 shares has not been checked.', null],
  ]) {
    assert.equal(noticeSubject(text), subject, text);
  }
  // Every fixed notice thingsToLookAt writes is recognised.
  const all = thingsToLookAt({ ...well, smbActive: false, nfsActive: false, inSync: false, includeActive: false });
  assert.deepEqual(all.map((i) => noticeSubject(i.text)), ['service:samba', 'service:nfs', 'files:drift', 'samba:include']);
  for (const [key, subject] of [
    ['service:samba:missing', 'service:samba'],
    ['service:nfs:stopped', 'service:nfs'],
    ['service:samba:disabled', null],
    ['samba:include-missing', 'samba:include'],
    ['disk:sda:failing', 'disk:sda:health'],
    ['disk:sda:temp', 'disk:sda:temp'],
    ['pool:btrfs:btrfs-5509e150:scrub-overdue', 'pool:btrfs-5509e150:scrub-overdue'],
    ['pool:zfs:tank:state', 'pool:tank:state'],
    ['pool:btrfs:btrfs-5509e150:space', null],
  ]) {
    assert.equal(alertSubject(key), subject, key);
  }
  assert.equal(alertHref({ key: 'remote:r1:down', source: 'remotes', level: 'warning', message: '' }), '#/storage/remotes');
  assert.equal(alertHref({ key: 'placement:w1:view', source: 'placement', level: 'warning', message: '' }), '#/storage/folders');
});

test('a key stays while the item says the same thing and changes when it changes or gets worse', () => {
  const key = (facts, alerts = []) => mergeAttention(thingsToLookAt({ ...well, ...facts }), alerts).map((i) => i.key);
  assert.deepEqual(key({ problems: never(3) }), key({ problems: never(3) }));
  assert.notDeepEqual(key({ problems: never(3) }), key({ problems: never(4) }));
  assert.notDeepEqual(key({ shares: unprotected(13) }), key({ shares: unprotected(14) }));
  // An alert's free space moves every minute; its key does not.
  const moved = { ...full(), message: 'Pool cache (btrfs) is 98% full (10.1 GiB free).' };
  assert.deepEqual(key({}, [full()]), key({}, [moved]));
  // A warning that becomes a failure is new.
  assert.notDeepEqual(key({}, [full('warning')]), key({}, [full('critical')]));
  // Keys are short whatever the text says.
  for (const k of key({ problems: ['x'.repeat(2000)] })) assert.ok(k.length < 40, k);
});

test('a dismissed item stays away while unchanged and comes back when it changes', () => {
  const before = mergeAttention(thingsToLookAt({ ...well, problems: never(3) }), [full('warning')]);
  const list = dismiss([], before, now);
  assert.ok(before.every((i) => isDismissed(i, list, now)));
  assert.ok(before.every((i) => isDismissed(i, list, now + 90 * 24 * 3600_000)), 'a warning stays away for good');
  const after = mergeAttention(thingsToLookAt({ ...well, problems: never(4) }), [full('critical')]);
  assert.deepEqual(after.map((i) => isDismissed(i, list, now)), [false, false]);
});

test('something broken is put away for a day at most, even by a stored list', () => {
  const [broken] = mergeAttention([], [full('critical')]);
  const list = dismiss([], [broken], now);
  assert.equal(list[0].until, new Date(now + FAILURE_HIDE_MS).toISOString());
  assert.ok(isDismissed(broken, list, now + FAILURE_HIDE_MS - 1));
  assert.ok(!isDismissed(broken, list, now + FAILURE_HIDE_MS));
  // A stored list cannot silence it for good or for longer than a day.
  assert.ok(!isDismissed(broken, [{ key: broken.key }], now));
  assert.ok(!isDismissed(broken, [{ key: broken.key, until: new Date(now + 30 * FAILURE_HIDE_MS).toISOString() }], now));
  assert.equal(backAt(list[0].until, Date.parse('2026-12-14T08:00:00')), `until ${new Date(now + FAILURE_HIDE_MS).toLocaleTimeString([], { hour: 'numeric', minute: '2-digit' })} tomorrow`);
});

test('restore and keepCurrent bring items back and drop what no longer applies', () => {
  const items = mergeAttention(thingsToLookAt({ ...well, problems: never(3), shares: unprotected(2) }), [full()]);
  const list = dismiss([], items, now);
  assert.equal(list.length, 3);
  assert.deepEqual(restore(list, [items[0]]).map((d) => d.key), list.slice(1).map((d) => d.key));
  // The scrub chore is done: its dismissal goes, so a new one later shows.
  const later = mergeAttention(thingsToLookAt({ ...well, shares: unprotected(2) }), [full()]);
  assert.deepEqual(keepCurrent(list, later, now).map((d) => d.key), later.map((i) => i.key));
  // A day that is up goes too.
  assert.deepEqual(keepCurrent(list, later, now + FAILURE_HIDE_MS).map((d) => d.key), [later[1].key]);
});

test('SnapRAID lines and the SnapRAID alert are one notice, in the alert’s words', () => {
  for (const text of [
    'SnapRAID parity is out of date. Run a sync.',
    'SnapRAID parity could not be checked (exit code 1)',
    'SnapRAID: error reading /mnt/disk1',
    'SnapRAID parity parity is missing / not mounted',
    'SnapRAID data disk d1 is missing / not mounted',
  ]) {
    assert.equal(noticeSubject(text), 'pool:snapraid:state', text);
  }
  assert.equal(alertSubject('pool:snapraid:snapraid:state'), 'pool:snapraid:state');
  const looks = thingsToLookAt({
    ...well,
    problems: ['SnapRAID parity could not be checked (exit code 1)', 'SnapRAID data disk d1 is missing / not mounted'],
  });
  const lines = mergeAttention(looks, []);
  assert.deepEqual(lines.map((i) => [i.tone, i.text]), [['broken', 'SnapRAID data disk d1 is missing / not mounted']]);
  const bell = mergeAttention(looks, [
    { key: 'pool:snapraid:snapraid:state', source: 'storage', level: 'critical', message: 'SnapRAID parity is degraded' },
  ]);
  assert.deepEqual(bell.map((i) => [i.tone, i.text, i.href]), [['broken', 'SnapRAID parity is degraded', '#/storage']]);
  assert.deepEqual(bell[0].reveal, { kind: 'pool', name: 'snapraid' });
});

test('an item about shares keeps their names and leads to their group, with the same key', () => {
  const [item] = mergeAttention(thingsToLookAt({ ...well, shares: unprotected(2) }), []);
  assert.deepEqual(item.reveal, { kind: 'shares', name: 'not-backed-up' });
  assert.equal(item.group, 'not-backed-up');
  assert.deepEqual(item.shareNames, ['s0', 's1']);
  // The key comes from the words alone: other names, same dismissal.
  const [renamed] = mergeAttention([{ text: item.text, tone: 'hold', href: '#/protection' }], []);
  assert.equal(renamed.key, item.key);
});

test('an item names the pool, disk or job its page opens', () => {
  assert.deepEqual(revealOf('pool:zfs:tank:state'), { kind: 'pool', name: 'tank' });
  assert.deepEqual(revealOf('pool:tank:state'), { kind: 'pool', name: 'tank' });
  assert.deepEqual(revealOf('disk:sdb:warning'), { kind: 'disk', name: 'sdb' });
  assert.deepEqual(revealOf('job:j1:failed'), { kind: 'job', name: 'j1' });
  assert.equal(revealOf('files:drift'), undefined);
  assert.equal(revealOf(null), undefined);
  const bell = mergeAttention(thingsToLookAt({ ...well, problems: ['Disk sdb shows early signs of failure: worn'] }), [
    { key: 'job:j1:failed', source: 'jobs', level: 'warning', message: 'Job "Nightly" failed: exit 1' },
  ]);
  assert.deepEqual(bell.map((i) => i.reveal), [{ kind: 'disk', name: 'sdb' }, { kind: 'job', name: 'j1' }]);
});
