import test, { beforeEach, mock } from 'node:test';
import assert from 'node:assert/strict';

import { connectLive } from '../src/lib/live.ts';

let sources, page, told, connected, disconnect, serverId;

function event(type, id) {
  return Object.assign(new Event(type), { lastEventId: `run-${id}` });
}

class FakeEventSource extends EventTarget {
  static CLOSED = 2;
  readyState = 0;
  constructor() {
    super();
    sources.push(this);
  }
  opens() {
    this.readyState = 1;
    this.dispatchEvent(event('hello', serverId));
  }
  /** The connection breaks; a refused one is not tried again by the browser. */
  fails(refused = false) {
    this.readyState = refused ? 2 : 0;
    this.onerror();
  }
  says(topic) {
    this.dispatchEvent(event(topic, ++serverId));
  }
  close() {
    this.readyState = 2;
  }
}

const live = () => sources.filter((s) => s.readyState !== 2);

function look(visible) {
  page.hidden = !visible;
  page.dispatchEvent(new Event('visibilitychange'));
}

function start({ hidden = false } = {}) {
  page.hidden = hidden;
  disconnect = connectLive({
    onChange: (topic) => told.push(topic),
    onConnected: (c) => connected.push(c),
  });
}

beforeEach(() => {
  mock.timers.reset();
  mock.timers.enable({ apis: ['setTimeout', 'Date'], now: 1_000_000 });
  sources = [];
  told = [];
  connected = [];
  serverId = 7;
  page = new EventTarget();
  globalThis.document = page;
  globalThis.EventSource = FakeEventSource;
});

test('the first connection of a page being looked at asks for nothing more', () => {
  start();
  sources[0].opens();
  mock.timers.tick(5000);
  assert.deepEqual(told, []);
  assert.deepEqual(connected, [true]);
});

test('changes are told at once and by their topic while they are few', () => {
  start();
  sources[0].opens();
  const few = ['jobs', 'shares', 'users', 'jobs', 'config'];
  for (const [i, topic] of few.entries()) {
    sources[0].says(topic);
    assert.deepEqual(told, few.slice(0, i + 1));
  }
});

test('more changes wait half a second and are told as one, of everything if their topics differ', () => {
  start();
  sources[0].opens();
  for (let i = 0; i < 8; i++) sources[0].says('jobs');
  assert.equal(told.length, 5);
  mock.timers.tick(499);
  assert.equal(told.length, 5);
  mock.timers.tick(1);
  assert.deepEqual(told, Array(6).fill('jobs'));
  sources[0].says('jobs');
  sources[0].says('shares');
  mock.timers.tick(500);
  assert.equal(told.length, 7);
  assert.equal(told.at(-1), '');
});

test('a clock set back does not hold a change up', () => {
  start();
  sources[0].opens();
  for (let i = 0; i < 5; i++) sources[0].says('jobs');
  mock.timers.setTime(1000);
  sources[0].says('jobs');
  mock.timers.tick(500);
  assert.equal(told.length, 6);
});

test('a burst is told a few times, and its last change is never left out', () => {
  start();
  sources[0].opens();
  for (let i = 0; i < 20; i++) {
    sources[0].says('jobs');
    mock.timers.tick(100);
  }
  assert.ok(told.length >= 7 && told.length <= 9, `told ${told.length} times`);
  sources[0].says('shares');
  mock.timers.tick(1000);
  assert.notEqual(told.at(-1), 'jobs');
});

test('a hidden page holds no connection, and catches up once on what it missed', () => {
  start();
  sources[0].opens();
  look(false);
  assert.equal(live().length, 0);
  mock.timers.tick(60_000);
  assert.equal(sources.length, 1);
  serverId += 3;
  look(true);
  assert.equal(live().length, 1);
  assert.deepEqual(told, []);
  sources[1].opens();
  mock.timers.tick(5000);
  assert.deepEqual(told, ['']);
});

test('a page shown again asks for nothing when nothing changed', () => {
  start();
  sources[0].opens();
  sources[0].says('jobs');
  mock.timers.tick(1000);
  for (let i = 0; i < 20; i++) {
    look(false);
    look(true);
    if (i % 3) live()[0].opens();
    mock.timers.tick(100);
  }
  assert.equal(live().length, 1);
  assert.deepEqual(told, ['jobs']);
});

