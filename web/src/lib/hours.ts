// The hours of the week when a machine is lent, HTC_EP_LENDING_HOURS: days,
// and hours unless all day, separated by commas, as in
// Mon-Fri 18:00-08:00, Sat-Sun. The service reads them the same way, with
// the same messages; internal/lending/testdata/vectors.json holds the cases on
// which they agree.

export const DAY = 24 * 60;
export const WEEK = 7 * DAY;

export const dayNames = ['Mon', 'Tue', 'Wed', 'Thu', 'Fri', 'Sat', 'Sun'];
const fullNames = ['Monday', 'Tuesday', 'Wednesday', 'Thursday', 'Friday', 'Saturday', 'Sunday'];
const entryPattern = /^([A-Za-z]+)(?: *- *([A-Za-z]+))?(?: +([0-9]{1,2}:[0-9]{2}) *- *([0-9]{1,2}:[0-9]{2}))?$/;

// An entry as written: the days from first to last, which may run past
// Sunday, and the minutes of the day from start to end, which runs into the
// next day if it is not after start. Without a time range, the whole day.
interface Entry {
  first: number;
  last: number;
  start: number;
  end: number;
  allDay: boolean;
}

type Read = { entries: Entry[] | 'always' | 'never'; error?: undefined } | { entries?: undefined; error: string };

const trim = (s: string) => s.replace(/^ +| +$/g, '');

class HoursError extends Error {}

function dayOf(word: string): number {
  const i = dayNames.findIndex((d) => d.toLowerCase() === word.toLowerCase());
  if (i < 0) throw new HoursError(`"${word}" is not a day; write Mon, Tue, Wed, Thu, Fri, Sat or Sun`);
  return i;
}

function minuteOf(t: string): number {
  const [h, m] = t.split(':').map(Number);
  if (h > 23 || m > 59) throw new HoursError(`"${t}" is not a time of day; write 00:00 to 23:59`);
  return h * 60 + m;
}

function read(text: string): Read {
  const t = trim(text);
  if (t === '') return { entries: 'always' };
  if (t.toLowerCase() === 'never') return { entries: 'never' };
  const entries: Entry[] = [];
  try {
    for (const raw of t.split(',')) {
      const entry = trim(raw);
      if (entry === '') throw new HoursError('an entry is empty; remove the extra comma');
      if (entry.toLowerCase() === 'never') throw new HoursError('never stands alone');
      const m = entryPattern.exec(entry);
      if (!m) throw new HoursError(`cannot read "${entry}"; write days, as Mon-Fri, and hours unless all day, as Mon-Fri 18:00-08:00`);
      const first = dayOf(m[1]);
      const last = m[2] ? dayOf(m[2]) : first;
      if (!m[3]) {
        entries.push({ first, last, start: 0, end: DAY, allDay: true });
        continue;
      }
      const start = minuteOf(m[3]);
      const end = minuteOf(m[4]);
      entries.push({ first, last, start, end: end <= start ? end + DAY : end, allDay: false });
    }
  } catch (e) {
    if (e instanceof HoursError) return { error: e.message };
    throw e;
  }
  return { entries };
}

export type ParsedHours = { minutes: Uint8Array; error?: undefined } | { minutes?: undefined; error: string };

// parseHours gives the minutes of the week, from Monday 00:00, when the
// machine is lent, with 1 for each; or what is wrong, without a capital
// letter or a full stop.
export function parseHours(text: string): ParsedHours {
  const r = read(text);
  if (r.error !== undefined) return { error: r.error };
  const minutes = new Uint8Array(WEEK);
  if (r.entries === 'always') return { minutes: minutes.fill(1) };
  if (r.entries === 'never') return { minutes };
  for (const e of r.entries) {
    for (let d = e.first; ; d = (d + 1) % 7) {
      for (let i = d * DAY + e.start; i < d * DAY + e.end; i++) minutes[i % WEEK] = 1;
      if (d === e.last) break;
    }
  }
  return { minutes };
}

// spans are the minutes as ranges [start, end), each as long as it can be
// within the week.
export function spans(minutes: Uint8Array): [number, number][] {
  const out: [number, number][] = [];
  for (let i = 0; i < minutes.length; i++) {
    if (!minutes[i]) continue;
    let j = i;
    while (j < minutes.length && minutes[j]) j++;
    out.push([i, j]);
    i = j;
  }
  return out;
}

// hoursWithin says whether every hour of value is one of the limit's.
export function hoursWithin(value: string, limit: string): boolean {
  const v = parseHours(value);
  const edge = parseHours(limit);
  if (!v.minutes || !edge.minutes) return false;
  const allowed = edge.minutes;
  return v.minutes.every((lent, i) => !lent || allowed[i] === 1);
}

// hoursProblem says why a value cannot be read, as a sentence, or ''.
export function hoursProblem(text: string): string {
  const r = parseHours(text);
  return r.error === undefined ? '' : `${r.error[0].toUpperCase()}${r.error.slice(1)}.`;
}

