// Motion helpers for Svelte JS transitions. CSS animations and transitions use
// the --dur-* tokens, which the reduced-motion media query zeroes out.
export function prefersReducedMotion(): boolean {
  return typeof window !== 'undefined'
    && typeof window.matchMedia === 'function'
    && window.matchMedia('(prefers-reduced-motion: reduce)').matches;
}

export function motionDuration(ms: number): number {
  return prefersReducedMotion() ? 0 : ms;
}
