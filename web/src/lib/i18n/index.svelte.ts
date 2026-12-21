import { zhCN, type MessageKey } from './zh-CN';
import { ApiError } from '$lib/api/client';

export const SUPPORTED_LOCALES = [
  'zh-CN',
  'zh-TW',
  'en',
  'ja',
  'ko',
  'es',
  'fr',
  'de',
  'pt-BR',
  'ru'
] as const;

export type Locale = (typeof SUPPORTED_LOCALES)[number];

const DEFAULT_LOCALE: Locale = 'zh-CN';

type Catalog = Record<string, string>;
type CatalogLoader = () => Promise<Catalog>;

const catalogLoaders: Record<Locale, CatalogLoader> = {
  'zh-CN': () => Promise.resolve(zhCN),
  'zh-TW': () => import('./zh-TW').then((module) => module.zhTW),
  en: () => import('./en').then((module) => module.en),
  ja: () => import('./ja').then((module) => module.ja),
  ko: () => import('./ko').then((module) => module.ko),
  es: () => import('./es').then((module) => module.es),
  fr: () => import('./fr').then((module) => module.fr),
  de: () => import('./de').then((module) => module.de),
  'pt-BR': () => import('./pt-BR').then((module) => module.ptBR),
  ru: () => import('./ru').then((module) => module.ru)
};

export function isLocale(value: string | null | undefined): value is Locale {
  return Boolean(value) && (SUPPORTED_LOCALES as readonly string[]).includes(value as string);
}

function savedLocale(): Locale | null {
  try {
    const saved = localStorage.getItem('mail.language');
    return isLocale(saved) ? saved : null;
  } catch {
    return null;
  }
}

class I18nState {
  locale = $state<Locale>(DEFAULT_LOCALE);
  private catalogs = $state<Partial<Record<Locale, Catalog>>>({ 'zh-CN': zhCN });
  private loading = new Map<Locale, Promise<void>>();
  private selection = 0;

  private load(locale: Locale): Promise<void> {
    if (this.catalogs[locale]) return Promise.resolve();
    const inFlight = this.loading.get(locale);
    if (inFlight) return inFlight;
    const task = catalogLoaders[locale]()
      .then((catalog) => {
        this.catalogs[locale] = catalog;
      })
      .catch(() => {
        // Leave the catalog unloaded so a later attempt can retry.
      })
      .finally(() => {
        this.loading.delete(locale);
      });
    this.loading.set(locale, task);
    return task;
  }

  async init(): Promise<void> {
    const initial = savedLocale() ?? DEFAULT_LOCALE;
    await this.load(initial);
    if (this.catalogs[initial]) this.locale = initial;
    this.syncDocumentLanguage();
  }

  async setLocale(locale: string | undefined | null): Promise<void> {
    const next = isLocale(locale) ? locale : DEFAULT_LOCALE;
    const selection = ++this.selection;
    await this.load(next);
    if (selection !== this.selection || !this.catalogs[next]) return;
    this.locale = next;
    try {
      localStorage.setItem('mail.language', next);
    } catch {
      // ignore
    }
    this.syncDocumentLanguage();
  }

  private syncDocumentLanguage(): void {
    if (typeof document !== 'undefined') document.documentElement.lang = this.locale;
  }

  t(key: string, params?: Record<string, string | number | boolean | undefined | null>): string {
    // Reading locale and catalogs makes template calls reactive.
    const pack = this.catalogs[this.locale] ?? this.catalogs[DEFAULT_LOCALE];
    let text = pack?.[key];
    if (text === undefined) {
      const fallback = this.catalogs[DEFAULT_LOCALE]?.[key];
      text = fallback !== undefined ? fallback : key;
    }
    if (!params) return text;
    return text.replace(/\{(\w+)\}/g, (match, name: string) => {
      const v = params[name];
      return v === undefined || v === null ? match : String(v);
    });
  }
}

export const i18n = new I18nState();

export function t(key: string, params?: Record<string, string | number | boolean | undefined | null>): string {
  return i18n.t(key, params);
}

export function currentLocale(): Locale {
  return i18n.locale;
}

