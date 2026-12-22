// What an owner may choose for a setting whose values give the fleet more or
// less: the same as the profile's value, or less. The service checks again.

import type { Setting, SettingLimit } from './api';
import { hoursWithin } from './hours';
import { show, splitList } from './values';

// A network as a number, its prefix length, and the length of its address.
interface Net {
  n: bigint;
  bits: number;
  len: number;
}

function addr(a: string): { n: bigint; len: number } | null {
  if (/^\d+\.\d+\.\d+\.\d+$/.test(a)) {
    const parts = a.split('.').map(Number);
    if (parts.some((p) => p > 255) || a.split('.').some((p) => /^0\d/.test(p))) return null;
    return { n: parts.reduce((n, p) => (n << 8n) | BigInt(p), 0n), len: 32 };
  }
  if (!a.includes(':') || !/^[0-9A-Fa-f:.]+$/.test(a)) return null;
  let host: string;
  try {
    // The browser writes it in hexadecimal groups, with :: for the zeros.
    host = new URL(`http://[${a}]/`).hostname.slice(1, -1);
  } catch {
    return null;
  }
  const [head, tail] = host.includes('::') ? host.split('::') : [host, undefined];
  const groups = (s: string) => (s === '' ? [] : s.split(':'));
  const h = groups(head);
  const t = tail === undefined ? [] : groups(tail);
  const all = tail === undefined ? h : [...h, ...Array<string>(8 - h.length - t.length).fill('0'), ...t];
  if (all.length !== 8) return null;
  const n = all.reduce((n, g) => (n << 16n) | BigInt(parseInt(g, 16)), 0n);
  // An IPv4 address within IPv6 is refused, as the service refuses it.
  if (n >> 32n === 0xffffn) return null;
  return { n, len: 128 };
}

// parseNet reads a network, with a prefix length or not, or gives null.
export function parseNet(item: string): Net | null {
  const [a, b, more] = item.trim().split('/');
  const x = addr(a);
  if (!x || more !== undefined || (b !== undefined && !/^(0|[1-9]\d{0,2})$/.test(b))) return null;
  const bits = b === undefined ? x.len : Number(b);
  if (bits > x.len) return null;
  const host = (1n << BigInt(x.len - bits)) - 1n;
  return { n: x.n & ~host, bits, len: x.len };
}

const contains = (m: Net, n: Net) => m.len === n.len && m.bits <= n.bits && n.n >> BigInt(m.len - m.bits) === m.n >> BigInt(m.len - m.bits);

// covered says whether every address of n is in one of nets, which may take
// several to cover it.
export function covered(n: Net, nets: Net[]): boolean {
  if (nets.some((m) => contains(m, n))) return true;
  if (n.bits >= n.len || !nets.some((m) => contains(n, m))) return false;
  const bits = n.bits + 1;
  return covered({ n: n.n, bits, len: n.len }, nets) && covered({ n: n.n | (1n << BigInt(n.len - bits)), bits, len: n.len }, nets);
}

function nets(v: string): { items: string[]; nets: Net[] } | null {
  const items = splitList(v);
  const out = items.map(parseNet);
  return out.every((n) => n !== null) ? { items, nets: out as Net[] } : null;
}

// outside is a network that keeps value from being within a limit of
// networks: one of value's that the limit's do not cover, or one of the
// limit's that value's do not cover. It is null if value is within it, and
// '' if either cannot be read.
function outside(l: SettingLimit, value: string): string | null {
  const v = nets(value);
  const edge = nets(l.value);
  if (!v || !edge) return '';
  const [inner, outer] = l.way === 'superset' ? [edge, v] : [v, edge];
  const i = inner.nets.findIndex((n) => !covered(n, outer.nets));
  return i < 0 ? null : inner.items[i];
}

// addsConditions says whether value is $(name) && (conditions): the value
// before it, with more conditions. The service reads it as a ClassAd.
export function addsConditions(name: string, value: string): boolean {
  const v = value.trim();
  const head = new RegExp(`^\\$\\(${name.replace(/[^A-Za-z0-9_]/g, '')}\\)\\s*&&\\s*\\(`, 'i').exec(v);
  if (!head) return false;
  let depth = 1;
  let quote = '';
  for (let i = head[0].length; i < v.length; i++) {
    const c = v[i];
    if (quote) {
      if (c === '\\') i++;
      else if (c === quote) quote = '';
    } else if (c === '"' || c === "'") {
      quote = c;
    } else if (c === '(') {
      depth++;
    } else if (c === ')' && --depth === 0) {
      return i === v.length - 1 && v.slice(head[0].length, i).trim() !== '';
    }
  }
  return false;
}

