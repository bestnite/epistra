export interface TextDiffEdit {
  /** Inclusive start index in Unicode code points of the old text. */
  start: number;
  /** Exclusive end index in Unicode code points of the old text. */
  end: number;
  inserted: string;
}

type DiffOp = 'equal' | 'delete' | 'insert';

/**
 * Computes a compact character-level edit script using Myers' algorithm.
 * Returns null when the edit distance exceeds maxEdits so callers can refuse
 * to rewrite unexpectedly large portions of a draft.
 */
export function diffCodePoints(oldText: string, newText: string, maxEdits = 1000): TextDiffEdit[] | null {
  if (oldText === newText) return [];
  const a = Array.from(oldText);
  const b = Array.from(newText);

  let prefix = 0;
  while (prefix < a.length && prefix < b.length && a[prefix] === b[prefix]) prefix += 1;
  let suffix = 0;
  while (
    suffix < a.length - prefix &&
    suffix < b.length - prefix &&
    a[a.length - 1 - suffix] === b[b.length - 1 - suffix]
  ) {
    suffix += 1;
  }

  const aMid = a.slice(prefix, a.length - suffix);
  const bMid = b.slice(prefix, b.length - suffix);
  const n = aMid.length;
  const m = bMid.length;
  if (n === 0) return [{ start: prefix, end: prefix, inserted: bMid.join('') }];
  if (m === 0) return [{ start: prefix, end: prefix + n, inserted: '' }];
  if (maxEdits < 1) return null;

  const trace: Int32Array[] = [];
  const first = new Int32Array(1);
  let x = 0;
  let y = 0;
  while (x < n && y < m && aMid[x] === bMid[y]) {
    x += 1;
    y += 1;
  }
  first[0] = x;
  trace.push(first);

  let found = -1;
  const limit = Math.min(maxEdits, n + m);
  for (let d = 1; d <= limit && found < 0; d += 1) {
    const prev = trace[d - 1];
    const prevAt = (k: number) => prev[k + (d - 1)];
    const v = new Int32Array(2 * d + 1);
    for (let k = -d; k <= d; k += 2) {
      let nextX: number;
      if (k === -d) nextX = prevAt(k + 1);
      else if (k === d) nextX = prevAt(k - 1) + 1;
      else nextX = prevAt(k - 1) < prevAt(k + 1) ? prevAt(k + 1) : prevAt(k - 1) + 1;
      let nextY = nextX - k;
      while (nextX < n && nextY < m && aMid[nextX] === bMid[nextY]) {
        nextX += 1;
        nextY += 1;
      }
      v[k + d] = nextX;
      if (nextX >= n && nextY >= m) {
        found = d;
        break;
      }
    }
    trace.push(v);
  }
  if (found < 0) return null;

  const reverseOps: DiffOp[] = [];
  x = n;
  y = m;
  for (let d = found; d >= 1; d -= 1) {
    const prev = trace[d - 1];
    const prevAt = (k: number) => prev[k + (d - 1)];
    const k = x - y;
    let prevK: number;
    if (k === -d) prevK = k + 1;
    else if (k === d) prevK = k - 1;
    else prevK = prevAt(k - 1) < prevAt(k + 1) ? k + 1 : k - 1;
    const prevX = prevAt(prevK);
    const prevY = prevX - prevK;
    while (x > prevX && y > prevY) {
      reverseOps.push('equal');
      x -= 1;
      y -= 1;
    }
    if (x === prevX) {
      reverseOps.push('insert');
      y -= 1;
    } else {
      reverseOps.push('delete');
      x -= 1;
    }
  }
  while (x > 0 && y > 0) {
    reverseOps.push('equal');
    x -= 1;
    y -= 1;
  }

  const ops = reverseOps.reverse();
  let oldIndex = 0;
  let newIndex = 0;
  let active: { start: number; end: number; inserted: string[] } | null = null;
  const edits: TextDiffEdit[] = [];
  const flush = () => {
    if (!active) return;
    edits.push({ start: active.start + prefix, end: active.end + prefix, inserted: active.inserted.join('') });
    active = null;
  };
  for (const op of ops) {
    if (op === 'equal') {
      flush();
      oldIndex += 1;
      newIndex += 1;
      continue;
    }
    if (!active) active = { start: oldIndex, end: oldIndex, inserted: [] };
    if (op === 'delete') {
      oldIndex += 1;
      active.end = oldIndex;
    } else {
      active.inserted.push(bMid[newIndex]);
      newIndex += 1;
    }
  }
  flush();
  if (oldIndex !== n || newIndex !== m) return null;
  return edits;
}
