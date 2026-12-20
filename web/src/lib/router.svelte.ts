// Minimal reactive history router for the SPA. It never trusts external URLs.
import { safeNext } from '$lib/utils';

export interface RouteState {
  path: string;
  query: URLSearchParams;
  href: string;
}

function parseLocation(): RouteState {
  const path = window.location.pathname || '/';
  const query = new URLSearchParams(window.location.search);
  return { path, query, href: window.location.pathname + window.location.search };
}

class Router {
  route = $state<RouteState>(parseLocation());
  private started = false;

  start(): void {
    if (this.started) return;
    this.started = true;
    window.addEventListener('popstate', () => {
      this.route = parseLocation();
    });
    window.addEventListener('hashchange', () => {
      this.route = parseLocation();
    });
  }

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
