// ago says how long ago a moment was, in the largest unit that fits.
export function ago(at: string | null | undefined, now = Date.now()): string {
  if (!at) return 'never';
  const s = Math.round((now - Date.parse(at)) / 1000);
  if (s < 45) return 'just now';
  for (const [unit, seconds] of [['day', 86400], ['hour', 3600], ['minute', 60]] as const) {
    if (s >= seconds) return `${count(Math.floor(s / seconds), unit)} ago`;
  }
  return '1 minute ago';
}

export function count(n: number, what: string): string {
  return `${n} ${what}${n === 1 ? '' : 's'}`;
}

export function dateTime(at: string | null | undefined): string {
  return at ? new Date(at).toLocaleString(undefined, { dateStyle: 'medium', timeStyle: 'short' }) : '';
}

export function memory(mb: number): string {
  return mb >= 1024 ? `${Math.round(mb / 1024)} GB` : `${mb} MB`;
}

// shortKey is the start of a fingerprint, in groups that can be read aloud.
export function shortKey(fingerprint: string): string {
  return fingerprint.slice(0, 16).replace(/(.{4})(?=.)/g, '$1 ');
}

// shortImage leaves out an image's digest.
export function shortImage(image: string): string {
  return image.split('@')[0];
}

export const number = (n: number) => n.toLocaleString();

// seconds shows a moment to the second, for logs.
export function seconds(at: string): string {
  return new Date(at).toLocaleString(undefined, { dateStyle: 'short', timeStyle: 'medium' });
}

// toLocal and fromLocal are between a moment and what a date-and-time field
// holds, which is in the person's own time zone.
export function toLocal(at: string): string {
  const t = new Date(at);
  if (!at || Number.isNaN(t.getTime())) return '';
  return new Date(t.getTime() - t.getTimezoneOffset() * 60_000).toISOString().slice(0, 16);
}

export function fromLocal(value: string): string {
  const t = new Date(value);
  return value && !Number.isNaN(t.getTime()) ? t.toISOString().replace('.000Z', 'Z') : '';
}

export const day = (at: string) => new Date(at).toLocaleDateString(undefined, { dateStyle: 'medium' });
export const clock = (at: string) => new Date(at).toLocaleTimeString(undefined, { hour: '2-digit', minute: '2-digit', second: '2-digit', hourCycle: 'h23' });

export function size(bytes: number): string {
  if (bytes < 1000) return `${bytes} B`;
  return bytes < 1e6 ? `${Math.round(bytes / 1e3)} kB` : `${(bytes / 1e6).toFixed(1)} MB`;
}
