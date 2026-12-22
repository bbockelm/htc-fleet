'use client';

import { useEffect, useRef, useState } from 'react';
import { choices, choose, order, type Column, type Rules, type View } from '@/lib/table';
import { fromLocal, number, toLocal } from '@/lib/format';

export const pageSize = 50;

interface Looks<T> {
  label: string;
  rowKey: (row: T) => string;
  // scroll keeps the rows within a fixed height, under their headings.
  scroll?: boolean;
  // wide lets a table with many columns scroll sideways.
  wide?: boolean;
  rowClass?: (row: T) => string;
}

// DataTable shows rows that are all here, sorted and filtered as the view
// says.
export function DataTable<T>({
  rows,
  view,
  noun,
  small = 1,
  placeholder,
  extra,
  actions,
  empty,
  ...rest
}: Rules<T> &
  Looks<T> & {
    rows: T[];
    view: View;
    noun: string;
    small?: number;
    placeholder?: string;
    // extra are choices that come before the filters.
    extra?: React.ReactNode;
    // actions are what may be done with the rows that match, on all pages.
    actions?: (matching: T[]) => React.ReactNode;
    // empty says what having no rows means.
    empty?: string;
  }) {
  const { columns, filters = [], words, sort, last } = rest;
  const shown = choose(rows, { columns, filters, words, sort, last }, view, pageSize);
  const picks = filters.map((f) => ({ f, options: choices(rows, f, view.get(f.key)) })).filter(({ f, options }) => options.length > 1 || view.get(f.key));
  const active = [...(words ? ['q'] : []), ...filters.map((f) => f.key)].filter((k) => view.get(k) !== '');
  const tools = rows.length > small || active.length > 0;
  return (
    <div className="space-y-3">
      {(tools || extra) && (
        <Tools label={`Filter: ${rest.label}`}>
          {tools && words && <TextFilter id={`${noun}-find`} label="Find" placeholder={placeholder} value={view.get('q')} onChange={(q) => view.set({ q })} wide />}
          {extra}
          {picks.map(({ f, options }) => (
            <Choice key={f.key} id={`${noun}-${f.key}`} label={f.head} value={view.get(f.key)} onChange={(v) => view.set({ [f.key]: v })}>
              {options.map((o) => (
                <option key={o} value={o}>
                  {f.name?.(o) ?? o}
                </option>
              ))}
            </Choice>
          ))}
          <SortChoice id={`${noun}-sort`} columns={columns} view={view} fallback={sort} />
        </Tools>
      )}
      {actions?.(shown.all)}
      {tools && <Found shown={shown.matching} all={rows.length} onClear={active.length > 0 ? () => view.set(cleared(active)) : undefined} />}
      {shown.matching === 0 ? (
        <Nothing filtered={active.length > 0} empty={empty} />
      ) : (
        <Table {...rest} rows={shown.rows} view={view} fallback={sort} />
      )}
      <Pager page={shown.page} pages={shown.pages} onPage={(p) => view.set({ page: String(p) })} />
    </div>
  );
}

export const cleared = (keys: string[]) => Object.fromEntries(keys.map((k) => [k, '']));

export function Tools({ label, children }: { label: string; children: React.ReactNode }) {
  return (
    <div role="search" aria-label={label} className="flex flex-wrap items-end gap-3">
      {children}
    </div>
  );
}

// Found says how many rows match, and offers to show all again.
export function Found({ shown, all, most = Infinity, onClear }: { shown: number; all?: number; most?: number; onClear?: () => void }) {
  const text = (n: number) => (n >= most ? `more than ${number(most)}` : number(n));
  return (
    <div className="flex min-h-10 flex-wrap items-center gap-3 text-sm">
      <p role="status" className="text-muted">
        {onClear && all !== undefined ? `${text(shown)} of ${text(all)}` : `${text(shown)} total`}
      </p>
      {onClear && (
        <button type="button" className="btn" onClick={onClear}>
          Clear filters
        </button>
      )}
    </div>
  );
}

