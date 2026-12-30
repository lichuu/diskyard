import test from 'node:test';
import assert from 'node:assert/strict';
import { answerOrder } from '../src/lib/latest.ts';

test('an answer is shown although a newer read is still on its way', () => {
  const order = answerOrder();
  const first = order.ask();
  const second = order.ask();
  assert.equal(first(), true);
  assert.equal(second(), true);
});

test('an answer is dropped once a newer one was shown', () => {
  const order = answerOrder();
  const first = order.ask();
  const second = order.ask();
  assert.equal(second(), true);
  assert.equal(first(), false);
});

test('forget drops what was asked before it, not after', () => {
  const order = answerOrder();
  const before = order.ask();
  order.forget();
  const after = order.ask();
  assert.equal(before(), false);
  assert.equal(after(), true);
});
