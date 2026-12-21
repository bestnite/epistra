import { test } from 'node:test';
import assert from 'node:assert/strict';
import { ResourceSlot } from '../src/lib/resource-slot.ts';

test('coalesce in-flight and fresh reads, including an empty response', async () => {
  const slot = new ResourceSlot(60_000);
  let calls = 0;
  const read = () => slot.read(async () => { calls++; return []; });
  const first = read();
  assert.equal(read(), first);
  assert.deepEqual(await first, []);
  assert.deepEqual(await read(), []);
  assert.equal(calls, 1);
});

test('a burst of invalidations needs just one follow-up, not one per event', async () => {
  const published = [];
  const slot = new ResourceSlot(60_000, (value) => published.push(value));
  let calls = 0;
  const response = slot.read(async () => ++calls);
  slot.invalidate();
  slot.invalidate();
  assert.equal(await response, 2);
  assert.deepEqual(published, [2]);
});

test('a write wins over an old response; failed revalidation retains the last value', async () => {
  const slot = new ResourceSlot(0);
  const request = slot.read(async () => 'old');
  slot.set('saved');
  assert.equal(await request, 'saved');
  const offline = async () => { throw new Error('offline'); };
  assert.equal(await slot.read(offline), 'saved');
  await assert.rejects(slot.read(offline, true), /offline/);
  assert.equal(slot.value, 'saved');
});

test('updating one mailbox cannot mark an expired mailbox list fresh', async () => {
  const slot = new ResourceSlot(60_000);
  slot.set(['a', 'b']);
  const version = slot.version;
  slot.invalidate();
  slot.replace(['a1', 'b']);
  assert.equal(slot.fresh, false);
  assert.ok(slot.version > version);
  assert.deepEqual(await slot.read(async () => ['a1', 'b2']), ['a1', 'b2']);
});

test('logout fences old responses even if a new login already has a request in flight', async () => {
  const published = [];
  const slot = new ResourceSlot(60_000, (value) => published.push(value));
  const old = slot.read(async () => 'secret');
  slot.clear();
  const current = slot.read(async () => 'current');
  await assert.rejects(old, /expired/);
  assert.equal(await current, 'current');
  assert.deepEqual(published, ['current']);
});