// clock writes minutes of the day as people say them: 6 pm, 8:30 am, noon.
function clock(minutes: number): string {
  const m = minutes % DAY;
  if (m === 0) return 'midnight';
  if (m === 12 * 60) return 'noon';
  const h = Math.floor(m / 60);
  const min = m % 60;
  const h12 = h % 12 === 0 ? 12 : h % 12;
  return `${h12}${min ? `:${String(min).padStart(2, '0')}` : ''} ${h < 12 ? 'am' : 'pm'}`;
}

// days names the days from first to last.
function days(first: number, last: number): string {
  if (first === 0 && last === 4) return 'weekdays';
  if (first === 5 && last === 6) return 'weekends';
  if (first === 0 && last === 6) return 'every day';
  if (first === last) return fullNames[first];
  return `${fullNames[first]} to ${fullNames[last]}`;
}

function phrase(e: Entry): string {
  if (e.allDay) {
    if (e.first === 5 && e.last === 6) return 'all weekend';
    if (e.first === 0 && e.last === 6) return 'all week';
    return `all day ${e.first === 0 && e.last === 4 ? 'on weekdays' : days(e.first, e.last)}`;
  }
  const next = e.end - e.start === DAY ? ' the next day' : '';
  return `${days(e.first, e.last)} ${clock(e.start)} to ${clock(e.end)}${next}`;
}

// describeHours reads a value in words, such as "Weekdays 6 pm to 8 am; all
// weekend", or gives '' if it cannot be read.
export function describeHours(text: string): string {
  const r = read(text);
  if (r.error !== undefined) return '';
  if (r.entries === 'always') return 'At any hour';
  if (r.entries === 'never') return 'Never';
  const out = r.entries.map(phrase).join('; ');
  return out[0].toUpperCase() + out.slice(1);
}

// A row of the hours as the form shows them: the days chosen, from Monday,
// and the whole day or the times from and to, as HH:MM, '' until chosen. A
// time to at or before from runs into the next day.
export interface HoursRow {
  days: boolean[];
  allDay: boolean;
  from: string;
  to: string;
}

export type HoursChoice = { mode: 'always' } | { mode: 'never' } | { mode: 'some'; rows: HoursRow[] };

const hhmm = (minutes: number) => {
  const m = minutes % DAY;
  return `${String(Math.floor(m / 60)).padStart(2, '0')}:${String(m % 60).padStart(2, '0')}`;
};

// hoursRows reads a value as rows, with the days of entries at the same
// times in one row, or gives null if it cannot be read.
export function hoursRows(text: string): HoursChoice | null {
  const r = read(text);
  if (r.error !== undefined) return null;
  if (r.entries === 'always' || r.entries === 'never') return { mode: r.entries };
  const rows: HoursRow[] = [];
  const at = new Map<string, HoursRow>();
  for (const e of r.entries) {
    const from = e.allDay ? '' : hhmm(e.start);
    const to = e.allDay ? '' : hhmm(e.end);
    const key = e.allDay ? 'all day' : `${from}-${to}`;
    let row = at.get(key);
    if (!row) {
      row = { days: Array<boolean>(7).fill(false), allDay: e.allDay, from, to };
      at.set(key, row);
      rows.push(row);
    }
    for (let d = e.first; ; d = (d + 1) % 7) {
      row.days[d] = true;
      if (d === e.last) break;
    }
  }
  return { mode: 'some', rows };
}

// dayRanges writes the days chosen as ranges where they follow each other,
// as Mon-Fri or Sat-Sun. A range runs past Sunday, as Fri-Mon, where it is
// three days or more.
function dayRanges(days: boolean[]): string[] {
  const runs: [number, number][] = [];
  for (let d = 0; d < 7; d++) {
    if (!days[d]) continue;
    let last = d;
    while (last < 6 && days[last + 1]) last++;
    runs.push([d, last]);
    d = last;
  }
  const head = runs[0];
  const tail = runs[runs.length - 1];
  if (runs.length > 1 && head[0] === 0 && tail[1] === 6 && head[1] + 1 + (7 - tail[0]) >= 3) {
    runs.shift();
    tail[1] = head[1];
  }
  return runs.map(([first, last]) => (first === last ? dayNames[first] : `${dayNames[first]}-${dayNames[last]}`));
}

const timePattern = /^[0-9]{2}:[0-9]{2}$/;

// rowsHours writes rows as a value, leaving out rows without a day, or says
// what is missing, as a sentence.
export function rowsHours(rows: HoursRow[]): { value: string; error?: undefined } | { value?: undefined; error: string } {
  const entries: string[] = [];
  for (const row of rows) {
    if (!row.days.some(Boolean)) continue;
    if (!row.allDay && !(timePattern.test(row.from) && timePattern.test(row.to))) {
      return { error: 'Give each row a time to start and a time to end, or choose All day.' };
    }
    const times = row.allDay ? '' : ` ${row.from}-${row.to}`;
    for (const days of dayRanges(row.days)) entries.push(days + times);
  }
  if (entries.length === 0) return { error: 'Choose at least one day.' };
  return { value: entries.join(', ') };
}

// hoursPresets are hours that people often choose, to start from.
export const hoursPresets: [string, string][] = [
  ['Nights and weekends', 'Mon-Fri 18:00-08:00, Sat-Sun'],
  ['Weekends', 'Sat-Sun'],
  ['Every night', 'Mon-Sun 22:00-06:00'],
];
