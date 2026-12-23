// What settings' values mean to people: durations, sizes and lists of
// networks, between what people type and what the service stores.

import type { Setting } from './api';
import { describeHours, hoursProblem } from './hours';

export type Parsed = { value: string; error?: undefined } | { value?: undefined; error: string };

const isWhole = (v: string) => /^-?\d+$/.test(v);

// formatDuration shows seconds as Go does, without the parts that are zero:
// 90 is 1m30s and 14280 is 3h58m.
export function formatDuration(seconds: number): string {
  if (seconds === 0) return '0s';
  const sign = seconds < 0 ? '-' : '';
  let s = Math.abs(seconds);
  const h = Math.floor(s / 3600);
  s -= h * 3600;
  const m = Math.floor(s / 60);
  s -= m * 60;
  return sign + [h && `${h}h`, m && `${m}m`, s && `${s}s`].filter(Boolean).join('');
}

// Units of a duration in seconds. Units smaller than a second are read so
// that a whole number of seconds written in them, such as 1500ms or 2000ms,
// is taken, and anything else is refused clearly.
const durationUnits: Record<string, number> = { h: 3600, m: 60, s: 1, ms: 1e-3, us: 1e-6, 'µs': 1e-6, 'μs': 1e-6, ns: 1e-9 };
const durationPart = '(\\d+(?:\\.\\d*)?|\\.\\d+)(ns|us|µs|μs|ms|h|m|s)';
const durationPattern = new RegExp(`^(?:${durationPart})+$`);
const durationParts = new RegExp(durationPart, 'g');
const example = 'such as 90s, 15m or 2h30m';

// parseDuration reads a duration as Go writes one, such as 90s, 15m or
// 2h30m, or a number of seconds. It gives whole seconds, and takes no sign.
export function parseDuration(text: string): Parsed {
  const t = text.replace(/\s+/g, '');
  const shown = text.trim();
  if (t === '') return { error: `Give a duration, ${example}.` };
  if (/^[+-]/.test(t)) return { error: `Write the duration without a sign, ${example}.` };
  let total: number;
  if (/^\d+$/.test(t)) {
    total = Number(t);
  } else if (durationPattern.test(t)) {
    total = [...t.matchAll(durationParts)].reduce((n, p) => n + Number(p[1]) * durationUnits[p[2]], 0);
  } else {
    return { error: `${shown} is not a duration. Write it ${example}.` };
  }
  if (!(total <= Number.MAX_SAFE_INTEGER)) return { error: `${shown} is too long.` };
  const whole = Math.round(total);
  if (Math.abs(total - whole) > 1e-12 * Math.max(1, total)) return { error: `${shown} is not a whole number of seconds.` };
  return { value: String(whole) };
}

// showDuration is a stored value as a duration, or as it is if it is not a
// number of seconds.
export const showDuration = (v: string) => (isWhole(v) ? formatDuration(Number(v)) : v);

// Sizes are in MB as HTCondor counts them: 1 GB is 1024 MB, and 1 TB is
// 1024 GB.
export const sizeUnits = { MB: 1, GB: 1024 } as const;
export type SizeUnit = keyof typeof sizeUnits;
const sizeWords: Record<string, number> = { M: 1, MB: 1, MIB: 1, G: 1024, GB: 1024, GIB: 1024, T: 1024 * 1024, TB: 1024 * 1024, TIB: 1024 * 1024 };

export function formatMegabytes(mb: number): string {
  if (mb !== 0 && mb % (1024 * 1024) === 0) return `${mb / (1024 * 1024)} TB`;
  return mb !== 0 && mb % 1024 === 0 ? `${mb / 1024} GB` : `${mb} MB`;
}

export const showMegabytes = (v: string) => (isWhole(v) ? formatMegabytes(Number(v)) : v);

// bestUnit is the unit that shows a number of MB without a fraction.
export const bestUnit = (mb: number): SizeUnit => (mb !== 0 && mb % 1024 === 0 ? 'GB' : 'MB');

// parseSize reads an amount, in unit unless it names its own, as whole MB.
export function parseSize(text: string, unit: SizeUnit = 'MB'): Parsed {
  const t = text.trim();
  const m = /^(\d+(?:\.\d*)?|\.\d+)\s*([A-Za-z]*)$/.exec(t);
  const per = m && (m[2] === '' ? sizeUnits[unit] : sizeWords[m[2].toUpperCase()]);
  if (!m || !per) return { error: t === '' ? 'Give an amount.' : `${t} is not an amount, such as 512 MB or 4 GB.` };
  const mb = Number(m[1]) * per;
  if (!(mb <= Number.MAX_SAFE_INTEGER)) return { error: `${t} is too large.` };
  if (Math.abs(mb - Math.round(mb)) > 1e-9) return { error: `${t} is not a whole number of MB.` };
  return { value: String(Math.round(mb)) };
}

// Networks are IPv4 or IPv6 addresses, each with a prefix length or not.
function ipv4(a: string): boolean {
  const parts = a.split('.');
  return parts.length === 4 && parts.every((p) => /^(0|[1-9]\d{0,2})$/.test(p) && Number(p) <= 255);
}

