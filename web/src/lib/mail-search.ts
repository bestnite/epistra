import type { SearchCondition } from './api/types';

export interface MailSearchScope {
  /** Restrict to one mailbox. Omit or pass an empty string to search all mailboxes. */
  mailboxId?: string;
}

/**
 * Build a local-search URL for an exact condition list. The upstream switch is
 * deliberately omitted so sender/subject filters stay local by default.
 */
export function conditionSearchHref(conditions: SearchCondition[], scope: MailSearchScope = {}): string {
  const qs = new URLSearchParams();
  const mailboxId = (scope.mailboxId || '').trim();
  if (mailboxId) qs.set('mailboxId', mailboxId);
  if (conditions.length) qs.set('conditions', JSON.stringify(conditions));
  qs.set('ran', '1');
  return `/search?${qs.toString()}`;
}

export function senderSearchHref(address: string, scope: MailSearchScope = {}): string | null {
  const value = address.trim();
  if (!value) return null;
  return conditionSearchHref([{ field: 'from', op: 'equals', value }], scope);
}

export function subjectSearchHref(subject: string, scope: MailSearchScope = {}): string | null {
  const value = subject.trim();
  if (!value) return null;
  return conditionSearchHref([{ field: 'subject', op: 'equals', value }], scope);
}
