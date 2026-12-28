import type { SettingsResponse } from './types';

export interface ResourceEvent {
  kind: 'reset' | 'mail' | 'settings' | 'mailboxes' | 'drafts' | 'messages' | 'mutations' | 'resume' | 'purge';
  mailboxId?: string;
  ids?: string[];
  op?: string;
}

export interface ResourceChange extends ResourceEvent {
  settings?: SettingsResponse;
  draftDelta?: number;
}

// Runtime hooks connect the API transport to UI state without importing UI modules.
export interface ApiHooks {
  sessionEpoch: () => number;
  onChange: (change: ResourceChange) => void;
  getCsrf: () => string;
  onUnauthorized: (path: string) => void;
  requireReauth: () => Promise<boolean>;
  onAppearance?: (prefs: { language?: string; theme?: string; density?: string }) => void;
}

export const apiHooks: ApiHooks = {
  sessionEpoch: () => 0,
  onChange: () => {},
  getCsrf: () => '',
  onUnauthorized: () => {},
  requireReauth: async () => false
};
