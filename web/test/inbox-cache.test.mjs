import { test } from 'node:test';
import assert from 'node:assert/strict';
import {
  InboxCache,
  inboxContextKey,
  INBOX_FRESH_MS
} from '../src/lib/inbox-cache.ts';

function row(id, overrides = {}) {
  const n = Number(id.replace(/\D/g, '')) || 0;
  return {
    id,
    mailboxId: 'mb1',
    providerId: id,
    folderIds: ['inbox'],
    subject: `Subject ${id}`,
    fromAddress: 'sender@example.test',
    receivedAt: new Date(Date.UTC(2026, 0, 1, 0, 0, n)).toISOString(),
    unread: false,
    flagged: false,
    mailboxName: 'Mailbox',
    mailboxEmail: 'mb1@example.test',
    ...overrides
  };
}

function page(rows, opts = {}) {
  const last = rows[rows.length - 1];
  const nextCursor = last ? { beforeTime: last.receivedAt, beforeId: last.id } : undefined;
  if (opts.threaded === false) {
    return { messages: rows, nextCursor, exhausted: opts.exhausted ?? false };
  }
  const threads = new Map();
  for (const item of rows) {
    const key = `${item.mailboxId}\u0000${item.threadKey || item.id}`;
    let thread = threads.get(key);
    if (!thread) {
      thread = {
        key,
        mailboxId: item.mailboxId,
        threadKey: item.threadKey || item.id,
        latestId: item.id,
        messageCount: 0,
        unreadCount: 0,
        flaggedCount: 0,
        hasAttachments: false,
        messages: []
      };
      threads.set(key, thread);
    }
    thread.messages.push(item);
    thread.latestId = item.id;
    thread.messageCount += 1;
    if (item.unread) thread.unreadCount += 1;
    if (item.flagged) thread.flaggedCount += 1;
  }
  return { messages: [], threads: Array.from(threads.values()), nextCursor, exhausted: opts.exhausted ?? false };
}

function ctx(overrides = {}) {
  return { mailboxId: 'mb1', folderId: '', folderRole: 'inbox', filter: 'all', ...overrides };
}

