import { test } from 'node:test';
import assert from 'node:assert/strict';
import { registerHooks } from 'node:module';

const listeners = new Set();
globalThis.__readerCacheTestResources = {
  epoch: 0,
  subscribe(fn) {
    listeners.add(fn);
    return () => listeners.delete(fn);
  },
  async getSettings() {
    return { definitions: [], snapshot: { items: {} } };
  }
};

registerHooks({
  resolve(specifier, context, nextResolve) {
    if (specifier === '$lib/resources.svelte') {
      return {
        url: 'data:text/javascript,export const resources = globalThis.__readerCacheTestResources;',
        shortCircuit: true
      };
    }
    return nextResolve(specifier, context);
  }
});

const cache = await import('../src/lib/reader-cache.ts');

function emit(event) {
  for (const listener of Array.from(listeners)) listener(event);
}

function makeDetail(id, mailboxId = 'mb1', text = 'original') {
  return {
    message: {
      id,
      mailboxId,
      providerId: 'imap',
      folderIds: [],
      subject: `Subject ${id}`,
      fromAddress: 'sender@example.test',
      receivedAt: '2026-01-01T00:00:00Z',
      unread: true,
      flagged: false
    },
    viewer: {
      selectedMode: 'html',
      modes: ['html', 'text'],
      html: '<p>body</p>',
      simplifiedHtml: '',
      plainText: text,
      remote: { blocked: false, defaultPolicy: 'block', sites: [], images: [] },
      links: [],
      attachments: [],
      headers: [],
      shortcuts: {
        unsubscribe: { visible: false, options: [] },
        copyCode: { available: false },
        receipt: { requested: false, policy: 'never', alreadySent: false, canSend: false }
      },
      capabilities: {
        provider: 'imap',
        labels: false,
        move: false,
        archive: false,
        trash: false,
        flags: true,
        search: false,
        bodySearch: false,
        oneClickUnsubscribe: false,
        readReceipts: false,
        rawDownload: false,
        maxSendBytes: 0
      }
    }
  };
}

test('cache returns defensive copies and defaults', () => {
  cache.clearReaderCache();
  const source = makeDetail('copy');
  assert.equal(cache.putCachedDetail(source, cache.DEFAULT_READER_SETTINGS), true);
  source.viewer.plainText = 'mutated input';
  const hit = cache.getCachedDetail('copy');
  assert.equal(hit.detail.viewer.plainText, 'original');
  assert.equal(hit.fresh, true);
  hit.detail.viewer.plainText = 'mutated output';
  hit.detail.message.unread = false;
  const again = cache.getCachedDetail('copy');
  assert.equal(again.detail.viewer.plainText, 'original');
  assert.equal(again.detail.message.unread, true);
});

test('temporary grants and one-time remote state are never cached', () => {
  cache.clearReaderCache();
  const granted = makeDetail('granted');
  granted.temporaryGrant = true;
  assert.equal(cache.isCacheableDetail(granted), false);
  assert.equal(cache.putCachedDetail(granted, cache.DEFAULT_READER_SETTINGS), false);
  assert.equal(cache.getCachedDetail('granted'), null);

  const oneTime = makeDetail('one-time');
  oneTime.viewer.remote.sites = [{
    origin: 'https://cdn.example.test',
    host: 'cdn.example.test',
    count: 1,
    eligible: true,
    decision: 'block',
    reasons: [],
    oneTimeGranted: true
  }];
  assert.equal(cache.putCachedDetail(oneTime, cache.DEFAULT_READER_SETTINGS), false);
  assert.equal(cache.getCachedDetail('one-time'), null);

  const junk = makeDetail('junk');
  junk.message.junk = true;
  assert.equal(cache.putCachedDetail(junk, cache.DEFAULT_READER_SETTINGS), false);
  assert.equal(cache.getCachedDetail('junk'), null);
});

test('concurrent reads share one request, but writes and session changes fence late results', async () => {
  cache.clearReaderCache();
  let calls = 0;
  const load = async (id) => { calls++; return makeDetail(id); };
  const before = cache.readerCacheGeneration();
  const first = cache.readDetail('a', load);
  assert.equal(cache.readDetail('a', load), first);
  emit({ kind: 'messages', ids: ['a'], op: 'archive' });
  assert.equal(cache.isReaderCacheGenerationValid(before), false);
  const second = cache.readDetail('a', load);
  emit({ kind: 'reset' });
  await Promise.all([first, second, cache.readDetail('a', load)]);
  assert.equal(calls, 3);
});

