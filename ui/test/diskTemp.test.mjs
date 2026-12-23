import test from 'node:test';
import assert from 'node:assert/strict';
import { DEFAULT_LIMITS, diskTempLimits, diskTempSeries } from '../src/lib/alertLimits.ts';
import { alertHref, revealOf } from '../src/lib/attention.ts';
import { tempPoints, tempRangeWords, tempScale } from '../src/lib/diskTemp.ts';

test('a disk gets the hard disk or the SSD limits, and its history goes by serial', () => {
  assert.deepEqual(diskTempLimits({ rotational: true }, DEFAULT_LIMITS), { warn: 55, critical: 60 });
  assert.deepEqual(diskTempLimits({ rotational: false }, { ...DEFAULT_LIMITS, ssdWarnC: 0 }), { warn: 0, critical: 80 });
  const nvme = { rotational: false, tempWarnC: 84, tempCriticalC: 88 };
  assert.deepEqual(diskTempLimits(nvme, DEFAULT_LIMITS), { warn: 84, critical: 88 });
  assert.deepEqual(diskTempLimits(nvme, { ...DEFAULT_LIMITS, nvmeOwnLimits: false }), { warn: 70, critical: 80 });
  assert.deepEqual(diskTempLimits(nvme, { ...DEFAULT_LIMITS, ssdWarnC: 0 }), { warn: 0, critical: 88 });
  assert.deepEqual(diskTempLimits({ rotational: false, tempWarnC: 1, tempCriticalC: 2 }, DEFAULT_LIMITS), { warn: 70, critical: 80 });
  assert.equal(diskTempSeries({ name: 'sda', serial: 'WD-123' }), 'disk_temp_c:WD-123');
  assert.equal(diskTempSeries({ name: 'sda', serial: '' }), 'disk_temp_c:sda');
});

test('the new disk alerts open the disk they name', () => {
  for (const what of ['temp', 'uncorrectable-errors', 'media-errors', 'link-errors']) {
    const a = { key: `disk:sdb:${what}`, source: 'storage', level: 'warning', message: 'x' };
    assert.equal(alertHref(a), '#/storage');
    assert.deepEqual(revealOf(a.key), { kind: 'disk', name: 'sdb' });
  }
});

test('the temperature chart keeps the warning limit in view, on round numbers', () => {
  // A cool disk: the axis reaches up to the 55 °C warning line.
  assert.deepEqual(tempScale(31, 37, 55), { lo: 30, hi: 60, ticks: [30, 40, 50, 60] });
  // No warning limit: just round numbers around the readings.
  assert.deepEqual(tempScale(34, 36, 0), { lo: 30, hi: 40, ticks: [30, 35, 40] });
  const pts = tempPoints([{ ts: 20, mean: 36.04, max: 37 }, { ts: 10, mean: 33.5, max: 34 }, { ts: 30, mean: 0, max: 0 }]);
  assert.deepEqual(pts, [{ ts: 10, c: 33.5 }, { ts: 20, c: 36 }]);
  assert.equal(tempRangeWords(pts), '34–36°C');
  assert.equal(tempRangeWords([{ ts: 1, c: 40 }]), '40°C');
  assert.equal(tempRangeWords([]), '');
});