export function hasKey(key: string): boolean {
  return key in zhCN;
}

export function formatNumber(n: number): string {
  try {
    return new Intl.NumberFormat(i18n.locale).format(n);
  } catch {
    return String(n);
  }
}

const ENUMS: Record<string, Record<string, string>> = {
  'appearance.language': {
    'zh-CN': 'option.zh-CN',
    'zh-TW': 'option.zh-TW',
    en: 'option.en',
    ja: 'option.ja',
    ko: 'option.ko',
    es: 'option.es',
    fr: 'option.fr',
    de: 'option.de',
    'pt-BR': 'option.pt-BR',
    ru: 'option.ru'
  },
  'appearance.theme': { system: 'option.system', light: 'option.light', dark: 'option.dark' },
  'appearance.density': { comfortable: 'option.comfortable', compact: 'option.compact' },
  'appearance.layout': { auto: 'option.auto', split: 'option.split', single: 'option.single' },
  'appearance.dateFormat': {
    'yyyy-MM-dd HH:mm': 'option.date.iso',
    'MMM d, yyyy HH:mm': 'option.date.month',
    'dd/MM/yyyy HH:mm': 'option.date.dmy'
  },
  'reading.mode': { sanitized: 'option.sanitized', simplified: 'option.simplified', text: 'option.text' },
  'reading.markReadPolicy': { delay: 'option.delay', manual: 'option.manual' },
  'privacy.remoteDefault': { block: 'option.block', allow: 'option.allow' },
  'privacy.receiptPolicy': { never: 'option.never', ask: 'option.ask' },
  'compose.mode': { rich: 'option.rich', plain: 'option.plain' },
  'privacy.receiptPolicyDest': { generic: 'option.generic', mailbox: 'option.mailbox', sender: 'option.sender', subject: 'option.subject', full: 'option.full' }
};

export function enumLabel(key: string, value: string): string {
  const mapped = ENUMS[key]?.[value];
  if (mapped) return t(mapped);
  if (key === 'notifications.privacyMax') {
    const destMap: Record<string, string> = {
      generic: 'option.generic',
      mailbox: 'option.mailbox',
      sender: 'option.sender',
      subject: 'option.subject',
      full: 'option.full'
    };
    if (destMap[value]) return t(destMap[value]);
  }
  return value;
}

export function settingLabel(key: string, labelKey?: string): string {
  const k = `settings.${key}.label`;
  if (hasKey(k)) return t(k);
  if (labelKey && hasKey(labelKey)) return t(labelKey);
  return t('settings.keyUnavailable', { key });
}

export function settingDescription(key: string, descriptionKey?: string): string {
  const k = `settings.${key}.description`;
  if (hasKey(k)) return t(k);
  if (descriptionKey && hasKey(descriptionKey)) return t(descriptionKey);
  return '';
}

export function settingUnit(unit?: string): string {
  if (!unit) return '';
  const k = `unit.${unit}`;
  return hasKey(k) ? t(k) : unit;
}

export function sourceLabel(source: string): string {
  switch (source) {
    case 'default':
      return t('settings.sourceDefault');
    case 'global':
      return t('settings.sourceGlobal');
    case 'mailbox':
      return t('settings.sourceMailbox');
    default:
      return source;
  }
}

export function localizeError(err: unknown, fallbackKey = 'error.generic'): string {
  if (err instanceof ApiError) {
    return localizeApiError(err, fallbackKey);
  }
  return t(fallbackKey);
}