// within says whether value of the setting name gives the fleet the same as
// the limit or less.
export function within(l: SettingLimit, value: string, name = ''): boolean {
  if (value === l.value) return true;
  switch (l.way) {
    case 'adds':
      return addsConditions(name, value);
    case 'at_least':
    case 'at_most': {
      if (!/^-?\d+$/.test(value) || !/^-?\d+$/.test(l.value)) return false;
      const [v, edge] = [BigInt(value), BigInt(l.value)];
      return l.way === 'at_least' ? v >= edge : v <= edge;
    }
    case 'order': {
      const order = l.order ?? [];
      const [v, edge] = [order.indexOf(value), order.indexOf(l.value)];
      return v >= 0 && edge >= 0 && v <= edge;
    }
    case 'subset':
    case 'superset':
      return outside(l, value) === null;
    case 'hours':
      return hoursWithin(value, l.value);
  }
  return false;
}

// choices says what may be chosen.
export function choices(s: Setting, l: SettingLimit): string {
  const shown = show(s, l.value);
  switch (l.way) {
    case 'at_least':
      return `${shown} or ${s.kind === 'duration' ? 'longer' : 'more'}`;
    case 'at_most':
      return `${shown} or ${s.kind === 'duration' ? 'shorter' : 'less'}`;
    case 'order': {
      const order = l.order ?? [];
      const i = order.indexOf(l.value);
      if (i < 0) return shown;
      return order
        .slice(0, i + 1)
        .reverse()
        .filter((v) => !s.enum?.length || s.enum.includes(v))
        .join(' or ');
    }
    case 'subset':
      return splitList(l.value).length === 0 ? 'no networks' : 'networks within these';
    case 'superset':
      return splitList(l.value).length === 0 ? 'any networks' : 'these networks and any others';
    case 'hours':
      return 'hours within these';
  }
  return shown;
}

// form is how conditions are added to a setting's value.
const form = (s: Setting) => `$(${s.name}) && (conditions)`;

// whose names where the limit comes from.
const whose = (s: Setting) => (s.from === 'profile' ? 'Profile' : 'Default');

// limitNote says what the limit is, beside the field.
export function limitNote(s: Setting): string {
  const l = s.limit;
  if (!l) return '';
  const who = l.binds ? 'You' : 'The owner';
  if (l.way === 'adds') return `${whose(s)}: ${show(s, l.value)}. ${who} may only add conditions, written as ${form(s)}.`;
  if (l.way === 'exact') return `${whose(s)}: ${show(s, l.value)}. ${who} may only choose the same value.`;
  return `${whose(s)}: ${show(s, l.value)}. ${who} may choose ${choices(s, l)}.`;
}

// limitProblem says why the person may not choose value, or ''.
export function limitProblem(s: Setting, value: string): string {
  const l = s.limit;
  if (!l?.binds || within(l, value, s.name)) return '';
  const start = s.from === 'profile' ? "The profile's value is" : 'The default is';
  if (l.way === 'adds') return `You can only add conditions to the ${s.from === 'profile' ? "profile's" : 'default'} ${s.name}, written as ${form(s)}.`;
  if (l.way === 'exact') return `${start} ${show(s, l.value)}. You can only choose the same value.`;
  let text = `${start} ${show(s, l.value)}. You can only choose a value that gives the same or less: ${choices(s, l)}.`;
  const lists = l.way === 'subset' || l.way === 'superset';
  const bad = lists ? splitList(value).find((n) => parseNet(n) === null) : undefined;
  const n = lists && !bad ? outside(l, value) : null;
  if (bad) text += ` ${bad} is not an IPv4 or IPv6 network.`;
  else if (n) text += l.way === 'subset' ? ` ${n} is not within it.` : ` ${n} is missing.`;
  return text;
}

// effectNote says what is in effect when the machine's own value gives more
// than the limit allows, or ''.
export function effectNote(s: Setting): string {
  const l = s.limit;
  if (s.effective === undefined || !l || s.own === null) return '';
  const what =
    s.effective === l.value
      ? s.from === 'profile'
        ? "the profile's value"
        : 'the default'
      : l.way === 'subset'
        ? 'what both allow'
        : l.way === 'hours'
          ? 'the hours of both'
          : 'what either blocks';
  return `In effect: ${show(s, s.effective)}, ${what}. This machine's value, ${show(s, s.own)}, gives more than the ${s.from === 'profile' ? 'profile' : 'default'} allows.`;
}
