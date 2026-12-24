import { test } from 'node:test';
import assert from 'node:assert/strict';
import { ResourceSlot } from '../src/lib/resource-slot.ts';

function deferred() {
  let resolve;
  let reject;
  const promise = new Promise((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

const tick = () => new Promise((resolve) => setTimeout(resolve, 0));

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

test('a forced read is not absorbed by an in-flight non-forced request', async () => {
  const published = [];
  const slot = new ResourceSlot(60_000, (value) => published.push(value));
  const slow = deferred();
  const forced = deferred();
  let normalCalls = 0;
  let forcedCalls = 0;
  const normal = slot.read(() => { normalCalls++; return slow.promise; });
  const force = slot.read(() => { forcedCalls++; return forced.promise; }, true);
  assert.equal(normalCalls, 1);
  assert.equal(forcedCalls, 0, 'the forced load waits for the in-flight request');
  assert.equal(force, normal, 'the forced call shares the running request chain');
  slow.resolve('old');
  await tick();
  assert.equal(forcedCalls, 1, 'one forced load follows the normal request');
  assert.equal(slot.value, 'old');
  forced.resolve('fresh');
  assert.equal(await force, 'fresh');
  assert.equal(await normal, 'fresh');
  assert.equal(slot.value, 'fresh');
  assert.deepEqual(published, ['old', 'fresh']);
});

test('concurrent forced reads coalesce into one follow-up request', async () => {
  const slot = new ResourceSlot(60_000);
  const slow = deferred();
  const forced = deferred();
  let calls = 0;
  const normal = slot.read(() => slow.promise);
  const f1 = slot.read(() => { calls++; return forced.promise; }, true);
  const f2 = slot.read(() => { calls++; return Promise.reject(new Error('duplicate')); }, true);
  assert.equal(f1, f2);
  assert.equal(calls, 0);
  slow.resolve('old');
  await tick();
  assert.equal(calls, 1);
  const f3 = slot.read(() => { calls++; return Promise.resolve('extra'); }, true);
  assert.equal(f3, f1);
  forced.resolve('fresh');
  assert.equal(await f1, 'fresh');
  assert.equal(await f2, 'fresh');
  assert.equal(await f3, 'fresh');
  assert.equal(await normal, 'fresh');
  assert.equal(calls, 1);
  assert.equal(slot.value, 'fresh');
});

test('a failed forced follow-up rejects and keeps the last value', async () => {
  const slot = new ResourceSlot(60_000);
  const slow = deferred();
  const normal = slot.read(() => slow.promise);
  const force = slot.read(() => Promise.reject(new Error('offline')), true);
  slow.resolve('old');
  await assert.rejects(force, /offline/);
  await assert.rejects(normal, /offline/);
  assert.equal(slot.value, 'old');
  assert.equal(slot.loading, false);
});

test('logout fences a queued forced read instead of retrying it', async () => {
  const slot = new ResourceSlot(60_000);
  const slow = deferred();
  let calls = 0;
  const normal = slot.read(() => { calls++; return slow.promise; });
  const force = slot.read(async () => { calls++; return 'stale-scope'; }, true);
  slot.clear();
  slow.resolve('old');
  await assert.rejects(normal, /expired/);
  await assert.rejects(force, /expired/);
  assert.equal(calls, 1);
  assert.equal(slot.value, undefined);
  assert.equal(slot.loading, false);
});
