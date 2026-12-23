import createClient from 'openapi-fetch';
import type { paths } from './schema';
import { apiHooks } from './runtime';
import type { ApiErrorBody, FieldError } from './types';

export class ApiError extends Error {
  status: number;
  title: string;
  detail: string;
  errors: FieldError[];
  body: unknown;
  reauthRequired: boolean;

  constructor(status: number, body: unknown, fallbackTitle = '') {
    const parsed = normalizeErrorBody(body);
    super(parsed.detail || parsed.title || fallbackTitle || `HTTP ${status}`);
    this.name = 'ApiError';
    this.status = status;
    this.title = parsed.title || fallbackTitle || '';
    this.detail = parsed.detail || '';
    this.errors = parsed.errors;
    this.body = body;
    this.reauthRequired = isReauthBody(parsed);
  }

  /** Field error lookup tolerating Huma-style dotted locations (e.g. body.to). */
  fieldError(field: string): string | undefined {
    const exact = this.errors.find((e) => e.field === field);
    if (exact) return exact.message;
    const dotted = this.errors.find((e) => e.field.endsWith('.' + field) || e.field.endsWith('[' + field + ']'));
    return dotted?.message;
  }

  fieldErrors(): Record<string, string> {
    const out: Record<string, string> = {};
    for (const e of this.errors) {
      const key = e.field.replace(/^body\./, '').replace(/^query\./, '').replace(/^path\./, '');
      if (key && !(key in out)) out[key] = e.message;
    }
    return out;
  }

  code(): string {
    return (this.title || '').toLowerCase();
  }
}

export function normalizeErrorBody(body: unknown): { title: string; detail: string; errors: FieldError[] } {
  if (body && typeof body === 'object') {
    const b = body as ApiErrorBody & { error?: string; errors?: unknown };
    const errors: FieldError[] = [];
    if (Array.isArray(b.errors)) {
      for (const raw of b.errors) {
        if (!raw || typeof raw !== 'object') continue;
        const item = raw as { field?: string; location?: string; message?: string; detail?: string };
        const field = item.field || item.location || '';
        const message = item.message || item.detail || '';
        if (field || message) errors.push({ field, message });
      }
    }
    return {
      title: typeof b.title === 'string' ? b.title : '',
      detail: typeof b.detail === 'string' ? b.detail : typeof b.message === 'string' ? b.message : typeof b.error === 'string' ? b.error : '',
      errors
    };
  }
  if (typeof body === 'string' && body.trim()) {
    return { title: '', detail: body.slice(0, 500), errors: [] };
  }
  return { title: '', detail: '', errors: [] };
}

function isReauthBody(parsed: { title: string; detail: string; errors: FieldError[] }): boolean {
  const text = `${parsed.title} ${parsed.detail}`.toLowerCase();
  return text.includes('reauth') || text.includes('fresh_auth') || text.includes('fresh authentication');
}

async function readErrorBody(res: Response): Promise<unknown> {
  const ct = res.headers.get('content-type') || '';
  try {
    if (ct.includes('json')) return await res.json();
    const text = await res.text();
    return text.slice(0, 800);
  } catch {
    return null;
  }
}

const EXEMPT_CSRF = [
  '/api/auth/login',
  '/api/auth/passkey/login/begin',
  '/api/auth/passkey/login/finish',
  '/api/setup/unlock',
  '/api/recovery/unlock'
];
const PUBLIC_PATHS = [
  '/api/session',
  '/api/auth/login',
  '/api/auth/passkey/login/begin',
  '/api/auth/passkey/login/finish',
  '/api/auth/logout',
  '/api/auth/reauth',
  '/api/setup/status',
  '/api/setup/unlock',
  '/api/setup/password',
  '/api/setup/validate',
  '/api/setup/master-key',
  '/api/setup/activate',
  '/api/recovery/unlock',
  '/api/recovery/status',
  '/api/recovery/test',
  '/api/recovery/apply'
];

function isExemptCsrf(path: string): boolean {
  return EXEMPT_CSRF.some((p) => path === p);
}

function shouldHandleUnauthorized(path: string): boolean {
  if (PUBLIC_PATHS.some((p) => path === p)) return false;
  if (path.startsWith('/api/auth/sessions') || path.startsWith('/api/auth/password')) return false;
  return path.startsWith('/api/');
}

async function performRequest(req: Request, retried = false): Promise<Response> {
  const epoch = apiHooks.sessionEpoch();
  const url = new URL(req.url, window.location.origin);
  const method = req.method.toUpperCase();
  const headers = new Headers(req.headers);
  if (!['GET', 'HEAD', 'OPTIONS'].includes(method) && !isExemptCsrf(url.pathname)) {
    const token = apiHooks.getCsrf();
    if (token) headers.set('X-CSRF-Token', token);
  }
  if (!headers.has('Accept')) headers.set('Accept', 'application/json');
  const res = await fetch(req.clone(), { headers, credentials: 'same-origin' });
  // A slow response (including a 401 or a reauth challenge) belongs to
  // the original session. Never retry its write with a new session's token.
  if (epoch !== apiHooks.sessionEpoch()) throw new ApiError(0, { title: 'aborted' });

  if (res.status === 401 && shouldHandleUnauthorized(url.pathname)) {
    apiHooks.onUnauthorized(url.pathname + url.search);
    return res;
  }

  if (res.status === 403 && !retried && shouldHandleUnauthorized(url.pathname) && url.pathname !== '/api/auth/reauth') {
    const clone = res.clone();
    let body: unknown = null;
    try {
      body = await clone.json();
    } catch {
      // ignore
    }
    const parsed = normalizeErrorBody(body);
    if (isReauthBody(parsed) && epoch === apiHooks.sessionEpoch()) {
      const ok = await apiHooks.requireReauth();
      if (ok && epoch === apiHooks.sessionEpoch()) {
        const next = req.clone();
        // Body is still unused because we fetched a clone above.
        return performRequest(next, true);
      }
    }
  }
  return res;
}