export function Nothing({ filtered, empty = 'There is nothing here yet.' }: { filtered: boolean; empty?: string }) {
  return <p className="rounded-lg border border-line bg-card p-4 text-sm">{filtered ? 'Nothing matches these filters.' : empty}</p>;
}

// useDraft is what a field holds while a person types. It is reported once
// they pause. check turns it into a value, or null if it is not one yet.
function useDraft(value: string, onChange: (value: string) => void, show: (value: string) => string, check: (text: string) => string | null) {
  const [text, setText] = useState(() => show(value));
  const [last, setLast] = useState(value);
  const timer = useRef<ReturnType<typeof setTimeout> | undefined>(undefined);
  useEffect(() => () => clearTimeout(timer.current), []);
  if (value !== last) {
    setLast(value);
    if (value !== check(text)) setText(show(value));
  }
  const report = (t: string) => {
    clearTimeout(timer.current);
    const v = check(t);
    if (v !== null && v !== value) onChange(v);
  };
  return {
    value: text,
    onChange: (e: React.ChangeEvent<HTMLInputElement>) => {
      const t = e.target.value;
      setText(t);
      clearTimeout(timer.current);
      timer.current = setTimeout(() => report(t), 400);
    },
    onKeyDown: (e: React.KeyboardEvent) => {
      if (e.key === 'Enter') report(text);
    },
  };
}

interface Field {
  id: string;
  label: string;
  value: string;
  onChange: (value: string) => void;
}

const asIs = (v: string) => v;
const trimmed = (t: string) => t.trim();

export function TextFilter({ id, label, value, onChange, placeholder, wide }: Field & { placeholder?: string; wide?: boolean }) {
  const draft = useDraft(value, onChange, asIs, trimmed);
  return (
    <div className={wide ? 'grow basis-56' : 'grow basis-40 sm:max-w-56'}>
      <label htmlFor={id} className="mb-1 block text-sm font-medium">
        {label}
      </label>
      <input id={id} type="search" maxLength={200} autoComplete="off" autoCapitalize="off" spellCheck={false} placeholder={placeholder} className="field" {...draft} />
    </div>
  );
}

// A year that is still being typed, such as 0002, is no time yet.
const moment = (t: string) => (t !== '' && !(Number(t.slice(0, 4)) >= 2000) ? null : fromLocal(t));

// TimeFilter picks a moment in the person's time zone. Its value is in UTC.
export function TimeFilter({ id, label, value, onChange }: Field) {
  const draft = useDraft(value, onChange, toLocal, moment);
  return (
    <div className="min-w-0 grow basis-48 sm:max-w-60">
      <label htmlFor={id} className="mb-1 block text-sm font-medium">
        {label}
      </label>
      <input id={id} type="datetime-local" className="field" {...draft} />
    </div>
  );
}

export function Choice({
  id,
  label,
  value,
  onChange,
  any = 'Any',
  children,
}: Field & { any?: string; children: React.ReactNode }) {
  return (
    <div className="min-w-0 grow basis-32 sm:max-w-48">
      <label htmlFor={id} className="mb-1 block text-sm font-medium">
        {label}
      </label>
      <select id={id} value={value} onChange={(e) => onChange(e.target.value)} className="field">
        <option value="">{any}</option>
        {children}
      </select>
    </div>
  );
}

const ways = { text: ['A to Z', 'Z to A'], number: ['lowest first', 'highest first'], time: ['oldest first', 'newest first'], version: ['oldest first', 'newest first'] };

// SortChoice stands in for the column headers on a phone.
export function SortChoice<T>({ id, columns, view, fallback }: { id: string; columns: Column<T>[]; view: View; fallback: string }) {
  return (
    <div className="min-w-0 grow basis-32 md:hidden">
      <label htmlFor={id} className="mb-1 block text-sm font-medium">
        Sort by
      </label>
      <select id={id} value={view.get('sort') || fallback} onChange={(e) => view.set({ sort: e.target.value })} className="field">
        {columns
          .filter((c) => c.sort)
          .flatMap((c) => {
            const [up, down] = c.ways ?? ways[c.kind ?? 'text'];
            return [
              <option key={c.key} value={c.key}>{`${c.head}, ${up}`}</option>,
              <option key={'-' + c.key} value={'-' + c.key}>{`${c.head}, ${down}`}</option>,
            ];
          })}
      </select>
    </div>
  );
}

