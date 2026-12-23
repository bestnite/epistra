import { api } from '$lib/api';
import { ApiError } from '$lib/api/client';
import { apiHooks } from '$lib/api/runtime';
import type { AuthMethods, SessionInfo } from '$lib/api/types';
import { i18n, t, localizeError } from '$lib/i18n/index.svelte';
import { router } from '$lib/router.svelte';
import { resources } from '$lib/resources.svelte';

export interface Toast {
  id: string;
  title: string;
  description?: string;
  variant: 'default' | 'success' | 'destructive' | 'warning';
  action?: { label: string; onClick: () => void };
}

export interface SessionState {
  loaded: boolean;
  authenticated: boolean;
  csrfToken: string;
  sessionId: string;
  expiresAt: string;
  user: string;
  needsSetup: boolean;
  setupDisabled: boolean;
  authMethods: AuthMethods | null;
  expiredNotice: boolean;
}

class AppState {
  session = $state<SessionState>({
    loaded: false,
    authenticated: false,
    csrfToken: '',
    sessionId: '',
    expiresAt: '',
    user: '',
    needsSetup: false,
    setupDisabled: false,
    authMethods: null,
    expiredNotice: false
  });

  setupCsrf = $state('');
  toasts = $state.raw<Toast[]>([]);

  reauth = $state({ open: false, pending: false, error: '', password: '' });
  private reauthResolvers: ((ok: boolean) => void)[] = [];

  themePref = $state<'system' | 'light' | 'dark'>('system');
  densityPref = $state<'comfortable' | 'compact'>('comfortable');
  isDark = $state(false);
  private mediaBound = false;

  constructor() {
    apiHooks.getCsrf = () => {
      if ((router.route.path.startsWith('/setup') || router.route.path.startsWith('/recovery')) && this.setupCsrf) return this.setupCsrf;
      return this.session.csrfToken;
    };
    apiHooks.onUnauthorized = (path) => this.handleUnauthorized(path);
    apiHooks.requireReauth = () => this.requireReauth();
  }

  async init(): Promise<SessionInfo | undefined> {
    this.applyStoredAppearance();
    this.bindSystemTheme();
    try {
      const s = await api.auth.session();
      this.applySessionInfo(s);
      return s;
    } catch {
      // The SPA still renders login when the session endpoint fails.
    } finally {
      this.session.loaded = true;
    }
  }

  applySessionInfo(s: SessionInfo | null | undefined): void {
    if (!s) return;
    const sessionId = s.session?.id || s.sessionId || '';
    if (this.session.sessionId !== sessionId || this.session.authenticated !== Boolean(s.authenticated)) {
      if (this.session.authenticated) this.clearNavigationState();
      resources.reset();
      if (s.authenticated) resources.connect(() => this.handleUnauthorized('other-tab'));
    }
    this.session.authenticated = Boolean(s.authenticated);
    this.session.csrfToken = s.csrfToken || '';
    this.session.sessionId = sessionId;
    this.session.expiresAt = s.session?.expiresAt || s.expiresAt || '';
    this.session.user = s.user?.name || '';
    if (typeof s.needsSetup === 'boolean') this.session.needsSetup = s.needsSetup;
    if (typeof s.setupDisabled === 'boolean') this.session.setupDisabled = s.setupDisabled;
    if (s.authMethods) {
      this.session.authMethods = {
        totpEnabled: Boolean(s.authMethods.totpEnabled),
        passkeyCount: Number(s.authMethods.passkeyCount) || 0
      };
    }
    if (s.authenticated) this.session.expiredNotice = false;
  }

  private clearNavigationState() {
    router.forgetMainHref();
    try {
      sessionStorage.removeItem('mail.scroll');
      sessionStorage.removeItem('mail.expandedThreads.v1');
      sessionStorage.removeItem('mail.expandedMailboxes.v1');
    } catch { /* Session storage may be restricted. */ }
  }

  markLoggedOut(notify = false): void {
    this.clearNavigationState();
    resources.reset(notify);
    this.session.user = '';
    this.reauth.pending = false;
    this.reauth.password = '';
    this.cancelReauth();
    this.session.authenticated = false;
    this.session.csrfToken = '';
    this.session.sessionId = '';
    this.session.expiresAt = '';
    this.setupCsrf = '';
  }

  handleUnauthorized(_path: string): void {
    const wasAuthed = this.session.authenticated;
    this.markLoggedOut(_path !== 'other-tab');
    const path = router.route.path;
    if (path === '/login' || path === '/setup' || path === '/recovery') return;
    this.session.expiredNotice = wasAuthed;
    const next = router.route.href;
    router.navigate(`/login?next=${encodeURIComponent(next)}`, { replace: true });
  }

  async logout(): Promise<void> {
    try {
      await api.auth.logout();
    } catch {
      // Local state is cleared regardless.
    }
    this.markLoggedOut(true);
    router.navigate('/login', { replace: true });
  }

  // --- Fresh authentication modal -----------------------------------------
  requireReauth(): Promise<boolean> {
    return new Promise<boolean>((resolve) => {
      this.reauthResolvers.push(resolve);
      this.reauth.open = true;
      this.reauth.error = '';
      this.reauth.pending = false;
    });
  }