// openapi-fetch transport; generated path types can be layered on later
// without changing callers because every endpoint stays in api/endpoints.ts.
const openapi = createClient<paths>({
  baseUrl: '',
  fetch: (input: Request) => performRequest(input as Request)
});

type QueryValue = string | number | boolean | null | undefined;
export type QueryParams = Record<string, QueryValue | QueryValue[]>;

export function withQuery(path: string, query?: QueryParams): string {
  if (!query) return path;
  const sp = new URLSearchParams();
  for (const [key, raw] of Object.entries(query)) {
    if (raw === undefined || raw === null || raw === '' || raw === false) continue;
    if (Array.isArray(raw)) {
      for (const item of raw) {
        if (item === undefined || item === null || item === '') continue;
        sp.append(key, String(item));
      }
    } else if (raw === true) {
      sp.set(key, 'true');
    } else {
      sp.set(key, String(raw));
    }
  }
  const qs = sp.toString();
  return qs ? `${path}?${qs}` : path;
}

export interface RequestOptions {
  query?: QueryParams;
  body?: unknown;
  headers?: Record<string, string>;
  signal?: AbortSignal;
}

export async function apiRequest<T>(method: string, path: string, opts: RequestOptions = {}): Promise<T> {
  const epoch = apiHooks.sessionEpoch();
  const upper = method.toUpperCase() as 'GET' | 'POST' | 'PUT' | 'PATCH' | 'DELETE';
  const url = withQuery(path, opts.query);
  const init: Record<string, unknown> = {};
  if (opts.body !== undefined) init.body = opts.body;
  if (opts.headers) init.headers = opts.headers;
  if (opts.signal) init.signal = opts.signal;
  const client = openapi as unknown as {
    request: (
      method: string,
      url: string,
      init: Record<string, unknown>
    ) => Promise<{ data?: unknown; error?: unknown; response: Response }>;
  };
  const { data, error, response } = await client.request(upper, url, init);
  if (epoch !== apiHooks.sessionEpoch() && response.ok) throw new ApiError(0, { title: 'aborted' });
  if (!response.ok) {
    const errBody = error !== undefined ? error : await readErrorBody(response);
    throw new ApiError(response.status, errBody);
  }
  if (response.status === 204) return undefined as T;
  if (data === undefined) {
    try {
      const text = await response.text();
      return (text ? JSON.parse(text) : undefined) as T;
    } catch {
      return undefined as T;
    }
  }
  return data as T;
}

/** Raw authenticated fetch for blobs (eml, attachments, upload previews). */
export async function apiFetchBlob(path: string, signal?: AbortSignal): Promise<Blob> {
  const init: RequestInit = { method: 'GET' };
  if (signal) init.signal = signal;
  const res = await performRequest(new Request(path, init));
  if (!res.ok) {
    throw new ApiError(res.status, await readErrorBody(res));
  }
  return res.blob();
}

export async function apiFetchJson<T>(path: string): Promise<T> {
  return apiRequest<T>('GET', path);
}

export interface UploadProgressOptions {
  method?: string;
  onProgress?: (percent: number) => void;
  signal?: AbortSignal;
}

/** Multipart upload with progress and normalized errors. */
export function uploadMultipart<T>(path: string, form: FormData, opts: UploadProgressOptions = {}): Promise<T> {
  const epoch = apiHooks.sessionEpoch();
  return new Promise<T>((resolve, reject) => {
    const xhr = new XMLHttpRequest();
    xhr.open(opts.method || 'POST', path, true);
    xhr.withCredentials = true;
    const token = apiHooks.getCsrf();
    if (token) xhr.setRequestHeader('X-CSRF-Token', token);
    xhr.setRequestHeader('Accept', 'application/json');
    xhr.upload.onprogress = (ev) => {
      if (ev.lengthComputable && opts.onProgress) {
        opts.onProgress(Math.max(0, Math.min(100, Math.round((ev.loaded / ev.total) * 100))));
      }
    };
    xhr.onerror = () => reject(new ApiError(0, { title: 'network_error', detail: '' }));
    xhr.onabort = () => reject(new ApiError(0, { title: 'aborted', detail: '' }));
    xhr.onload = () => {
      if (epoch !== apiHooks.sessionEpoch()) return reject(new ApiError(0, { title: 'aborted' }));
      if (xhr.status === 401 && shouldHandleUnauthorized(path)) apiHooks.onUnauthorized(path);
      let parsed: unknown = null;
      try {
        parsed = xhr.responseText ? JSON.parse(xhr.responseText) : null;
      } catch {
        parsed = xhr.responseText;
      }
      if (xhr.status >= 200 && xhr.status < 300) {
        resolve(parsed as T);
      } else {
        reject(new ApiError(xhr.status, parsed));
      }
    };
    if (opts.signal) {
      opts.signal.addEventListener('abort', () => xhr.abort(), { once: true });
    }
    xhr.send(form);
  });
}

export function enc(value: string): string {
  return encodeURIComponent(value);
}

export function isApiError(err: unknown): err is ApiError {
  return err instanceof ApiError;
}
