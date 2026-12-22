// What tables do, apart from how they look.

export type Kind = 'text' | 'number' | 'time' | 'version';
export type SortValue = string | number | null | undefined;

const text = new Intl.Collator(undefined, { numeric: true, sensitivity: 'base' });

// compareVersions orders versions by their numbers. One with something after
// a hyphen comes before the same one without, as in 1.2.0-rc1 and 1.2.0.
export function compareVersions(a: string, b: string): number {
  const split = (v: string) => {
    const [, core, , rest] = /^(.*?)(-(.*))?$/s.exec(v.trim().replace(/(^|\s)v(?=\d)/, '$1')) ?? ['', v];
    return { core, rest };
  };
  const x = split(a);
  const y = split(b);
  return text.compare(x.core, y.core) || Number(!x.rest) - Number(!y.rest) || text.compare(x.rest ?? '', y.rest ?? '');
}

const empty = (v: SortValue) => v === null || v === undefined || v === '';

// compare orders two values by what they mean. Empty ones come last either way.
export function compare(kind: Kind, a: SortValue, b: SortValue, down: boolean): number {
  if (empty(a) || empty(b)) return Number(empty(a)) - Number(empty(b));
  let order: number;
  if (kind === 'number') order = Number(a) - Number(b);
  else if (kind === 'time') order = Date.parse(String(a)) - Date.parse(String(b));
  else if (kind === 'version') order = compareVersions(String(a), String(b));
  else order = text.compare(String(a), String(b));
  return down ? -order : order;
}

export interface Column<T> {
  key: string;
  head: string;
  cell: (row: T) => React.ReactNode;
  kind?: Kind;
  // sort gives what the column is sorted by. Without it, it is not sorted here.
  sort?: (row: T) => SortValue;
  // down says that the first click puts the highest or the newest first.
  down?: boolean;
  // ways names the two orders, for the list on a phone.
  ways?: [string, string];
  // figures are set to the right, so that their digits line up.
  figures?: boolean;
}

export interface Filter<T> {
  key: string;
  head: string;
  // values are what the filter finds in a row.
  values: (row: T) => string | string[];
  name?: (value: string) => string;
  kind?: Kind;
  // always lists these choices, even if no row has them.
  options?: string[];
}

export interface View {
  get: (key: string) => string;
  set: (changes: Record<string, string>) => void;
}

// order reads the view's "sort": a column's key, with a hyphen for the other
// way around.
export function order(view: View, fallback: string): { key: string; down: boolean } {
  const s = view.get('sort') || fallback;
  return s.startsWith('-') ? { key: s.slice(1), down: true } : { key: s, down: false };
}

const list = (v: string | string[]) => (Array.isArray(v) ? v : [v]);

export interface Shown<T> {
  rows: T[];
  // all are the matching rows of every page.
  all: T[];
  matching: number;
  page: number;
  pages: number;
}

export interface Rules<T> {
  columns: Column<T>[];
  filters?: Filter<T>[];
  words?: (row: T) => (string | undefined)[];
  sort: string;
  // last says that a row comes after the others, however they are sorted.
  last?: (row: T) => boolean;
}

// choose applies a view to rows that are all here.
export function choose<T>(rows: T[], rules: Rules<T>, view: View, size: number): Shown<T> {
  const words = view.get('q').toLowerCase().split(/\s+/).filter(Boolean);
  const active = (rules.filters ?? []).filter((f) => view.get(f.key) !== '');
  const found = rows.filter((r) => {
    if (active.some((f) => !list(f.values(r)).includes(view.get(f.key)))) return false;
    if (words.length === 0) return true;
    const all = (rules.words?.(r) ?? []).join('\n').toLowerCase();
    return words.every((w) => all.includes(w));
  });
  const by = order(view, rules.sort);
  const column = rules.columns.find((c) => c.key === by.key && c.sort) ?? rules.columns.find((c) => c.sort);
  if (column?.sort) {
    const value = column.sort;
    const keyed = found.map((r, i) => ({ r, i, v: value(r) }));
    keyed.sort((a, b) => compare(column.kind ?? 'text', a.v, b.v, by.down) || a.i - b.i);
    found.splice(0, found.length, ...keyed.map((k) => k.r));
  }
  if (rules.last) {
    const last = rules.last;
    found.splice(0, found.length, ...found.filter((r) => !last(r)), ...found.filter(last));
  }
  const pages = Math.max(1, Math.ceil(found.length / size));
  const page = Math.min(pages, Math.max(1, Math.floor(Number(view.get('page'))) || 1));
  return { rows: found.slice((page - 1) * size, page * size), all: found, matching: found.length, page, pages };
}

// choices are what there is to choose from in a filter.
export function choices<T>(rows: T[], f: Filter<T>, chosen: string): string[] {
  const seen = new Set<string>(f.options);
  for (const r of rows) for (const v of list(f.values(r))) if (v !== '') seen.add(v);
  if (chosen) seen.add(chosen);
  const name = f.name ?? ((v) => v);
  return [...seen].sort((a, b) => compare(f.kind ?? 'text', name(a), name(b), false));
}
