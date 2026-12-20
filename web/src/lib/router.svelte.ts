// Minimal reactive history router for the SPA. It never trusts external URLs.
import { safeNext } from '$lib/utils';

export interface RouteState {
  path: string;
  query: URLSearchParams;
  href: string;
}

export type PopStateGuard = (from: RouteState, to: RouteState) => boolean;

function parseLocation(): RouteState {
  const path = window.location.pathname || '/';
  const query = new URLSearchParams(window.location.search);
  return { path, query, href: window.location.pathname + window.location.search };
}

class Router {
  route = $state<RouteState>(parseLocation());
  private started = false;
  private popStateGuard: PopStateGuard | null = null;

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
    this.route = to;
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