  cancelReauth(): void {
    if (this.reauth.pending) return;
    this.reauth.open = false;
    this.reauth.error = '';
    const pending = this.reauthResolvers;
    this.reauthResolvers = [];
    for (const resolve of pending) resolve(false);
  }

  async submitReauth(password: string): Promise<void> {
    if (this.reauth.pending) return;
    this.reauth.pending = true;
    this.reauth.error = '';
    try {
      await api.auth.reauth(password);
      this.reauth.open = false;
      this.reauth.password = '';
      const pending = this.reauthResolvers;
      this.reauthResolvers = [];
      for (const resolve of pending) resolve(true);
    } catch (err) {
      this.reauth.error = err instanceof ApiError && err.status === 401 ? t('auth.reauthFailed') : localizeError(err);
    } finally {
      this.reauth.pending = false;
    }
  }

  // --- Appearance ----------------------------------------------------------
  applyStoredAppearance(): void {
    try {
      const theme = localStorage.getItem('mail.theme');
      if (theme === 'light' || theme === 'dark' || theme === 'system') this.themePref = theme;
      const density = localStorage.getItem('mail.density');
      if (density === 'compact' || density === 'comfortable') this.densityPref = density;
      const lang = localStorage.getItem('mail.language');
      if (lang) void i18n.setLocale(lang);
    } catch {
      // ignore storage restrictions
    }
    this.reflectAppearance();
  }

  applyAppearance(prefs: { language?: string; theme?: string; density?: string }): Promise<void> {
    let languageReady: Promise<void> = Promise.resolve();
    if (prefs.language) {
      languageReady = i18n.setLocale(prefs.language);
    }
    if (prefs.theme === 'light' || prefs.theme === 'dark' || prefs.theme === 'system') {
      this.themePref = prefs.theme;
      try {
        localStorage.setItem('mail.theme', prefs.theme);
      } catch {
        // ignore
      }
    }
    if (prefs.density === 'compact' || prefs.density === 'comfortable') {
      this.densityPref = prefs.density;
      try {
        localStorage.setItem('mail.density', prefs.density);
      } catch {
        // ignore
      }
    }
    this.reflectAppearance();
    return languageReady;
  }

  private resolvedDark(): boolean {
    if (this.themePref === 'dark') return true;
    if (this.themePref === 'light') return false;
    return typeof window !== 'undefined' && window.matchMedia('(prefers-color-scheme: dark)').matches;
  }

  reflectAppearance(): void {
    if (typeof document === 'undefined') return;
    const root = document.documentElement;
    const dark = this.resolvedDark();
    this.isDark = dark;
    root.classList.toggle('dark', dark);
    root.classList.toggle('density-compact', this.densityPref === 'compact');
    root.lang = i18n.locale;
  }

  private bindSystemTheme(): void {
    if (this.mediaBound || typeof window === 'undefined') return;
    this.mediaBound = true;
    const mq = window.matchMedia('(prefers-color-scheme: dark)');
    mq.addEventListener('change', () => {
      if (this.themePref === 'system') this.reflectAppearance();
    });
  }

  private themePersistSeq = 0;

  toggleTheme(): void {
    const previous = this.themePref;
    const next = this.resolvedDark() ? 'light' : 'dark';
    this.applyAppearance({ theme: next });
    if (!this.session.authenticated) return;
    const seq = ++this.themePersistSeq;
    void api.settings.put({
      scope: 'global',
      ownerId: 'global',
      values: { 'appearance.theme': next }
    }).catch((err) => {
      if (seq !== this.themePersistSeq) return;
      this.applyAppearance({ theme: previous });
      this.toast({
        title: t('settings.saveFailed', { reason: localizeError(err) }),
        variant: 'destructive'
      });
    });
  }

  // --- Toasts --------------------------------------------------------------
  toast(input: {
    title: string;
    description?: string;
    variant?: Toast['variant'];
    duration?: number;
    action?: Toast['action'];
  }): string {
    const id = `t-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 7)}`;
    const item: Toast = {
      id,
      title: input.title,
      description: input.description,
      variant: input.variant || 'default',
      action: input.action
    };
    this.toasts = [...this.toasts, item];
    const duration = input.duration ?? 4500;
    if (duration > 0) {
      setTimeout(() => this.dismissToast(id), duration);
    }
    return id;
  }

  dismissToast(id: string): void {
    this.toasts = this.toasts.filter((x) => x.id !== id);
  }
}

export const app = new AppState();

export function saveScroll(key: string, value: number): void {
  try {
    const all = JSON.parse(sessionStorage.getItem('mail.scroll') || '{}') as Record<string, number>;
    all[key] = value;
    const keys = Object.keys(all);
    if (keys.length > 60) delete all[keys[0]];
    sessionStorage.setItem('mail.scroll', JSON.stringify(all));
  } catch {
    // ignore
  }
}

export function readScroll(key: string): number {
  try {
    const all = JSON.parse(sessionStorage.getItem('mail.scroll') || '{}') as Record<string, number>;
    return typeof all[key] === 'number' ? all[key] : 0;
  } catch {
    return 0;
  }
}
