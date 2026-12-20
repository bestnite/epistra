import { zhCN, type MessageKey } from './zh-CN';
import { en } from './en';
import { ApiError } from '$lib/api/client';

type Locale = 'zh-CN' | 'en';
const packs: Record<Locale, Record<string, string>> = {
  'zh-CN': zhCN,
  en
};

function initialLocale(): Locale {
  try {
    const saved = localStorage.getItem('mail.language');
    if (saved === 'en' || saved === 'zh-CN') return saved;
  } catch {
    // ignore
  }
  return 'zh-CN';
}

class I18nState {
  locale = $state<Locale>(initialLocale());

  setLocale(locale: string | undefined | null): void {
    const next: Locale = locale === 'en' ? 'en' : 'zh-CN';
    if (next === this.locale) return;
    this.locale = next;
    try {
      localStorage.setItem('mail.language', next);
    } catch {
      // ignore
    }
    if (typeof document !== 'undefined') document.documentElement.lang = next;
  }

  t(key: string, params?: Record<string, string | number | boolean | undefined | null>): string {
    // Reading locale makes template calls reactive.
    const pack = packs[this.locale] ?? packs['zh-CN'];
    let text = pack[key];
    if (text === undefined) {
      const fallback = packs['zh-CN'][key];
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
  return key in packs['zh-CN'] && key in packs.en;
}

export function formatNumber(n: number): string {
  try {
    return new Intl.NumberFormat(i18n.locale).format(n);
  } catch {
    return String(n);
  }
}

const ENUMS: Record<string, Record<string, string>> = {
  'appearance.language': { 'zh-CN': 'option.zh-CN', en: 'option.en' },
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
  'notifications.disclosure': {
    generic: 'option.generic',
    mailbox: 'option.mailbox',
    sender: 'option.sender',
    subject: 'option.subject'
  },
  'privacy.receiptPolicyDest': { generic: 'option.generic', mailbox: 'option.mailbox', sender: 'option.sender', subject: 'option.subject' }
};

export function enumLabel(key: string, value: string): string {
  const mapped = ENUMS[key]?.[value];
  if (mapped) return t(mapped);
  if (key === 'notifications.privacyMax') {
    const destMap: Record<string, string> = {
      generic: 'option.generic',
      mailbox: 'option.mailbox',
      sender: 'option.sender',
      subject: 'option.subject'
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
  if (err.status === 422) return t('error.validation');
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