test('a change that was not told yet when the page was hidden is told on return', () => {
  start();
  sources[0].opens();
  for (let i = 0; i < 6; i++) sources[0].says('jobs');
  look(false);
  mock.timers.tick(5000);
  assert.equal(told.length, 5);
  look(true);
  sources[1].opens();
  assert.equal(told.length, 6);
  assert.equal(told.at(-1), '');
});

test('a page hidden before its first connection was up catches up on return', () => {
  start();
  look(false);
  look(true);
  sources[1].opens();
  mock.timers.tick(20);
  assert.deepEqual(told, ['']);
});

test('a page opened in the background connects when it is first looked at', () => {
  start({ hidden: true });
  mock.timers.tick(5000);
  assert.equal(sources.length, 0);
  look(true);
  sources[0].opens();
  mock.timers.tick(20);
  assert.deepEqual(told, ['']);
});

test('switching back and forth while much changes does not pile up', () => {
  start();
  sources[0].opens();
  for (let i = 0; i < 20; i++) {
    look(false);
    serverId += 1;
    look(true);
    live()[0].opens();
    mock.timers.tick(100);
  }
  assert.ok(told.length <= 9, `told ${told.length} times in 2 s`);
});

test('a lost connection is made up for when the browser has it back', () => {
  start();
  sources[0].opens();
  sources[0].fails();
  mock.timers.tick(5000);
  assert.deepEqual(told, []);
  assert.equal(sources.length, 1, 'the browser reconnects by itself');
  sources[0].opens();
  mock.timers.tick(20);
  assert.deepEqual(told, ['']);
  assert.deepEqual(connected, [true, false, true]);
});

test('a refused connection is tried again, less and less often', () => {
  start();
  sources[0].fails(true);
  mock.timers.tick(2999);
  assert.equal(sources.length, 1);
  mock.timers.tick(1);
  assert.equal(sources.length, 2);
  for (let i = 0; i < 10; i++) {
    live()[0]?.fails(true);
    mock.timers.tick(30_000);
  }
  const before = sources.length;
  sources.at(-1).fails(true);
  mock.timers.tick(29_999);
  assert.equal(sources.length, before);
  mock.timers.tick(1);
  sources.at(-1).opens();
  mock.timers.tick(20);
  assert.deepEqual(told, ['']);
});

test('a connection nothing comes through any more is replaced', () => {
  start();
  sources[0].opens();
  for (let i = 0; i < 10; i++) {
    mock.timers.tick(25_000);
    sources[0].dispatchEvent(event('ping', serverId));
  }
  assert.equal(sources.length, 1, 'a quiet server that still says something is left alone');
  mock.timers.tick(60_000);
  assert.equal(sources.length, 2);
  assert.equal(live().length, 1);
  sources[1].opens();
  mock.timers.tick(20);
  assert.deepEqual(told, ['']);
});

test('while the server is away a page tries rarely, and one hidden not at all', () => {
  start();
  sources[0].opens();
  for (let t = 0; t < 300; t++) {
    if (sources.at(-1).readyState !== 2) sources.at(-1).fails(true);
    mock.timers.tick(1000);
  }
  assert.ok(sources.length <= 15, `${sources.length} connections in 5 minutes`);
  look(false);
  const before = sources.length;
  mock.timers.tick(300_000);
  assert.equal(sources.length, before);
  assert.deepEqual(told, []);
});

test('a browser that does not say whether a page is hidden stays connected', () => {
  start({ hidden: null });
  sources[0].opens();
  sources[0].says('jobs');
  mock.timers.tick(20);
  assert.deepEqual(told, ['jobs']);
  assert.equal(live().length, 1);
});

test('after disconnecting nothing connects or is told', () => {
  start();
  sources[0].opens();
  for (let i = 0; i < 6; i++) sources[0].says('jobs');
  disconnect();
  look(false);
  look(true);
  mock.timers.tick(60_000);
  assert.equal(sources.length, 1);
  assert.equal(live().length, 0);
  assert.equal(told.length, 5);
});