// Table is a table on a wide screen and a stack of cards on a phone. The
// first column names the row.
export function Table<T>({ columns, rows, view, fallback, label, rowKey, scroll, wide, rowClass }: Looks<T> & { columns: Column<T>[]; rows: T[]; view: View; fallback: string }) {
  const by = order(view, fallback);
  const pad = wide ? 'px-3' : 'px-4';
  const cellPad = wide ? 'md:px-3 md:py-2.5 md:align-middle' : 'md:px-4 md:py-3 md:align-top';
  const side = (c: Column<T>) => (c.figures ? 'text-right' : '');
  return (
    <div className={`rounded-lg border border-line bg-card ${scroll ? 'max-h-[28rem] overflow-y-auto' : ''} ${wide ? 'md:overflow-x-auto' : ''}`} tabIndex={scroll ? 0 : undefined}>
      <table aria-label={label} className="w-full text-sm">
        <thead className={`hidden border-b border-line text-left text-muted md:table-header-group ${scroll ? 'sticky top-0 z-[1] bg-card' : ''}`}>
          <tr>
            {columns.map((c) => {
              if (!c.sort) {
                return (
                  <th key={c.key} scope="col" className={`${pad} py-2 font-medium whitespace-nowrap ${side(c)}`}>
                    {c.head}
                  </th>
                );
              }
              const on = by.key === c.key;
              const down = on ? !by.down : !!c.down;
              return (
                <th key={c.key} scope="col" aria-sort={on ? (by.down ? 'descending' : 'ascending') : 'none'} className={`${pad} py-2 font-medium whitespace-nowrap ${side(c)}`}>
                  <button type="button" className="inline-flex min-h-8 items-center gap-1 hover:text-strong" onClick={() => view.set({ sort: (down ? '-' : '') + c.key })}>
                    {c.head}
                    <span aria-hidden="true" className={on ? 'text-strong' : 'opacity-40'}>
                      {on ? (by.down ? '▼' : '▲') : '↕'}
                    </span>
                  </button>
                </th>
              );
            })}
          </tr>
        </thead>
        <tbody className="divide-y divide-line">
          {rows.map((r) => (
            <tr key={rowKey(r)} className={`block px-4 py-3 md:table-row md:p-0 ${rowClass?.(r) ?? ''}`}>
              {columns.map((c, i) =>
                i === 0 ? (
                  <td key={c.key} className={`block pb-1 md:table-cell ${cellPad} ${c.figures ? 'tabular-nums md:text-right' : ''}`}>
                    {c.cell(r)}
                  </td>
                ) : (
                  <td key={c.key} className={`flex gap-2 py-0.5 md:table-cell ${cellPad} ${c.figures ? 'tabular-nums md:text-right md:whitespace-nowrap' : ''}`}>
                    <span className="w-28 shrink-0 text-muted md:hidden">{c.head}</span>
                    <div className="min-w-0 wrap-anywhere">{c.cell(r)}</div>
                  </td>
                ),
              )}
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}

export function Pager({ page, pages, onPage }: { page: number; pages: number; onPage: (page: number) => void }) {
  if (pages <= 1) return null;
  return (
    <nav aria-label="Pages" className="flex flex-wrap items-center gap-3 text-sm">
      <button type="button" className="btn" disabled={page <= 1} onClick={() => onPage(page - 1)}>
        Previous
      </button>
      <span>
        Page {number(page)} of {number(pages)}
      </span>
      <button type="button" className="btn" disabled={page >= pages} onClick={() => onPage(page + 1)}>
        Next
      </button>
    </nav>
  );
}