function ipv6(a: string): boolean {
  if (!a.includes(':') || !/^[0-9A-Fa-f:.]+$/.test(a) || /^::ffff:/i.test(a)) return false;
  try {
    return new URL(`http://[${a}]/`).hostname !== '';
  } catch {
    return false;
  }
}

// networkProblem says why an item is not a network, or ''. With v4only, it
// must be an IPv4 network.
export function networkProblem(item: string, v4only = false): string {
  const [addr, bits, more] = item.split('/');
  const v4 = ipv4(addr);
  const v6 = !v4 && ipv6(addr);
  const max = v4 ? 32 : 128;
  const ok = (v4 || v6) && more === undefined && (bits === undefined || (/^(0|[1-9]\d{0,2})$/.test(bits) && Number(bits) <= max));
  if (ok && v6 && v4only) return 'This setting takes IPv4 networks only.';
  if (ok) return '';
  return v4only
    ? `${item} is not an IPv4 network, such as 10.1.0.0/16 or 192.168.1.5.`
    : `${item} is not an IPv4 or IPv6 network, such as 10.1.0.0/16, 192.168.1.5 or 2001:db8::/32.`;
}

// ipv4Only reports whether a list of networks takes IPv4 networks only:
// whether its pattern refuses every IPv6 network tried.
const ipv6Samples = ['2001:db8::/32', 'fd00::/8', '::/0', '2001:db8::1'];
export const ipv4Only = (s: Pick<Setting, 'pattern'>) =>
  !!s.pattern && fits(s.pattern, '10.1.0.0/16') && ipv6Samples.every((n) => !fits(s.pattern!, n));

export const splitList = (v: string | null) => (v ?? '').split(',').map((s) => s.trim()).filter(Boolean);

// SafePattern is what a text setting without a pattern of its own must fit.
export const safePattern = '[A-Za-z0-9._:/@,+-]*';

// fits reports whether a value fits a pattern in full. A pattern that this
// browser cannot read fits anything: the service checks it.
export function fits(pattern: string, value: string): boolean {
  try {
    return new RegExp(`^(?:${pattern})$`).test(value);
  } catch {
    return true;
  }
}

// patternProblem says why a text does not fit the setting, or ''.
export function patternProblem(s: Setting, value: string): string {
  if (s.pattern) return fits(s.pattern, value) ? '' : `${value === '' ? 'An empty value' : value} does not fit. It must match ${s.pattern}`;
  return fits(safePattern, value) ? '' : 'Only letters, digits and . _ : / @ , + - are allowed.';
}

// rangeText says what a number may be, in the setting's own terms.
export function rangeText(s: Setting): string {
  const show = s.kind === 'duration' ? formatDuration : s.kind === 'megabytes' ? formatMegabytes : (n: number) => String(n);
  const what = s.kind === 'duration' || s.kind === 'megabytes' ? '' : 'A whole number';
  const { min, max } = s;
  if (min !== undefined && max !== undefined) return what ? `${what} from ${min} to ${max}.` : `From ${show(min)} to ${show(max)}.`;
  if (min !== undefined) return what ? `${what}, at least ${min}.` : `At least ${show(min)}.`;
  if (max !== undefined) return what ? `${what}, at most ${max}.` : `At most ${show(max)}.`;
  return what ? `${what}.` : '';
}

// numberProblem checks a whole number against the setting's range.
export function numberProblem(s: Setting, value: string): string {
  if (!isWhole(value)) return `${value === '' ? 'An empty value' : value} is not a whole number.`;
  const n = Number(value);
  return (s.min !== undefined && n < s.min) || (s.max !== undefined && n > s.max) ? rangeText(s) : '';
}

// show is a value as people read it.
export function show(s: Pick<Setting, 'type' | 'kind'>, v: string): string {
  if (s.type === 'bool') return v === 'true' ? 'yes' : 'no';
  if (s.kind === 'duration') return showDuration(v);
  if (s.kind === 'megabytes') return showMegabytes(v);
  if (s.kind === 'networks') return splitList(v).join(', ') || 'none';
  if (s.kind === 'hours') return v.trim() === '' ? 'at any hour' : describeHours(v) ? `${v} (${describeHours(v)})` : v;
  return v === '' ? '(empty)' : v;
}

// problem says why a value cannot be saved, or ''. The service checks
// again.
export function problem(s: Setting, value: string): string {
  if (s.type === 'int') return numberProblem(s, value);
  if (s.type === 'string' && s.kind === 'networks') {
    const bad = splitList(value)
      .map((n) => networkProblem(n, ipv4Only(s)))
      .find(Boolean);
    return bad || patternProblem(s, splitList(value).join(','));
  }
  if (s.type === 'string' && s.kind === 'hours') return hoursProblem(value) || patternProblem(s, value);
  if (s.type === 'string') return patternProblem(s, value);
  if (s.type === 'expr' && value.trim() === '') return 'An expression may not be empty.';
  return '';
}