function deferred() {
  let resolve;
  let reject;
  const promise = new Promise((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms));
const flushCalibration = () => sleep(25);

function harness(responder, extra = {}) {
  const calls = [];
  let clock = 1_000_000;
  const subscribers = new Set();
  const notifications = [];
  const cache = new InboxCache({
    list: async (query) => {
      calls.push({ ...query });
      return responder(query);
    },
    subscribe: (handler) => {
      subscribers.add(handler);
      return () => subscribers.delete(handler);
    },
    now: () => clock,
    calibrationDelayMs: 2,
    ...extra
  });
  cache.subscribe((key, reason) => notifications.push({ key, reason }));
  return {
    cache,
    calls,
    notifications,
    advance: (ms) => { clock += ms; },
    emit: (event) => {
      for (const handler of Array.from(subscribers)) handler(event);
    },
    cleanup: () => cache.dispose()
  };
}

test('empty initial pages allow fallback; provider errors remain retryable', async () => {
  const pages = [
    page([]),
    { ...page([], { exhausted: true }), providerErrors: [{ mailboxId: 'mb1', error: 'offline' }] },
    page([row('m2')], { exhausted: true })
  ];
  const h = harness(() => pages.shift());
  try {
    h.cache.activate(ctx());
    const first = await h.cache.revalidateActive();
    assert.equal(first.loading, false);
    assert.equal(first.exhausted, false);
    const failed = await h.cache.loadMoreActive();
    assert.equal(failed.providerErrors.length, 1);
    assert.equal(failed.exhausted, false);
    const retry = await h.cache.loadMoreActive();
    assert.equal(retry.providerErrors.length, 0);
    assert.equal(retry.rows[0].id, 'm2');
    assert.equal(retry.exhausted, true);
  } finally { h.cleanup(); }
});

test('refreshing the same exhausted boundary does not repeat the provider read', async () => {
  const pages = [page([row('m2')]), page([], { exhausted: true }), page([row('m2')]), page([row('m1')])];
  const h = harness(() => pages.shift());
  try {
    h.cache.activate(ctx());
    await h.cache.revalidateActive();
    const end = await h.cache.loadMoreActive();
    assert.equal(end.nextCursor.beforeId, 'm2');
    assert.equal((await h.cache.revalidateActive({ force: true })).exhausted, true);
    await h.cache.loadMoreActive();
    assert.equal(h.calls.length, 3);
    assert.equal((await h.cache.revalidateActive({ force: true })).exhausted, false);
  } finally { h.cleanup(); }
});

test('fresh rows and empty results are served from cache; stale data refreshes in place', async () => {
  const pending = deferred();
  let next = false;
  const h = harness((query) => {
    if (query.mailboxId === 'mb2') return page([], { exhausted: true });
    return next ? pending.promise : page([row('m3'), row('m2')], { exhausted: false });
  });
  try {
    const a = ctx();
    const b = ctx({ mailboxId: 'mb2' });
    const initial = h.cache.activate(a, 2);
    assert.equal(initial.loaded, false);
    assert.equal(initial.loading, true);
    assert.deepEqual((await h.cache.revalidateActive()).rows.map((m) => m.id), ['m3', 'm2']);
    h.cache.activate(b, 2);
    const empty = await h.cache.revalidateActive();
    assert.equal(empty.exhausted, true);
    assert.deepEqual(empty.rows, []);
    h.cache.activate(a, 2);
    await h.cache.revalidateActive();
    h.cache.activate(b, 2);
    await h.cache.revalidateActive();
    assert.equal(h.calls.length, 2, 'fresh cached rows and empty results must not refetch');

    // Expired data stays visible while the silent refresh is in flight.
    h.advance(INBOX_FRESH_MS + 1);
    const stale = h.cache.activate(a, 2);
    assert.equal(stale.loaded, true);
    assert.equal(stale.loading, false);
    assert.deepEqual(stale.rows.map((m) => m.id), ['m3', 'm2']);
    next = true;
    const refresh = h.cache.revalidateActive();
    assert.equal(h.calls.length, 3);
    const during = h.cache.activeSnapshot();
    assert.equal(during.loaded, true);
    assert.equal(during.loading, false);
    assert.deepEqual(during.rows.map((m) => m.id), ['m3', 'm2']);
    pending.resolve(page([row('m4'), row('m3')], { exhausted: false }));
    const after = await refresh;
    assert.deepEqual(after.rows.map((m) => m.id), ['m4', 'm3', 'm2']);
    assert.equal(after.loaded, true);
  } finally {
    h.cleanup();
  }
});

test('in-flight revalidations are shared across repeated calls and context switches', async () => {
  const aPage = deferred();
  const bPage = deferred();
  const h = harness((query) => (query.mailboxId === 'mb1' ? aPage.promise : bPage.promise));
  try {
    h.cache.activate(ctx(), 2);
    const r1 = h.cache.revalidateActive();
    const r2 = h.cache.revalidateActive();
    assert.equal(h.calls.length, 1);
    h.cache.activate(ctx({ mailboxId: 'mb2' }), 2);
    const rb = h.cache.revalidateActive();
    h.cache.activate(ctx(), 2);
    const r3 = h.cache.revalidateActive();
    assert.equal(h.calls.length, 2);
    aPage.resolve(page([row('m2'), row('m1')], { exhausted: true }));
    bPage.resolve(page([row('m9', { mailboxId: 'mb2' })], { exhausted: true }));
    const [a1, a2, a3, b] = await Promise.all([r1, r2, r3, rb]);
    assert.deepEqual(a1.rows.map((m) => m.id), ['m2', 'm1']);
    assert.deepEqual(a2.rows.map((m) => m.id), ['m2', 'm1']);
    assert.deepEqual(a3.rows.map((m) => m.id), ['m2', 'm1']);
    assert.deepEqual(b.rows.map((m) => m.id), ['m9']);
  } finally {
    h.cleanup();
  }
});

test('a forced refresh runs another read after an in-flight refresh', async () => {
  const first = deferred();
  const second = deferred();
  let calls = 0;
  const h = harness(() => (++calls === 1 ? first.promise : second.promise), { calibrationDelayMs: 60_000 });
  try {
    h.cache.activate(ctx(), 2);
    const initial = h.cache.revalidateActive();
    const forced = h.cache.revalidateActive({ force: true });
    assert.equal(forced, initial, 'the running loop absorbs the forced request');
    assert.equal(h.calls.length, 1);
    first.resolve(page([row('m2')], { exhausted: true }));
    await sleep(0);
    assert.equal(h.calls.length, 2, 'the forced request must trigger a fresh read');
    second.resolve(page([row('m3')], { exhausted: true }));
    const [, refreshed] = await Promise.all([initial, forced]);
    assert.deepEqual(refreshed.rows.map((m) => m.id), ['m3']);
    assert.equal(h.cache.activeSnapshot().dirty, false);
  } finally { h.cleanup(); }
});

test('a busy list queues a forced refresh and coalesces concurrent forced calls', async () => {
  const first = deferred();
  const second = deferred();
  const third = deferred();
  let calls = 0;
  const h = harness(() => [first, second, third][calls++].promise, { calibrationDelayMs: 60_000 });
  try {
    h.cache.activate(ctx(), 2);
    const initial = h.cache.revalidateActive();
    const f1 = h.cache.revalidateActive({ force: true });
    const f2 = h.cache.revalidateActive({ force: true });
    assert.equal(f1, initial);
    assert.equal(f2, initial);
    first.resolve(page([row('m2')], { exhausted: true }));
    await sleep(0);
    assert.equal(h.calls.length, 2, 'two forced requests share one follow-up read');
    const f3 = h.cache.revalidateActive({ force: true });
    assert.equal(f3, initial);
    second.resolve(page([row('m2')], { exhausted: true }));
    await sleep(0);
    assert.equal(h.calls.length, 3, 'a forced request during the follow-up read runs once more');
    third.resolve(page([row('m4'), row('m2')], { exhausted: true }));
    const settled = await f3;
    assert.deepEqual(settled.rows.map((m) => m.id), ['m4', 'm2']);
    assert.equal(h.cache.activeSnapshot().dirty, false);
  } finally { h.cleanup(); }
});

test('events during a follow-up read keep scheduling refreshes until the list is stable', async () => {
  const responses = [deferred(), deferred(), deferred()];
  let calls = 0;
  const h = harness(() => responses[calls++].promise, { calibrationDelayMs: 60_000 });
  try {
    h.cache.activate(ctx(), 2);
    const refresh = h.cache.revalidateActive();
    h.emit({ kind: 'messages', ids: ['gone'], op: 'archive' });
    responses[0].resolve(page([row('m2')], { exhausted: true }));
    await sleep(0);
    assert.equal(h.calls.length, 2, 'a revision bump during a read triggers a follow-up');
    h.emit({ kind: 'messages', ids: ['gone'], op: 'archive' });
    responses[1].resolve(page([row('m2')], { exhausted: true }));
    await sleep(0);
    assert.equal(h.calls.length, 3, 'a second bump during the follow-up must not be dropped');
    responses[2].resolve(page([row('m3'), row('m2')], { exhausted: true }));
    const settled = await refresh;
    assert.deepEqual(settled.rows.map((m) => m.id), ['m3', 'm2']);
    assert.equal(h.cache.activeSnapshot().dirty, false);
    assert.equal(h.calls.length, 3, 'the loop stops once the list is stable');
  } finally { h.cleanup(); }
});

test('a calibration tick during an in-flight refresh still revalidates the dirty list', async () => {
  const first = deferred();
  const second = deferred();
  let calls = 0;
  const h = harness(() => (++calls === 1 ? first.promise : second.promise));
  try {
    h.cache.activate(ctx(), 2);
    const refresh = h.cache.revalidateActive();
    h.emit({ kind: 'messages', ids: ['gone'], op: 'archive' });
    await flushCalibration();
    assert.equal(h.calls.length, 1, 'the calibration tick coalesces into the running refresh');
    first.resolve(page([row('m2')], { exhausted: true }));
    await sleep(0);
    assert.equal(h.calls.length, 2, 'the refresh loop must still cover the dirty tick');
    second.resolve(page([row('m2')], { exhausted: true }));
    const settled = await refresh;
    assert.deepEqual(settled.rows.map((m) => m.id), ['m2']);
    assert.equal(h.cache.activeSnapshot().dirty, false);
  } finally { h.cleanup(); }
});

test('pagination deduplicates, stores in the origin context, and survives switches', async () => {
  const more = deferred();
  const h = harness((query) => {
    if (query.folderId === 'fld_b') return page([row('b2', { mailboxId: 'mb2' }), row('b1', { mailboxId: 'mb2' })], { exhausted: true });
    if (query.beforeId) return more.promise;
    return page([row('m5'), row('m4')], { exhausted: false });
  });
  try {
    h.cache.activate(ctx(), 2);
    await h.cache.revalidateActive();
    const p1 = h.cache.loadMoreActive();
    const p2 = h.cache.loadMoreActive();
    assert.equal(h.calls.length, 2);
    assert.equal(h.calls[1].fallback, true);
    assert.equal(h.calls[1].beforeId, 'm4');
    h.cache.activate(ctx({ mailboxId: 'mb2', folderId: 'fld_b' }), 2);
    const b = await h.cache.revalidateActive();
    assert.deepEqual(b.rows.map((m) => m.id), ['b2', 'b1']);
    more.resolve(page([row('m3'), row('m2')], { exhausted: false }));
    const [s1, s2] = await Promise.all([p1, p2]);
    assert.deepEqual(s1.rows.map((m) => m.id), ['m5', 'm4', 'm3', 'm2']);
    assert.deepEqual(s2.rows.map((m) => m.id), ['m5', 'm4', 'm3', 'm2']);
    assert.deepEqual(h.cache.activeSnapshot().rows.map((m) => m.id), ['b2', 'b1']);
    const back = h.cache.activate(ctx(), 2);
    assert.deepEqual(back.rows.map((m) => m.id), ['m5', 'm4', 'm3', 'm2']);
    await h.cache.revalidateActive();
    assert.equal(h.calls.length, 3);
  } finally {
    h.cleanup();
  }
});

test('multi-page calibration keeps older pages and drops removed rows', async () => {
  const pages = [
    page([row('m5'), row('m4')], { exhausted: false }),
    page([row('m3'), row('m2')], { exhausted: false }),
    page([row('m7'), row('m6'), row('m5'), row('m4')], { exhausted: false }),
    page([row('m7'), row('m6'), row('m5'), row('m3'), row('m2')], { exhausted: false })
  ];
  const h = harness(() => {
    const next = pages.shift();
    if (!next) throw new Error('unexpected list call');
    return next;
  });
  try {
    h.cache.activate(ctx(), 2);
    await h.cache.revalidateActive();
    await h.cache.loadMoreActive();
    assert.deepEqual(h.cache.activeSnapshot().rows.map((m) => m.id), ['m5', 'm4', 'm3', 'm2']);
    h.advance(INBOX_FRESH_MS + 1);
    h.cache.activate(ctx(), 2);
    const refreshed = await h.cache.revalidateActive();
    assert.equal(h.calls[2].limit, 4);
    assert.deepEqual(refreshed.rows.map((m) => m.id), ['m7', 'm6', 'm5', 'm4', 'm3', 'm2']);
    h.advance(INBOX_FRESH_MS + 1);
    h.cache.activate(ctx(), 2);
    const afterDelete = await h.cache.revalidateActive();
    assert.equal(h.calls[3].limit, 6);
    assert.deepEqual(afterDelete.rows.map((m) => m.id), ['m7', 'm6', 'm5', 'm3', 'm2']);
  } finally {
    h.cleanup();
  }
});

test('mutations update cached rows locally, calibrate once, and never resurrect in-flight deletes', async () => {
  const pendingMore = deferred();
  let unreadCalls = 0;
  let mode = 'initial';
  const h = harness((query) => {
    if (query.mailboxId === 'mb2') return page([row('x2', { mailboxId: 'mb2' })], { exhausted: false });
    if (query.filter === 'unread') {
      unreadCalls += 1;
      return unreadCalls === 1
        ? page([row('m3', { unread: true }), row('m2', { unread: true })], { exhausted: false })
        : page([row('m2', { unread: true }), row('m1', { unread: true })], { exhausted: false });
    }
    if (mode === 'more') return pendingMore.promise;
    return page([row('m4'), row('m3')], { exhausted: false });
  });
  try {
    h.cache.activate(ctx({ mailboxId: 'mb2' }), 2);
    await h.cache.revalidateActive();
    h.cache.activate(ctx(), 2);
    await h.cache.revalidateActive();
    const callsBefore = h.calls.length;
    h.emit({ kind: 'messages', ids: ['m3'], op: 'read' });
    assert.equal(h.cache.activeSnapshot().rows.find((m) => m.id === 'm3').unread, false);
    await flushCalibration();
    assert.equal(h.calls.length, callsBefore, 'flag-only update in the all list needs no calibration');

    h.cache.activate(ctx({ filter: 'unread' }), 2);
    await h.cache.revalidateActive();
    const beforeCalibration = h.calls.length;
    h.emit({ kind: 'messages', ids: ['m3'], op: 'read' });
    h.emit({ kind: 'messages', ids: ['m3'], op: 'read' });
    assert.deepEqual(h.cache.activeSnapshot().rows.map((m) => m.id), ['m2']);
    await flushCalibration();
    assert.equal(h.calls.length, beforeCalibration + 1, 'mutation burst coalesces to one calibration');
    assert.deepEqual(h.cache.activeSnapshot().rows.map((m) => m.id), ['m2', 'm1']);

    // Older page in flight while an archive lands: the stale response must not resurrect the row.
    h.cache.activate(ctx(), 2);
    await h.cache.revalidateActive();
    mode = 'more';
    const more = h.cache.loadMoreActive();
    h.emit({ kind: 'messages', ids: ['m3'], op: 'archive' });
    await flushCalibration();
    pendingMore.resolve(page([row('m3'), row('m2')], { exhausted: false }));
    const after = await more;
    assert.equal(after.rows.some((m) => m.id === 'm3'), false);
    assert.deepEqual(after.rows.map((m) => m.id), ['m4', 'm2']);
  } finally {
    h.cleanup();
  }
});

test('failures keep cached rows and cursors; retries recover', async () => {
  let phase = 'initial';
  const h = harness(() => {
    if (phase === 'initial') return page([row('m4'), row('m3')], { exhausted: false });
    if (phase === 'refresh') return Promise.reject(new Error('network down'));
    if (phase === 'more') return Promise.reject(new Error('page failed'));
    return page([row('m2'), row('m1')], { exhausted: true });
  });
  try {
    h.cache.activate(ctx(), 2);
    await h.cache.revalidateActive();
    const before = h.cache.activeSnapshot();
    phase = 'refresh';
    h.advance(INBOX_FRESH_MS + 1);
    const failed = await h.cache.revalidateActive();
    assert.equal(failed.loaded, true);
    assert.deepEqual(failed.rows.map((m) => m.id), ['m4', 'm3']);
    assert.deepEqual(failed.nextCursor, before.nextCursor);
    assert.ok(failed.error);
    phase = 'more';
    const afterMore = await h.cache.loadMoreActive();
    assert.ok(afterMore.moreError);
    assert.deepEqual(afterMore.rows.map((m) => m.id), ['m4', 'm3']);
    assert.deepEqual(afterMore.nextCursor, before.nextCursor);
    phase = 'ok';
    const retry = await h.cache.loadMoreActive();
    assert.equal(retry.moreError, null);
    assert.deepEqual(retry.rows.map((m) => m.id), ['m4', 'm3', 'm2', 'm1']);
    assert.equal(retry.exhausted, true);
  } finally {
    h.cleanup();
  }
});

test('initial failure exposes an error and retry loads rows', async () => {
  let fail = true;
  const h = harness(() => (fail ? Promise.reject(new Error('unavailable')) : page([row('m2'), row('m1')], { exhausted: true })));
  try {
    h.cache.activate(ctx(), 2);
    const failed = await h.cache.revalidateActive();
    assert.equal(failed.loaded, false);
    assert.equal(failed.loading, false);
    assert.ok(failed.error);
    fail = false;
    const ok = await h.cache.revalidateActive({ force: true });
    assert.equal(ok.loaded, true);
    assert.equal(ok.error, null);
    assert.deepEqual(ok.rows.map((m) => m.id), ['m2', 'm1']);
  } finally {
    h.cleanup();
  }
});

test('optimistic updates roll back only failed items and survive background refresh', async () => {
  const h = harness(() =>
    page([row('m4', { unread: true }), row('m3', { unread: true }), row('m2', { unread: true })], { exhausted: true })
  );
  try {
    h.cache.activate(ctx(), 3);
    await h.cache.revalidateActive();
    const read = h.cache.optimisticActive(['m4', 'm3'], 'read');
    assert.deepEqual(h.cache.activeSnapshot().rows.map((m) => [m.id, m.unread]), [['m4', false], ['m3', false], ['m2', true]]);
    read.rollback(['m3']);
    assert.deepEqual(h.cache.activeSnapshot().rows.map((m) => [m.id, m.unread]), [['m4', false], ['m3', true], ['m2', true]]);
    read.commit();
    for (const op of ['archive', 'move', 'trash', 'junk', 'not_junk']) {
      const remove = h.cache.optimisticActive(['m3', 'm2'], op);
      assert.ok(remove, op);
      assert.deepEqual(h.cache.activeSnapshot().rows.map((m) => m.id), ['m4']);
      remove.rollback();
      assert.deepEqual(h.cache.activeSnapshot().rows.map((m) => m.id), ['m4', 'm3', 'm2']);
    }
    assert.deepEqual(h.cache.activeSnapshot().rows.map((m) => m.id), ['m4', 'm3', 'm2']);
    h.emit({ kind: 'messages', ids: ['m3'], op: 'archive' });
    assert.deepEqual(h.cache.activeSnapshot().rows.map((m) => m.id), ['m4', 'm2']);
    assert.equal(h.cache.activeSnapshot().pendingOptimistic, 0);

    const flag = h.cache.optimisticActive(['m4'], 'flag');
    h.advance(INBOX_FRESH_MS + 1);
    h.cache.activate(ctx(), 3);
    const refreshed = await h.cache.revalidateActive();
    assert.equal(refreshed.rows.find((m) => m.id === 'm4').flagged, true);
    flag.rollback();
    assert.equal(h.cache.activeSnapshot().rows.find((m) => m.id === 'm4').flagged, false);
  } finally {
    h.cleanup();
  }
});

test('pending queue jobs overlay confirmed rows without deleting them', async () => {
  const h = harness(() =>
    page([row('m4', { unread: true }), row('m3', { unread: true }), row('m2')], { exhausted: true })
  );
  const job = (id, messageId, op, state = 'pending', mailboxId = 'mb1') => ({
    id,
    requestId: 'req',
    mailboxId,
    messageId,
    providerId: messageId,
    op,
    state,
    attempts: 0,
    createdAt: '2026-01-01T00:00:00Z',
    updatedAt: '2026-01-01T00:00:00Z'
  });
  try {
    h.cache.activate(ctx(), 3);
    await h.cache.revalidateActive();
    h.cache.setPendingJobs([
      job('j1', 'm4', 'read', 'pending'),
      job('j2', 'm3', 'archive', 'running'),
      job('j3', 'm2', 'flag', 'retry'),
      job('j4', 'm2', 'unflag', 'pending'),
      job('j5', 'm4', 'unread', 'pending', 'mb2')
    ]);
    assert.deepEqual(
      h.cache.activeSnapshot().rows.map((m) => [m.id, m.unread, m.flagged]),
      [['m4', false, false], ['m2', false, false]]
    );
    h.cache.setPendingJobs([job('j1', 'm4', 'read', 'succeeded')]);
    assert.deepEqual(
      h.cache.activeSnapshot().rows.map((m) => [m.id, m.unread]),
      [['m4', true], ['m3', true], ['m2', false]]
    );
    h.cache.setPendingJobs([]);
    assert.deepEqual(
      h.cache.activeSnapshot().rows.map((m) => [m.id, m.unread, m.flagged]),
      [['m4', true, false], ['m3', true, false], ['m2', false, false]]
    );
    assert.equal(h.cache.activeSnapshot().pendingOptimistic, 0);

    h.cache.activate(ctx({ filter: 'unread' }), 3);
    await h.cache.revalidateActive();
    h.cache.setPendingJobs([job('j1', 'm4', 'read', 'pending')]);
    assert.deepEqual(h.cache.activeSnapshot().rows.map((m) => m.id), ['m3', 'm2']);
    h.cache.setPendingJobs([]);
    assert.deepEqual(h.cache.activeSnapshot().rows.map((m) => m.id), ['m4', 'm3', 'm2']);
  } finally {
    h.cleanup();
  }
});

test('mail and mailboxes events dirty affected lists; reset and purge clear everything', async () => {
  const pending = deferred();
  let usePending = false;
  const h = harness((query) => {
    if (usePending) return pending.promise;
    if (query.mailboxId === 'mb2') return page([row('b2', { mailboxId: 'mb2' })], { exhausted: true });
    return page([row('m2')], { exhausted: true });
  });
  try {
    h.cache.activate(ctx(), 2);
    await h.cache.revalidateActive();
    h.cache.activate(ctx({ mailboxId: 'mb2' }), 2);
    await h.cache.revalidateActive();
    h.cache.activate(ctx({ mailboxId: '' }), 2);
    await h.cache.revalidateActive();
    h.emit({ kind: 'mail', mailboxId: 'mb2' });
    assert.equal(h.cache.snapshot(inboxContextKey(ctx())).dirty, false);
    assert.equal(h.cache.snapshot(inboxContextKey(ctx({ mailboxId: 'mb2' }))).dirty, true);
    assert.equal(h.cache.snapshot(inboxContextKey(ctx({ mailboxId: '' }))).dirty, true);
    h.cache.activate(ctx({ mailboxId: '' }), 2);
    await h.cache.revalidateActive();
    assert.equal(h.cache.snapshot(inboxContextKey(ctx({ mailboxId: '' }))).dirty, false);
    h.cache.activate(ctx({ mailboxId: 'mb2' }), 2);
    await h.cache.revalidateActive();
    h.emit({ kind: 'mailboxes', mailboxId: 'mb1' });
    assert.equal(h.cache.snapshot(inboxContextKey(ctx())).dirty, true);
    assert.equal(h.cache.snapshot(inboxContextKey(ctx({ mailboxId: 'mb2' }))).dirty, false);

    usePending = true;
    h.cache.activate(ctx(), 2);
    const refresh = h.cache.revalidateActive({ force: true });
    h.emit({ kind: 'purge' });
    assert.equal(h.cache.snapshot(inboxContextKey(ctx())), null);
    assert.equal(h.cache.activeContextKey, '');
    assert.ok(h.notifications.some((n) => n.reason === 'purge'));
    pending.resolve(page([row('m9'), row('m8')], { exhausted: true }));
    assert.deepEqual((await refresh).rows, []);
    assert.equal(h.cache.snapshot(inboxContextKey(ctx())), null);
    h.emit({ kind: 'reset' });
    assert.equal(h.cache.activeContextKey, '');
  } finally {
    h.cleanup();
  }
});

test('a folder id is distinct from a role, and a real empty refresh clears the tail', async () => {
  assert.notEqual(inboxContextKey(ctx()), inboxContextKey(ctx({ folderId: 'inbox' })));
  const pages = [page([row('m2')]), page([row('m1')], { exhausted: true }), page([], { exhausted: true })];
  const h = harness(() => pages.shift(), { maxRows: 1 });
  try {
    h.cache.activate(ctx(), 1);
    await h.cache.revalidateActive();
    assert.equal((await h.cache.loadMoreActive()).rows.length, 2);
    assert.deepEqual((await h.cache.revalidateActive({ force: true })).rows, []);
  } finally { h.cleanup(); }
});

test('context and row budgets evict the least recently used lists', async () => {
  const h = harness(
    (query) => page([row(`${query.mailboxId}-b`), row(`${query.mailboxId}-a`)], { exhausted: false }),
    { maxContexts: 2, maxRows: 4 }
  );
  try {
    const a = ctx({ mailboxId: 'mbA' });
    const b = ctx({ mailboxId: 'mbB' });
    const c = ctx({ mailboxId: 'mbC' });
    h.cache.activate(a, 2);
    await h.cache.revalidateActive();
    h.cache.activate(b, 2);
    await h.cache.revalidateActive();
    h.cache.activate(c, 2);
    await h.cache.revalidateActive();
    assert.equal(h.cache.snapshot(inboxContextKey(a)), null);
    assert.ok(h.cache.snapshot(inboxContextKey(b)));
    assert.ok(h.cache.snapshot(inboxContextKey(c)));
    const d = ctx({ mailboxId: 'mbD' });
    h.cache.activate(d, 2);
    await h.cache.revalidateActive();
    assert.equal(h.cache.snapshot(inboxContextKey(b)), null);
    assert.ok(h.cache.snapshot(inboxContextKey(d)));
    assert.ok((h.cache.snapshot(inboxContextKey(d)).rows.length ?? 0) <= 4);
  } finally {
    h.cleanup();
  }
});

test('limit is omitted until settings are ready; scroll is cached per context', async () => {
  const storage = new Map();
  const h = harness((query) => {
    if (query.beforeId) return page([row('m1')], { exhausted: true });
    if (query.mailboxId === 'mb2') return page([row('b1', { mailboxId: 'mb2' })], { exhausted: true });
    return page([row('m2'), row('m1')], { exhausted: false });
  }, {
    readScroll: (key) => storage.get(key) ?? 0,
    writeScroll: (key, top) => storage.set(key, top)
  });
  try {
    const a = ctx();
    h.cache.activate(a, undefined);
    await h.cache.revalidateActive();
    assert.equal('limit' in h.calls[0], false);
    assert.equal(h.calls[0].folderRole, 'inbox');
    h.cache.setLimit(25);
    h.cache.activate(a, 25);
    await h.cache.loadMoreActive();
    assert.equal(h.calls[1].limit, 25);
    h.cache.setScroll(inboxContextKey(a), 380);
    assert.equal(storage.get(inboxContextKey(a)), 380);
    h.cache.activate(ctx({ mailboxId: 'mb2' }), 25);
    await h.cache.revalidateActive();
    assert.equal(h.cache.activate(a, 25).scrollTop, 380);
  } finally {
    h.cleanup();
  }
});
