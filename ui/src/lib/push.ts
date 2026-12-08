// Turning notifications on for this browser, shared by the Alerts page and
// the prompt an installed app shows once.
import { api } from './api';
import { deviceLabel, keyBytes } from './device';
import type { PushSubscriptionInfo } from './types';

export const pushCapable = 'serviceWorker' in navigator && 'PushManager' in window && 'Notification' in window;

export const pushWorker = () => Promise.race([
  navigator.serviceWorker.ready,
  new Promise<never>((_, no) => setTimeout(() => no(new Error('The page’s background worker did not start. Reload and try again.')), 8000)),
]);

export function registerPush(sub: PushSubscription): Promise<PushSubscriptionInfo> {
  return api<PushSubscriptionInfo>('POST', 'push/subscriptions', { ...sub.toJSON(), label: deviceLabel(navigator.userAgent, navigator.maxTouchPoints) });
}

// Asks the browser for permission and subscribes. Returns this device's entry,
// or what the person answered when they did not allow it.
export async function subscribeHere(publicKey: string): Promise<PushSubscriptionInfo | 'denied' | 'default'> {
  const allowed = await Notification.requestPermission();
  if (allowed !== 'granted') return allowed;
  const reg = await pushWorker();
  const options = { userVisibleOnly: true, applicationServerKey: keyBytes(publicKey) };
  let sub: PushSubscription;
  try {
    sub = await reg.pushManager.subscribe(options);
  } catch {
    // Left over from another server key: drop it and ask afresh.
    await (await reg.pushManager.getSubscription())?.unsubscribe();
    sub = await reg.pushManager.subscribe(options);
  }
  return registerPush(sub);
}
