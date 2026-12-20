const FALLBACK_TIME_ZONES = ['UTC'];

export function browserTimeZone(): string {
  try {
    return Intl.DateTimeFormat().resolvedOptions().timeZone || 'UTC';
  } catch {
    return 'UTC';
  }
}

export function timeZoneNames(current = ''): string[] {
  const zones = new Set<string>(FALLBACK_TIME_ZONES);
  try {
    const intl = Intl as typeof Intl & { supportedValuesOf?: (key: string) => string[] };
    for (const zone of intl.supportedValuesOf?.('timeZone') || []) zones.add(zone);
  } catch {
    // Older engines expose only the fallback list; the saved and local zones are still added below.
  }
  const local = browserTimeZone();
  if (local) zones.add(local);
  if (current.trim()) zones.add(current);
  return [...zones].sort((a, b) => a.localeCompare(b, 'en'));
}
