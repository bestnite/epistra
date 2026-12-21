export const SIDEBAR_DEFAULT = 256;
export const SIDEBAR_MIN = 200;
export const SIDEBAR_MAX = 420;
export const LIST_DEFAULT = 392;
export const LIST_MIN = 300;
export const READER_MIN = 360;

export const SIDEBAR_WIDTH_KEY = 'mail.layout.sidebarWidth';
export const LIST_WIDTH_KEY = 'mail.layout.listWidth';

export function clampWidth(value: number, min: number, max: number): number {
  if (!Number.isFinite(value)) return min;
  return Math.min(max, Math.max(min, value));
}

export function loadStoredWidth(key: string, fallback: number, min: number, max: number): number {
  const safeFallback = clampWidth(fallback, min, max);
  try {
    const raw = localStorage.getItem(key);
    if (raw === null || raw.trim() === '') return safeFallback;
    const parsed = Number(raw);
    return Number.isFinite(parsed) ? clampWidth(parsed, min, max) : safeFallback;
  } catch {
    return safeFallback;
  }
}

export function saveStoredWidth(key: string, value: number): void {
  try {
    localStorage.setItem(key, String(value));
  } catch {
    // Persisting the width is best-effort when storage is unavailable.
  }
}