export function localizeApiError(err: ApiError, fallbackKey = 'error.generic'): string {
  const title = (err.title || '').toLowerCase();
  const detail = (err.detail || '').toLowerCase();
  const text = `${title} ${detail}`;
  if (err.reauthRequired) return t('error.reauthRequired');
  if (err.status === 0) return t('error.network');
  if (err.status === 401) return t('error.unauthorized');
  if (err.status === 403) return t('error.forbidden');
  if (err.status === 404) return t('error.notFound');
  if (err.status === 409) return t('error.conflict');
  if (err.status === 413) return t('error.tooLarge');
  if (err.status === 422) {
    return title.includes('unsupported') ? t('error.unsupported') : t('error.validation');
  }
  if (err.status === 429) return t('error.rateLimited');
  if (err.status === 502 || err.status === 504) return t('error.upstream');
  if (err.status >= 500) return t('error.unavailable');
  if (title.includes('csrf')) return t('error.csrf');
  if (title.includes('unsupported')) return t('error.unsupported');
  if (title.includes('timeout')) return t('error.timeout');
  if (title.includes('not_configured') || title.includes('not configured')) return t('error.notConfigured');
  if (title.includes('invalid') || title.includes('validation')) return t('error.validation');
  if (text.includes('rate limit') || text.includes('too many')) return t('error.rateLimited');
  if (text.includes('network') || text.includes('dial') || text.includes('connection refused')) return t('error.network');
  if (text.includes('timeout')) return t('error.timeout');
  if (text.includes('database')) return t('error.database');
  return t(fallbackKey);
}

const ERROR_TITLE_MAP: Record<string, string> = {
  unauthorized: 'error.unauthorized',
  invalid_credentials: 'error.invalidCredentials',
  invalid_password: 'error.invalidCredentials',
  invalid_code: 'error.invalidCode',
  invalid_recovery: 'error.invalidRecovery',
  rate_limited: 'error.rateLimited',
  csrf_invalid: 'error.csrf',
  csrf_failed: 'error.csrf',
  reauth_required: 'error.reauthRequired',
  fresh_auth_required: 'error.reauthRequired',
  forbidden: 'error.forbidden',
  not_found: 'error.notFound',
  conflict: 'error.conflict',
  validation_failed: 'error.validation',
  invalid_input: 'error.validation',
  too_large: 'error.tooLarge',
  unsupported: 'error.unsupported',
  unavailable: 'error.unavailable'
};

export function localizeApiErrorWithCode(err: ApiError): string {
  const key = ERROR_TITLE_MAP[(err.title || '').toLowerCase()];
  if (key) return t(key);
  return localizeApiError(err);
}

export function errorCategory(raw?: string | null): string {
  if (!raw) return t('category.none');
  const s = raw.toLowerCase();
  if (s.includes('reauth') || s.includes('auth') || s.includes('401') || s.includes('credential') || s.includes('token')) {
    return t('category.auth');
  }
  if (s.includes('rate') || s.includes('429') || s.includes('throttl') || s.includes('limit')) return t('category.rate_limit');
  if (s.includes('timeout') || s.includes('network') || s.includes('dial') || s.includes('dns') || s.includes('connect')) {
    return t('category.network');
  }
  if (s.includes('database') || s.includes('sql') || s.includes('postgres')) return t('category.database');
  if (s.includes('gap')) return t('category.gap');
  if (s.includes('provider') || s.includes('upstream') || s.includes('5')) return t('category.upstream');
  return t('category.unknown');
}

export function syncErrorMessage(raw?: string | null): string {
  if (!raw) return t('category.none');
  return errorCategory(raw);
}

export function lostFeatureLabel(feature: string): string {
  const k = `compose.convert.lostFeature.${feature}`;
  return hasKey(k) ? t(k) : feature;
}

export function providerName(provider: string): string {
  switch (provider) {
    case 'gmail':
      return 'Gmail';
    case 'graph':
      return 'Outlook';
    case 'imap':
      return 'IMAP/SMTP';
    default:
      return provider;
  }
}

export function folderRoleLabel(role: string): string {
  const k = `settings.identity.role.${role}`;
  return hasKey(k) ? t(k) : role;
}

export function mailboxStateLabel(state: string): string {
  const k = `settings.connections.mailboxState.${state}`;
  return hasKey(k) ? t(k) : state;
}

export function attemptStatusLabel(status: string): string {
  const k = `unsub.attemptStatus.${status}`;
  return hasKey(k) ? t(k) : status;
}

export function jobStatusLabel(status: string): string {
  const k = `settings.maintenance.jobStatus.${status}`;
  return hasKey(k) ? t(k) : status;
}

export type { MessageKey };
