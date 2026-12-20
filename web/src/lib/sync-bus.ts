// Cross-tab notification that a manual sync was just requested. The server
// remains the source of truth for running state and progress; this only lets
// other open pages refresh their state without waiting for the 30s poll.
const CHANNEL_NAME = 'mail.sync';

export function announceSyncStarted(): void {
  try {
    const channel = new BroadcastChannel(CHANNEL_NAME);
    channel.postMessage({ type: 'started', at: Date.now() });
    channel.close();
  } catch {
    // BroadcastChannel is unavailable; polling still picks up the run.
  }
}

export function onSyncStarted(handler: () => void): () => void {
  try {
    const channel = new BroadcastChannel(CHANNEL_NAME);
    channel.onmessage = (event) => {
      if (event.data?.type === 'started') handler();
    };
    return () => channel.close();
  } catch {
    return () => {};
  }
}
