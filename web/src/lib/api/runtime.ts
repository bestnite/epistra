// Runtime hooks connect the API transport to UI state without importing UI modules.
export interface ApiHooks {
  getCsrf: () => string;
  onUnauthorized: (path: string) => void;
  requireReauth: () => Promise<boolean>;
  onAppearance?: (prefs: { language?: string; theme?: string; density?: string }) => void;
}

export const apiHooks: ApiHooks = {
  getCsrf: () => '',
  onUnauthorized: () => {},
  requireReauth: async () => false
};
