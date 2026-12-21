// Minimal reactive history router for the SPA. It never trusts external URLs.
import { safeNext } from '$lib/utils';

export interface RouteState {
  path: string;
  query: URLSearchParams;
  href: string;
}

export type PopStateGuard = (from: RouteState, to: RouteState) => boolean;

const LAST_MAIL_HREF_KEY = 'mail.lastMainHref';

function parseLocation(): RouteState {
  const path = window.location.pathname || '/';
  const query = new URLSearchParams(window.location.search);
  return { path, query, href: window.location.pathname + window.location.search };
}

function isMainHref(href: string): boolean {
  return href === '/' || href.startsWith('/?');
}

function readStoredMainHref(): string {
  try {
    const stored = sessionStorage.getItem(LAST_MAIL_HREF_KEY) || '';
    return isMainHref(stored) ? stored : '/';
  } catch {
    return '/';
  }
}

class Router {
  route = $state<RouteState>(parseLocation());
  private lastMainHref = readStoredMainHref();
  private started = false;
  private popStateGuard: PopStateGuard | null = null;

  constructor() {
    if (this.route.path === '/') this.rememberMainHref(this.route.href);
  }

  // Remember the last three-pane mail view so pages outside the mail route can
  // return to the same mailbox, folder, filter and open message.
  private rememberMainHref(href: string): void {
    if (!isMainHref(href)) return;
    this.lastMainHref = href;
    try {
      sessionStorage.setItem(LAST_MAIL_HREF_KEY, href);
    } catch {
      // Storage unavailable — keep the in-memory copy.
    }
  }

  mainHref(): string {
    return this.lastMainHref;
  }

  forgetMainHref(): void {
    this.lastMainHref = '/';
    try { sessionStorage.removeItem(LAST_MAIL_HREF_KEY); } catch { /* Storage unavailable. */ }
  }

  start(): void {
    if (this.started) return;
    this.started = true;
    window.addEventListener('popstate', this.handleLocationChange);
    window.addEventListener('hashchange', this.handleLocationChange);
  }

  // Runtime components can veto a browser history navigation. The router
  // restores the still-rendered URL and leaves the route untouched so a page
  // can present its own dialog before deciding whether to navigate.
  setPopStateGuard(guard: PopStateGuard): () => void {
    this.popStateGuard = guard;
    return () => {
      if (this.popStateGuard === guard) this.popStateGuard = null;
    };
  }

  private handleLocationChange = (): void => {
    const from = this.route;
    const to = parseLocation();
    if (to.href === from.href) return;
    if (this.popStateGuard && !this.popStateGuard(from, to)) {
      window.history.pushState({}, '', this.route.href);
      return;
    }
    // The main route was recorded on entry. Do not re-store a forgotten
    // mailbox or message when logout redirects away from it.
    this.route = to;
    if (to.path === '/') this.rememberMainHref(to.href);
  };

  navigate(to: string, opts: { replace?: boolean } = {}): void {
    let target = to;
    if (!target.startsWith('/')) target = '/' + target;
    if (opts.replace) {
      window.history.replaceState({}, '', target);
    } else {
      window.history.pushState({}, '', target);
    }
    this.route = parseLocation();
    if (this.route.path === '/') this.rememberMainHref(this.route.href);
  }

  replaceQuery(params: Record<string, string | number | boolean | null | undefined>, path?: string): void {
    const q = new URLSearchParams();
    for (const [k, v] of Object.entries(params)) {
      if (v === null || v === undefined || v === '' || v === false) continue;
      if (v === true) q.set(k, '1');
      else q.set(k, String(v));
    }
    const base = path ?? this.route.path;
    const qs = q.toString();
    this.navigate(qs ? `${base}?${qs}` : base, { replace: true });
  }

  nextParam(): string | null {
    return this.route.query.get('next');
  }

  safeNext(fallback = '/'): string {
    return safeNext(this.route.query.get('next'), fallback);
  }
}

export const router = new Router();
