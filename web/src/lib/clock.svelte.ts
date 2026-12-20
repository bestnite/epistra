class Clock {
  now = $state(Date.now());

  constructor() {
    if (typeof window !== 'undefined') {
      window.setInterval(() => {
        this.now = Date.now();
      }, 30_000);
    }
  }
}

export const clock = new Clock();
