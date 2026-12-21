// One slot per resource/scope. Invalidations during a read coalesce into one
// follow-up; an authoritative mutation response supersedes that read instead.
export class ResourceSlot<T> {
  value?: T;
  private expires = 0;
  private revision = 0;
  get version() { return this.revision; }
  get fresh() { return this.expires > Date.now(); }
  get loading() { return Boolean(this.pending); }
  private generation = 0;
  private pending?: Promise<T>;

  private readonly ttl: number;
  private readonly publish?: (value: T) => void;

  constructor(ttl: number, publish?: (value: T) => void) {
    this.ttl = ttl;
    this.publish = publish;
  }

  set(value: T) {
    this.expires = Date.now() + this.ttl;
    this.replace(value);
  }

  // A partial update must not extend the freshness of unrelated rows.
  replace(value: T) {
    this.revision++;
    this.value = value;
    this.publish?.(value);
  }

  invalidate() {
    this.revision++;
    this.expires = 0;
  }

  clear() {
    this.generation++;
    this.invalidate();
    this.value = undefined;
    this.pending = undefined;
  }

  read(load: () => Promise<T>, force = false): Promise<T> {
    if (!force && this.expires > Date.now() && this.value !== undefined) return Promise.resolve(this.value);
    if (this.pending) return this.pending;
    const request = this.fetch(load, force).finally(() => {
      if (this.pending === request) this.pending = undefined;
    });
    this.pending = request;
    return request;
  }

  private async fetch(load: () => Promise<T>, force: boolean, retry = true): Promise<T> {
    const revision = this.revision;
    const generation = this.generation;
    let value: T;
    try {
      value = await load();
    } catch (error) {
      if (generation === this.generation && !force && this.value !== undefined) return this.value;
      throw error;
    }
    if (revision === this.revision) {
      this.set(value);
      return value;
    }
    if (generation !== this.generation) throw new Error('Resource scope expired');
    if (this.expires && this.value !== undefined) return this.value;
    // Under sustained changes, keep the slot stale rather than starving the UI.
    return retry ? this.fetch(load, force, false) : this.value ?? value;
  }
}