test('message events update flags in place and drop removed messages', () => {
  cache.clearReaderCache();
  cache.putCachedDetail(makeDetail('m1'), cache.DEFAULT_READER_SETTINGS);
  emit({ kind: 'messages', ids: ['m1'], op: 'read' });
  assert.equal(cache.getCachedDetail('m1').detail.message.unread, false);
  emit({ kind: 'messages', ids: ['m1'], op: 'flag' });
  assert.equal(cache.getCachedDetail('m1').detail.message.flagged, true);
  emit({ kind: 'messages', ids: ['m1'], op: 'receipt' });
  assert.equal(cache.getCachedDetail('m1'), null);

  cache.putCachedDetail(makeDetail('m2'), cache.DEFAULT_READER_SETTINGS);
  emit({ kind: 'mail', ids: ['m2'], op: 'unread' });
  assert.equal(cache.getCachedDetail('m2').detail.message.unread, true);
  emit({ kind: 'mail', ids: ['m2'], op: 'trash' });
  assert.equal(cache.getCachedDetail('m2'), null);
});

test('scoped settings invalidation only drops the affected mailbox and fences old loads', () => {
  cache.clearReaderCache();
  cache.putCachedDetail(makeDetail('a1', 'mb-a'), cache.DEFAULT_READER_SETTINGS);
  cache.putCachedDetail(makeDetail('b1', 'mb-b'), cache.DEFAULT_READER_SETTINGS);
  const before = cache.readerCacheGeneration();
  emit({ kind: 'settings', mailboxId: 'mb-a' });
  assert.equal(cache.getCachedDetail('a1'), null);
  assert.ok(cache.getCachedDetail('b1'));
  assert.equal(cache.isReaderCacheGenerationValid(before), false);

  cache.putCachedDetail(makeDetail('a2', 'mb-a'), cache.DEFAULT_READER_SETTINGS);
  emit({ kind: 'mail', mailboxId: 'mb-a' });
  emit({ kind: 'messages', ids: ['a2'], op: 'flag' });
  assert.equal(cache.getCachedDetail('a2').fresh, false);
  assert.equal(cache.getCachedDetail('b1').fresh, true);

  cache.putCachedDetail(makeDetail('a3', 'mb-a'), cache.DEFAULT_READER_SETTINGS);
  emit({ kind: 'mail', mailboxId: 'mb-a', op: 'sync' });
  assert.equal(cache.getCachedDetail('b1').fresh, true);
  emit({ kind: 'mail', mailboxId: 'mb-a', op: 'trash' });
  assert.equal(cache.getCachedDetail('a2'), null);
  assert.equal(cache.getCachedDetail('a3'), null);
  assert.ok(cache.getCachedDetail('b1'));

  emit({ kind: 'reset' });
  assert.equal(cache.getCachedDetail('b1'), null);
});

test('LRU keeps at most 50 entries and byte cap is enforced', () => {
  cache.clearReaderCache();
  for (let i = 0; i < 50; i += 1) cache.putCachedDetail(makeDetail(`lru-${i}`), cache.DEFAULT_READER_SETTINGS);
  cache.getCachedDetail('lru-0');
  cache.putCachedDetail(makeDetail('lru-50'), cache.DEFAULT_READER_SETTINGS);
  assert.equal(cache.readerCacheStats().count, 50);
  assert.ok(cache.getCachedDetail('lru-0'));
  assert.equal(cache.getCachedDetail('lru-1'), null);

  cache.clearReaderCache();
  const chunk = 'x'.repeat(12 * 1024 * 1024);
  for (let i = 0; i < 4; i += 1) cache.putCachedDetail(makeDetail(`big-${i}`, 'mb1', chunk), cache.DEFAULT_READER_SETTINGS);
  const stats = cache.readerCacheStats();
  assert.ok(stats.bytes <= cache.READER_CACHE_MAX_BYTES);
  assert.ok(stats.count < 4);
});

test('settings response mapping matches the reader defaults', () => {
  const settings = cache.effectiveFromSettings({
    definitions: [],
    snapshot: {
      items: {
        'reader.showUnsubscribe': { key: 'reader.showUnsubscribe', value: false, source: 'global' },
        'reading.markReadPolicy': { key: 'reading.markReadPolicy', value: 'manual', source: 'global' },
        'reading.markReadDelaySeconds': { key: 'reading.markReadDelaySeconds', value: 9, source: 'global' },
        'privacy.receiptPolicy': { key: 'privacy.receiptPolicy', value: 'ask', source: 'global' },
        'appearance.timeZone': { key: 'appearance.timeZone', value: 'Asia/Shanghai', source: 'global' }
      }
    }
  });
  assert.equal(settings.showUnsub, false);
  assert.equal(settings.markReadPolicy, 'manual');
  assert.equal(settings.markReadDelay, 9);
  assert.equal(settings.receiptPolicy, 'ask');
  assert.equal(settings.timeZone, 'Asia/Shanghai');
  assert.equal(settings.showCode, true);
});
