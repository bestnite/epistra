import type { Draft, DraftCreateResult, Upload } from '$lib/api';

export interface ComposePreload {
  draft: Draft;
  uploads?: Upload[];
  signature?: { html: string; text: string };
}

const pending = new Map<string, ComposePreload>();

// Hand a freshly created draft to the compose page so it can skip the
// redundant GET /api/drafts/{id} round trip after navigation.
export function putComposePreload(result: DraftCreateResult): void {
  if (!result?.id) return;
  if (pending.size >= 8) {
    const oldest = pending.keys().next().value;
    if (oldest) pending.delete(oldest);
  }
  const { uploads, signature, ...draft } = result;
  pending.set(result.id, { draft, uploads, signature });
}

export function takeComposePreload(id: string): ComposePreload | undefined {
  const preload = pending.get(id);
  if (!preload) return undefined;
  pending.delete(id);
  return preload;
}
