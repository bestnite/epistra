import { t } from './i18n/index.svelte';
import type { SearchCondition, SearchConditionField, SearchConditionOp } from './api/types';

export type SearchScope = 'local' | 'providers';
export type SearchInputKind = 'text' | 'date' | 'size' | 'none';

export interface ConditionDraft {
  id: string;
  field: SearchConditionField;
  op: SearchConditionOp;
  value: string;
}

export interface SearchFormState {
  tab: SearchScope;
  q: string;
  matchAny: boolean;
  conditions: ConditionDraft[];
  localMailboxId: string;
  localFolderId: string;
  selectedMailboxes: string[];
}

export interface ConditionFieldSpec {
  value: SearchConditionField;
  input: SearchInputKind;
  ops: SearchConditionOp[];
  providerOnly?: boolean;
}

export const CONDITION_FIELDS: ConditionFieldSpec[] = [
  {
    value: 'subject',
    input: 'text',
    ops: ['contains', 'not_contains', 'equals', 'not_equals', 'begins_with', 'ends_with']
  },
  {
    value: 'from',
    input: 'text',
    ops: ['contains', 'not_contains', 'equals', 'not_equals', 'begins_with', 'ends_with']
  },
  {
    value: 'to',
    input: 'text',
    ops: ['contains', 'not_contains', 'equals', 'not_equals', 'begins_with', 'ends_with']
  },
  {
    value: 'cc',
    input: 'text',
    ops: ['contains', 'not_contains', 'equals', 'not_equals', 'begins_with', 'ends_with']
  },
  {
    value: 'body',
    input: 'text',
    ops: ['contains', 'not_contains', 'equals', 'not_equals', 'begins_with', 'ends_with'],
    providerOnly: true
  },
  { value: 'date', input: 'date', ops: ['before', 'after'] },
  { value: 'size', input: 'size', ops: ['larger', 'smaller'] },
  { value: 'unread', input: 'none', ops: ['is', 'is_not'] },
  { value: 'flagged', input: 'none', ops: ['is', 'is_not'] },
  { value: 'attachment', input: 'none', ops: ['is', 'is_not'] }
];

const FIELD_BY_VALUE = new Map(CONDITION_FIELDS.map((f) => [f.value, f]));
const MB = 1024 * 1024;
let draftSeq = 0;

export function fieldSpec(field: SearchConditionField): ConditionFieldSpec {
  return FIELD_BY_VALUE.get(field) || CONDITION_FIELDS[0];
}

export function defaultOp(field: SearchConditionField): SearchConditionOp {
  return fieldSpec(field).ops[0];
}

export function newConditionDraft(field: SearchConditionField = 'subject'): ConditionDraft {
  draftSeq += 1;
  return { id: `search-cond-${Date.now()}-${draftSeq}`, field, op: defaultOp(field), value: '' };
}

export function fieldLabel(field: SearchConditionField): string {
  return t(`search.field.${field}`);
}

export function opLabel(op: SearchConditionOp): string {
  return t(`search.op.${op}`);
}

export function fieldOptions(scope: SearchScope): { value: string; label: string; disabled?: boolean }[] {
  return CONDITION_FIELDS.map((spec) => ({
    value: spec.value,
    label: spec.providerOnly && scope === 'local' ? `${t(`search.field.${spec.value}`)} (${t('search.scope.providers')})` : t(`search.field.${spec.value}`)
  }));
}

export function opOptions(field: SearchConditionField): { value: string; label: string }[] {
  return fieldSpec(field).ops.map((op) => ({ value: op, label: t(`search.op.${op}`) }));
}

export function bytesToMb(raw: string): string {
  const n = Number(raw);
  if (!Number.isFinite(n) || n <= 0) return '';
  return String(Number((n / MB).toFixed(2)));
}

export function mbToBytes(raw: string): string | null {
  const n = Number(raw);
  if (!Number.isFinite(n) || n <= 0) return null;
  return String(Math.max(1, Math.round(n * MB)));
}

export function draftToCondition(draft: ConditionDraft): SearchCondition | null {
  const spec = fieldSpec(draft.field);
  if (spec.input === 'none') {
    return { field: draft.field, op: draft.op };
  }
  const value = draft.value.trim();
  if (!value) return null;
  if (spec.input === 'size') {
    const bytes = mbToBytes(value);
    if (!bytes) return null;
    return { field: draft.field, op: draft.op, value: bytes };
  }
  return { field: draft.field, op: draft.op, value };
}

export function draftsToConditions(drafts: ConditionDraft[]): { conditions: SearchCondition[]; invalid: string[] } {
  const conditions: SearchCondition[] = [];
  const invalid: string[] = [];
  for (const draft of drafts) {
    const spec = fieldSpec(draft.field);
    if (spec.input === 'none') {
      conditions.push({ field: draft.field, op: draft.op });
      continue;
    }
    const value = draft.value.trim();
    if (!value) continue;
    if (spec.input === 'size' && !mbToBytes(value)) {
      invalid.push(draft.id);
      continue;
    }
    const cond = draftToCondition(draft);
    if (cond) conditions.push(cond);
  }
  return { conditions, invalid };
}

export function conditionsToDrafts(conditions: SearchCondition[]): ConditionDraft[] {
  return conditions.map((cond) => {
    draftSeq += 1;
    const spec = fieldSpec(cond.field);
    let value = cond.value || '';
    if (spec.input === 'size') value = bytesToMb(value);
    return {
      id: `search-cond-${Date.now()}-${draftSeq}`,
      field: cond.field,
      op: cond.op || defaultOp(cond.field),
      value: spec.input === 'none' ? '' : value
    };
  });
}

export function conditionsToParam(conditions: SearchCondition[]): string {
  return conditions.length ? JSON.stringify(conditions) : '';
}

export function parseConditionsParam(raw: string | null): SearchCondition[] {
  if (!raw) return [];
  try {
    const parsed = JSON.parse(raw);
    if (!Array.isArray(parsed)) return [];
    const out: SearchCondition[] = [];
    for (const item of parsed) {
      if (!item || typeof item !== 'object') continue;
      const field = String((item as { field?: unknown }).field || '');
      const op = String((item as { op?: unknown }).op || '');
      if (!FIELD_BY_VALUE.has(field as SearchConditionField) || !op) continue;
      if (!fieldSpec(field as SearchConditionField).ops.includes(op as SearchConditionOp)) continue;
      const value = (item as { value?: unknown }).value;
      out.push({
        field: field as SearchConditionField,
        op: op as SearchConditionOp,
        value: typeof value === 'string' && value ? value : undefined
      });
    }
    return out;
  } catch {
    return [];
  }
}

function dateInputFromIso(raw: string): string {
  const d = new Date(raw);
  if (Number.isNaN(d.getTime())) return raw.slice(0, 10);
  const pad = (n: number) => String(n).padStart(2, '0');
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}`;
}

function legacyConditionDrafts(qs: URLSearchParams): ConditionDraft[] {
  const drafts: ConditionDraft[] = [];
  const addText = (field: SearchConditionField, param: string) => {
    const value = (qs.get(param) || '').trim();
    if (value) drafts.push({ ...newConditionDraft(field), value });
  };
  addText('from', 'from');
  addText('to', 'to');
  addText('cc', 'cc');
  addText('subject', 'subject');
  const since = (qs.get('since') || '').trim();
  if (since) drafts.push({ ...newConditionDraft('date'), op: 'after', value: dateInputFromIso(since) });
  const before = (qs.get('before') || '').trim();
  if (before) drafts.push({ ...newConditionDraft('date'), op: 'before', value: dateInputFromIso(before) });
  if (qs.get('unread') === '1' || qs.get('unreadOnly') === '1') drafts.push({ ...newConditionDraft('unread'), op: 'is' });
  if (qs.get('flagged') === '1' || qs.get('flaggedOnly') === '1') drafts.push({ ...newConditionDraft('flagged'), op: 'is' });
  if (qs.get('attachment') === '1') drafts.push({ ...newConditionDraft('attachment'), op: 'is' });
  return drafts;
}

export function conditionsFromParams(qs: URLSearchParams): SearchCondition[] {
  if (qs.has('conditions')) {
    const parsed = parseConditionsParam(qs.get('conditions'));
    if (parsed.length > 0 || qs.get('conditions') === '[]') return parsed;
  }
  return legacyConditionDrafts(qs).flatMap((d) => {
    const cond = draftToCondition(d);
    return cond ? [cond] : [];
  });
}

export function conditionLabel(cond: SearchCondition): string {
  const spec = fieldSpec(cond.field);
  const base = `${fieldLabel(cond.field)} ${opLabel(cond.op)}`;
  if (spec.input === 'none') return base;
  if (spec.input === 'size') {
    return `${base} ${bytesToMb(cond.value || '') || cond.value || ''} MB`;
  }
  return `${base} ${cond.value || ''}`;
}

export function scopeLabel(state: Pick<SearchFormState, 'tab' | 'localMailboxId' | 'localFolderId' | 'selectedMailboxes'>, mailboxes: { id: string; name: string; folders?: { id: string; name: string }[] }[]): string {
  if (state.tab === 'providers') {
    return `${t('search.scope.providers')} · ${t('search.selectedMailboxesCount', { count: state.selectedMailboxes.length })}`;
  }
  const mb = mailboxes.find((m) => m.id === state.localMailboxId);
  if (!mb) return `${t('search.scope.local')} · ${t('search.allMailboxes')}`;
  const folder = mb.folders?.find((f) => f.id === state.localFolderId);
  return [t('search.scope.local'), mb.name, folder ? folder.name : t('search.allFolders')].join(' · ');
}

export function buildSearchParams(state: SearchFormState, ran = true): URLSearchParams {
  const p = new URLSearchParams();
  p.set('tab', state.tab);
  if (state.q.trim()) p.set('q', state.q.trim());
  if (state.matchAny) p.set('match', 'any');
  const { conditions } = draftsToConditions(state.conditions);
  const encoded = conditionsToParam(conditions);
  if (encoded) p.set('conditions', encoded);
  if (state.tab === 'local') {
    if (state.localMailboxId) p.set('mailboxId', state.localMailboxId);
    if (state.localFolderId) p.set('folderId', state.localFolderId);
  } else if (state.selectedMailboxes.length) {
    p.set('mailboxIds', state.selectedMailboxes.join(','));
  }
  if (ran) p.set('ran', '1');
  return p;
}
