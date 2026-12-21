'use client';

import { useEffect, useId, useLayoutEffect, useRef, useState } from 'react';
import type { ActivityBucket, ActivityMark, ActivitySpan, ActivityState, MarkKind } from '@/lib/api';
import {
  day,
  hourRange,
  hours,
  length,
  markColor,
  markGlyphs,
  markKinds,
  markNames,
  markText,
  percent,
  sentence,
  states,
  sum,
  ticks,
  timeTicks,
  when,
} from '@/lib/activity';
import { count, number } from '@/lib/format';

type Names = Record<ActivityState, string>;

// The classes are written out, so that the stylesheet has them.
const backgrounds: Record<ActivityState, string> = {
  working: 'bg-st-working',
  ready: 'bg-st-ready',
  owner: 'bg-st-owner',
  paused: 'bg-st-paused',
  updating: 'bg-st-updating',
  problem: 'bg-st-problem',
  off: 'swatch-off',
};
const fills: Record<Exclude<ActivityState, 'off'>, string> = {
  working: 'fill-st-working',
  ready: 'fill-st-ready',
  owner: 'fill-st-owner',
  paused: 'fill-st-paused',
  updating: 'fill-st-updating',
  problem: 'fill-st-problem',
};
const markTones = { problem: 'fill-st-problem text-st-problem', muted: 'fill-muted text-muted', updating: 'fill-st-updating text-st-updating' };
const markTone = (k: MarkKind) => markTones[markColor(k)];

// MarkGlyph is a mark's sign, in its colour, as above the timeline.
export function MarkGlyph({ kind }: { kind: MarkKind }) {
  return (
    <span aria-hidden="true" className={`mr-1.5 inline-block w-4 text-center ${markTone(kind)}`}>
      {markGlyphs[kind]}
    </span>
  );
}

export function Swatch({ state }: { state: ActivityState }) {
  return <span aria-hidden="true" className={`swatch ${backgrounds[state]}`} />;
}

const list = 'mt-2 flex flex-wrap gap-x-4 gap-y-1 text-[0.8125rem]';

// Legend names the colours, and the marks if a chart has them.
export function Legend({ names, marks }: { names: Names; marks?: boolean }) {
  return (
    <ul aria-label="Legend" className={list}>
      {states.map((s) => (
        <li key={s} className="inline-flex items-center gap-1.5">
          <Swatch state={s} />
          {names[s]}
        </li>
      ))}
      {marks && (
        <>
          {markKinds
            .filter((k) => k !== 'pause' && k !== 'resume' && k !== 'agent_rollback')
            .map((k) => (
              <li key={k} className="inline-flex items-center gap-1.5">
                <span aria-hidden="true" className={markTone(k)}>
                  {markGlyphs[k]}
                </span>
                {markNames[k]}
              </li>
            ))}
          <li className="inline-flex items-center gap-1.5 text-muted">
            <span aria-hidden="true">
              {markGlyphs.pause} {markGlyphs.resume}
            </span>
            Paused, resumed
          </li>
        </>
      )}
    </ul>
  );
}

// LegendToggles is a legend that shows or hides each state.
export function LegendToggles({ names, hidden, onChange }: { names: Names; hidden: ActivityState[]; onChange: (hidden: ActivityState[]) => void }) {
  return (
    <ul aria-label="States: choose which to show" className={list}>
      {states.map((s) => {
        const off = hidden.includes(s);
        return (
          <li key={s}>
            <button
              type="button"
              aria-pressed={!off}
              className={`inline-flex min-h-7 items-center gap-1.5 rounded-sm px-1 hover:bg-sunk ${off ? 'text-muted line-through' : ''}`}
              onClick={() => onChange(off ? hidden.filter((h) => h !== s) : [...hidden, s])}
            >
              <span className={off ? 'inline-flex opacity-30' : 'inline-flex'}>
                <Swatch state={s} />
              </span>
              {names[s]}
            </button>
          </li>
        );
      })}
    </ul>
  );
}

// Hatch is the pattern of a machine that is off, which colour alone would not
// tell from paused. Each chart has its own.
function Hatch({ id }: { id: string }) {
  return (
    <defs>
      <pattern id={id} width="5" height="5" patternUnits="userSpaceOnUse" patternTransform="rotate(45)">
        <rect width="5" height="5" className="fill-st-off-a" />
        <rect width="2" height="5" className="fill-st-off-b" />
      </pattern>
    </defs>
  );
}

// Not every character of an id may be in an address.
const useHatch = () => 'hatch' + useId().replace(/\W/g, '');

// Rect is a stretch of a state.
function Rect({ state, hatch, ...at }: { state: ActivityState; hatch: string; x: number; y: number; width: number; height: number }) {
  return state === 'off' ? <rect {...at} fill={`url(#${hatch})`} /> : <rect {...at} className={fills[state]} />;
}

// useWidth measures an element, so that a chart's text keeps its size.
function useWidth() {
  const ref = useRef<HTMLDivElement>(null);
  const [width, setWidth] = useState(900);
  useEffect(() => {
    const e = ref.current;
    if (!e || typeof ResizeObserver === 'undefined') return;
    const seen = new ResizeObserver(([entry]) => setWidth((w) => Math.round(entry.contentRect.width) || w));
    seen.observe(e);
    return () => seen.disconnect();
  }, []);
  return [ref, width] as const;
}

// Tip is next to the pointer, or under what has the keyboard's focus.
function Tip({ x, y, children }: { x: number; y: number; children: React.ReactNode }) {
  const ref = useRef<HTMLDivElement>(null);
  // Set by script: the page's policy allows no style attributes.
  useLayoutEffect(() => {
    const e = ref.current;
    if (!e) return;
    e.style.left = `${Math.max(8, Math.min(x + 14, window.innerWidth - e.offsetWidth - 8))}px`;
    e.style.top = `${Math.max(8, Math.min(y + 14, window.innerHeight - e.offsetHeight - 8))}px`;
    e.style.visibility = 'visible';
  }, [x, y, children]);
  return (
    <div
      ref={ref}
      aria-hidden="true"
      className="invisible pointer-events-none fixed z-50 max-w-88 min-w-48 rounded-md border border-line bg-card px-2.5 py-2 text-left text-[0.8125rem] font-normal whitespace-normal text-text shadow-lg"
    >
      {children}
    </div>
  );
}

const TipTitle = ({ children }: { children: React.ReactNode }) => <p className="mb-1 flex items-center gap-1.5 font-semibold text-strong">{children}</p>;

function TipRow({ name, value, dim }: { name: React.ReactNode; value: React.ReactNode; dim?: boolean }) {
  return (
    <p className={`flex items-center justify-between gap-3 ${dim ? 'opacity-55' : ''}`}>
      <span className="inline-flex items-center gap-1.5">{name}</span>
      <span className="font-semibold tabular-nums">{value}</span>
    </p>
  );
}

// Item is something in a chart that the pointer or the keyboard is on. x is
// where it is, and text what it says to a screen reader.
interface Item {
  x: number;
  text: string;
  tip: React.ReactNode;
}

// Explorer is a chart that the arrow keys move through, one thing at a time,
// as a slider does. draw gets the thing that the keyboard is on.
function Explorer({
  label,
  items,
  width,
  box,
  height,
  find,
  children,
}: {
  label: string;
  items: Item[];
  width: number;
  box: React.RefObject<HTMLDivElement | null>;
  height: number;
  // find is the item at a place in the chart, if there is one.
  find: (x: number, y: number) => number;
  children: (on: number | null) => React.ReactNode;
}) {
  // The last item is the latest.
  const [at, setAt] = useState<number | null>(null);
  const [tip, setTip] = useState<{ i: number; x: number; y: number; key: boolean } | null>(null);
  const last = items.length - 1;
  const i = Math.min(at ?? last, last);
  const show = (n: number) => {
    const r = box.current?.getBoundingClientRect();
    setAt(n);
    if (r && items[n]) setTip({ i: n, x: r.left + (items[n].x * r.width) / width, y: r.top + height, key: true });
  };
  const point = (e: React.PointerEvent) => {
    const r = box.current?.getBoundingClientRect();
    if (!r || r.width === 0) return;
    const n = find(((e.clientX - r.left) * width) / r.width, e.clientY - r.top);
    setTip(n < 0 ? null : { i: n, x: e.clientX, y: e.clientY, key: false });
  };
  const steps: Record<string, number> = { ArrowLeft: i - 1, ArrowDown: i - 1, ArrowRight: i + 1, ArrowUp: i + 1, PageDown: i - 10, PageUp: i + 10, Home: 0, End: last };
  return (
    <div
      ref={box}
      role="slider"
      tabIndex={0}
      aria-label={label}
      aria-valuemin={1}
      aria-valuemax={items.length}
      aria-valuenow={i + 1}
      aria-valuetext={items[i]?.text}
      className="chart relative touch-pan-y rounded-sm"
      onFocus={(e) => {
        if (e.currentTarget.matches(':focus-visible')) show(i);
      }}
      onBlur={() => setTip(null)}
      onKeyDown={(e) => {
        if (e.key === 'Escape') setTip(null);
        const to = steps[e.key];
        if (to === undefined || e.ctrlKey || e.metaKey || e.altKey) return;
        e.preventDefault();
        show(Math.max(0, Math.min(last, to)));
      }}
      onPointerMove={point}
      onPointerDown={point}
      onPointerLeave={() => setTip(null)}
    >
      <svg aria-hidden="true" viewBox={`0 0 ${width} ${height}`} className="block h-auto w-full overflow-visible">
        {children(tip?.key ? tip.i : null)}
      </svg>
      {tip && items[tip.i] && (
        <Tip x={tip.x} y={tip.y}>
          {items[tip.i].tip}
        </Tip>
      )}
    </div>
  );
}

const axisText = 'fill-muted text-[11px]';

// Axis has the time under a chart, with lines up to lines.
function Axis({ from, to, x, y, right, lines }: { from: number; to: number; x: (t: number) => number; y: number; right: number; lines?: number }) {
  const shown: { at: number; text: string; px: number; room: boolean }[] = [];
  let last = -Infinity;
  for (const t of timeTicks(from, to)) {
    const px = x(t.at);
    const room = px - last > 72 && px < right - (lines === undefined ? 95 : 60);
    if (room) last = px;
    shown.push({ ...t, px, room });
  }
  return (
    <g>
      {shown.map(({ at, text, px, room }) => {
        return (
          <g key={at}>
            <line x1={px} x2={px} y1={lines ?? y} y2={y + 6} className="stroke-line" />
            {room && (
              <text x={px + 3} y={y + 16} className={axisText}>
                {text}
              </text>
            )}
          </g>
        );
      })}
    </g>
  );
}

// placed keeps marks that are close in time apart.
function placed(marks: ActivityMark[], x: (t: number) => number, right: number): { m: ActivityMark; x: number }[] {
  const out: { m: ActivityMark; x: number }[] = [];
  for (const m of marks) out.push({ m, x: Math.max(x(Date.parse(m.at)), (out.at(-1)?.x ?? -99) + 11) });
  for (let i = out.length - 1, most = right; i >= 0 && out[i].x > most; i--, most -= 11) out[i].x = most;
  return out;
}

function Marks({ at, y }: { at: { m: ActivityMark; x: number }[]; y: number }) {
  return (
    <g>
      {at.map(({ m, x }, i) => (
        <g key={i}>
          <text x={x} y={14} textAnchor="middle" className={`text-xs ${markTone(m.kind)}`}>
            {markGlyphs[m.kind]}
          </text>
          <line x1={x} x2={x} y1={17} y2={y} className="stroke-line" />
        </g>
      ))}
    </g>
  );
}

const markItem = ({ m, x }: { m: ActivityMark; x: number }): Item & { at: number } => ({
  at: Date.parse(m.at),
  x,
  text: `${markNames[m.kind]}, ${when(m.at)}: ${markText(m)}`,
  tip: (
    <>
      <TipTitle>{markNames[m.kind]}</TipTitle>
      <p>{when(m.at)}</p>
      <p className="wrap-anywhere">{markText(m)}</p>
    </>
  ),
});

// nearest is the mark under the pointer.
function nearest(marks: { x: number }[], x: number): number {
  let best = -1;
  marks.forEach((m, i) => {
    if (Math.abs(m.x - x) < 8 && (best < 0 || Math.abs(m.x - x) < Math.abs(marks[best].x - x))) best = i;
  });
  return best;
}

// Timeline is one lane, coloured by what a machine was doing.
export function Timeline({ label, spans, marks, from, to, names }: { label: string; spans: ActivitySpan[]; marks: ActivityMark[]; from: string; to: string; names: Names }) {
  const [box, width] = useWidth();
  const hatch = useHatch();
  const [a, b] = [Date.parse(from), Date.parse(to)];
  const [top, high] = [24, 34];
  const x = (t: number) => ((Math.max(t, a) - a) / (b - a)) * width;
  const at = placed(marks, x, width - 4);
  const lane = spans.map((s, i): Item & { at: number } => {
    const [start, end] = [Date.parse(s.start), Date.parse(s.end)];
    const until = i === spans.length - 1 ? 'now' : when(s.end);
    const long = length(end - start);
    return {
      at: start,
      x: (x(start) + x(end)) / 2,
      text: [`${names[s.state]}: ${when(s.start)} to ${until}, ${long}`, sentence(s.why)].filter(Boolean).join('. '),
      tip: (
        <>
          <TipTitle>
            <Swatch state={s.state} />
            {names[s.state]}
          </TipTitle>
          <TipRow name="From" value={when(s.start)} />
          <TipRow name="To" value={until} />
          <TipRow name="For" value={long} />
          {s.why && <p className="mt-1 border-t border-line pt-1 wrap-anywhere text-muted">{sentence(s.why)}</p>}
        </>
      ),
    };
  });
  const marked = at.map(markItem);
  const items = [...lane, ...marked].sort((p, q) => p.at - q.at);
  const focused = (on: number | null) => (on === null ? -1 : lane.indexOf(items[on]));
  return (
    <Explorer
      label={label}
      items={items}
      box={box}
      width={width}
      height={top + high + 22}
      find={(px, py) => {
        if (py < top) {
          const m = nearest(at, px);
          return m < 0 ? -1 : items.indexOf(marked[m]);
        }
        if (py > top + high) return -1;
        const t = a + (px / width) * (b - a);
        const n = spans.findLastIndex((s) => Date.parse(s.start) <= t);
        return n < 0 ? -1 : items.indexOf(lane[n]);
      }}
    >
      {(on) => {
        const f = spans[focused(on)];
        return (
          <>
            <Hatch id={hatch} />
            {spans.map((s) => (
              <Rect key={s.start} state={s.state} hatch={hatch} x={x(Date.parse(s.start))} y={top} width={Math.max(x(Date.parse(s.end)) - x(Date.parse(s.start)), 0.75)} height={high} />
            ))}
            {f && (
              <rect
                x={x(Date.parse(f.start))}
                y={top}
                width={Math.max(x(Date.parse(f.end)) - x(Date.parse(f.start)), 2)}
                height={high}
                fill="none"
                className="stroke-strong"
                strokeWidth={2}
              />
            )}
            <Axis from={a} to={b} x={x} y={top + high} right={width} />
            <text x={width} y={top + high + 16} textAnchor="end" className={axisText}>
              Now
            </text>
            <Marks at={at} y={top} />
          </>
        );
      }}
    </Explorer>
  );
}

// Column stacks the time in each state. It starts at y and goes up.
function Column({ b, x, y, width, height, full, hidden = [], hatch }: { b: ActivityBucket; x: number; y: number; width: number; height: number; full: number; hidden?: ActivityState[]; hatch: string }) {
  const parts: { s: ActivityState; top: number; h: number }[] = [];
  let top = y;
  for (const s of states) {
    const part = hidden.includes(s) ? 0 : (b.states[s] ?? 0);
    if (part <= 0) continue;
    const h = Math.min((height * part) / full, height);
    top -= h;
    parts.push({ s, top, h });
  }
  return (
    <>
      {parts.map(({ s, top, h }) => (
        <Rect key={s} state={s} hatch={hatch} x={x} y={top} width={width} height={h} />
      ))}
    </>
  );
}

const did = (b: ActivityBucket, gpus: boolean) =>
  `${gpus ? `${hours(b.gpu_s, 1)} GPU-hours, ` : ''}${hours(b.cpu_core_s)} core-hours, ${count(b.jobs_done, 'job')} finished`;

// HourBars has a bar for each hour, as high as there are machines, with the
// time they spent in each state.
export function HourBars({
  label,
  buckets,
  marks,
  machines,
  gpus,
  hidden,
  names,
}: {
  label: string;
  buckets: ActivityBucket[];
  marks: ActivityMark[];
  machines: number;
  gpus: boolean;
  hidden: ActivityState[];
  names: Names;
}) {
  const [box, width] = useWidth();
  const hatch = useHatch();
  const [top, high, left] = [22, 170, 12 + 7 * number(machines).length];
  const first = Date.parse(buckets[0].start);
  const step = (width - left) / buckets.length;
  const gap = step > 3 ? 1 : 0;
  const x = (t: number) => left + ((t - first) / 3600e3) * step;
  const full = machines * 3600;
  const at = placed(marks, (t) => x(Math.floor((t - first) / 3600e3) * 3600e3 + first) + step / 2, width - 4);
  const bars = buckets.map((b, i): Item & { at: number } => ({
    at: Date.parse(b.start),
    x: left + (i + 0.5) * step,
    text: `${hourRange(b.start)}: ${
      states
        .filter((s) => (b.states[s] ?? 0) > 0 && !hidden.includes(s))
        .map((s) => `${names[s]} ${hours(b.states[s], 1)} hours, ${percent(b.states[s] ?? 0, full)}`)
        .join('; ') || 'nothing'
    }. ${did(b, gpus)}`,
    tip: (
      <>
        <TipTitle>{`${hourRange(b.start)} · ${count(machines, 'machine')}`}</TipTitle>
        {states
          .filter((s) => (b.states[s] ?? 0) > 0)
          .map((s) => (
            <TipRow
              key={s}
              dim={hidden.includes(s)}
              name={
                <>
                  <Swatch state={s} />
                  {names[s]}
                  {hidden.includes(s) && ' (hidden)'}
                </>
              }
              value={`${hours(b.states[s], 1)} h · ${percent(b.states[s] ?? 0, full)}`}
            />
          ))}
        <p className="mt-1 border-t border-line pt-1 text-muted">{did(b, gpus)}</p>
      </>
    ),
  }));
  const marked = at.map(markItem);
  const items = [...bars, ...marked].sort((p, q) => p.at - q.at);
  return (
    <Explorer
      label={label}
      items={items}
      box={box}
      width={width}
      height={top + high + 22}
      find={(px, py) => {
        if (py < top) {
          const m = nearest(at, px);
          return m < 0 ? -1 : items.indexOf(marked[m]);
        }
        const n = Math.floor((px - left) / step);
        return py > top + high || !bars[n] ? -1 : items.indexOf(bars[n]);
      }}
    >
      {(on) => {
        const f = on === null ? -1 : bars.indexOf(items[on] as (typeof bars)[number]);
        return (
          <>
            <Hatch id={hatch} />
            {ticks(machines).map((v) => {
              const y = top + high - (high * v) / machines;
              return (
                <g key={v}>
                  <line x1={left - 4} x2={width} y1={y} y2={y} className="stroke-line" strokeDasharray={v ? '2 3' : undefined} />
                  <text x={left - 6} y={y + 4} textAnchor="end" className={axisText}>
                    {number(v)}
                  </text>
                </g>
              );
            })}
            {buckets.map((b, i) => (
              <Column key={b.start} b={b} x={left + i * step} y={top + high} width={Math.max(step - gap, 0.5)} height={high} full={full} hidden={hidden} hatch={hatch} />
            ))}
            {f >= 0 && <rect x={left + f * step - 1} y={top} width={step + 1} height={high} fill="none" className="stroke-strong" strokeWidth={2} />}
            <Axis from={first} to={first + buckets.length * 3600e3} x={x} y={top + high} right={width + 30} lines={top} />
            <Marks at={at} y={top} />
          </>
        );
      }}
    </Explorer>
  );
}

// SeriesTone is the colour of a part of a chart: the first, second… of those
// that are named, or of all the others, or of what belongs to none.
export type SeriesTone = number | 'other' | 'none';

// Series is a part of a chart, with a value for each of its hours.
export interface Series {
  key: string;
  name: string;
  tone: SeriesTone;
  total: number;
  values: number[];
}

// The classes are written out, so that the stylesheet has them.
const seriesFills = ['fill-se-1', 'fill-se-2', 'fill-se-3', 'fill-se-4', 'fill-se-5'];
const seriesBacks = ['bg-se-1', 'bg-se-2', 'bg-se-3', 'bg-se-4', 'bg-se-5'];
const toneFill = (t: SeriesTone) => (typeof t === 'number' ? seriesFills[t % seriesFills.length] : t === 'other' ? 'fill-st-paused' : 'fill-st-off-b');
const toneBack = (t: SeriesTone) => (typeof t === 'number' ? seriesBacks[t % seriesBacks.length] : t === 'other' ? 'bg-st-paused' : 'bg-st-off-b');

export function SeriesSwatch({ tone }: { tone: SeriesTone }) {
  return <span aria-hidden="true" className={`swatch ${toneBack(tone)}`} />;
}

// SeriesToggles is a legend that shows or hides each part, with its total.
export function SeriesToggles({
  label,
  series,
  hidden,
  unit,
  onChange,
}: {
  label: string;
  series: Series[];
  hidden: string[];
  unit: string;
  onChange: (hidden: string[]) => void;
}) {
  return (
    <ul aria-label={label} className={list}>
      {series.map((s) => {
        const off = hidden.includes(s.key);
        return (
          <li key={s.key}>
            <button
              type="button"
              aria-pressed={!off}
              className={`inline-flex min-h-7 items-center gap-1.5 rounded-sm px-1 hover:bg-sunk ${off ? 'text-muted line-through' : ''}`}
              onClick={() => onChange(off ? hidden.filter((h) => h !== s.key) : [...hidden, s.key])}
            >
              <span className={off ? 'inline-flex opacity-30' : 'inline-flex'}>
                <SeriesSwatch tone={s.tone} />
              </span>
              <span className="wrap-anywhere">{s.name}</span>
              <span className="text-muted tabular-nums">
                {hours(s.total * 3600)} {unit}
              </span>
            </button>
          </li>
        );
      })}
    </ul>
  );
}

// SeriesBars has a bar for each hour, as high as all its parts, stacked in
// the order of series, the first at the bottom.
export function SeriesBars({ label, starts, series, hidden, unit }: { label: string; starts: string[]; series: Series[]; hidden: string[]; unit: string }) {
  const [box, width] = useWidth();
  const shown = series.filter((s) => !hidden.includes(s.key));
  const totals = starts.map((_, i) => shown.reduce((n, s) => n + (s.values[i] ?? 0), 0));
  const most = Math.max(1, Math.ceil(Math.max(0, ...totals)));
  const [top, high, left] = [10, 170, 12 + 7 * number(most).length];
  const first = Date.parse(starts[0]);
  const step = (width - left) / Math.max(starts.length, 1);
  const gap = step > 3 ? 1 : 0;
  const x = (t: number) => left + ((t - first) / 3600e3) * step;
  const value = (v: number) => `${hours(v * 3600, 1)} ${unit}`;
  const bars = starts.map((start, i): Item => {
    const parts = series.filter((s) => (s.values[i] ?? 0) > 0);
    return {
      x: left + (i + 0.5) * step,
      text: `${hourRange(start)}: ${
        parts
          .filter((s) => !hidden.includes(s.key))
          .map((s) => `${s.name} ${value(s.values[i])}`)
          .join('; ') || 'nothing'
      }`,
      tip: (
        <>
          <TipTitle>{hourRange(start)}</TipTitle>
          {parts.length === 0 && <p className="text-muted">Nothing</p>}
          {parts.map((s) => (
            <TipRow
              key={s.key}
              dim={hidden.includes(s.key)}
              name={
                <>
                  <SeriesSwatch tone={s.tone} />
                  <span className="wrap-anywhere">{s.name}</span>
                  {hidden.includes(s.key) && ' (hidden)'}
                </>
              }
              value={value(s.values[i])}
            />
          ))}
          {parts.length > 1 && (
            <div className="mt-1 border-t border-line pt-1">
              <TipRow name="All shown" value={value(totals[i])} />
            </div>
          )}
        </>
      ),
    };
  });
  return (
    <Explorer
      label={label}
      items={bars}
      box={box}
      width={width}
      height={top + high + 22}
      find={(px, py) => {
        const n = Math.floor((px - left) / step);
        return py < top || py > top + high || !bars[n] ? -1 : n;
      }}
    >
      {(on) => (
        <>
          {ticks(most).map((v) => {
            const y = top + high - (high * v) / most;
            return (
              <g key={v}>
                <line x1={left - 4} x2={width} y1={y} y2={y} className="stroke-line" strokeDasharray={v ? '2 3' : undefined} />
                <text x={left - 6} y={y + 4} textAnchor="end" className={axisText}>
                  {number(v)}
                </text>
              </g>
            );
          })}
          {starts.map((start, i) => {
            let y = top + high;
            return (
              <g key={start}>
                {shown.map((s) => {
                  const v = s.values[i] ?? 0;
                  if (v <= 0) return null;
                  const h = Math.min((high * v) / most, high);
                  y -= h;
                  return <rect key={s.key} x={left + i * step} y={y} width={Math.max(step - gap, 0.5)} height={h} className={toneFill(s.tone)} />;
                })}
              </g>
            );
          })}
          {on !== null && <rect x={left + on * step - 1} y={top} width={step + 1} height={high} fill="none" className="stroke-strong" strokeWidth={2} />}
          <Axis from={first} to={first + starts.length * 3600e3} x={x} y={top + high} right={width + 30} lines={top} />
        </>
      )}
    </Explorer>
  );
}

// MiniDays has a column for each day of a machine, in a table.
export function MiniDays({ machine, days, gpus, names }: { machine: string; days: ActivityBucket[] | undefined; gpus: boolean; names: Names }) {
  const hatch = useHatch();
  const [tip, setTip] = useState<{ i: number; x: number; y: number } | null>(null);
  const [width, high, gap] = [112, 22, 2];
  if (!days) return <span className="inline-block h-[22px] w-28" />;
  const step = (width + gap) / Math.max(days.length, 1);
  const all = sum(days);
  const spent = states.filter((s) => (all.states[s] ?? 0) >= 1800).map((s) => `${names[s]} ${hours(all.states[s])} hours`);
  const b = tip && days[tip.i];
  return (
    <span className="chart inline-block align-middle">
      <svg
        role="img"
        aria-label={`How ${machine} spent the last 7 days: ${spent.join(', ') || 'nothing yet'}`}
        viewBox={`0 0 ${width} ${high}`}
        width={width}
        height={high}
        className="block max-w-none"
        onPointerMove={(e) => {
          const r = e.currentTarget.getBoundingClientRect();
          setTip({ i: Math.max(0, Math.min(days.length - 1, Math.floor((e.clientX - r.left) / step))), x: e.clientX, y: e.clientY });
        }}
        onPointerLeave={() => setTip(null)}
      >
        <Hatch id={hatch} />
        {days.map((d, i) => (
          <Column key={d.start} b={d} x={i * step} y={high} width={step - gap} height={high} full={24 * 3600} hatch={hatch} />
        ))}
      </svg>
      {b && (
        <Tip x={tip.x} y={tip.y}>
          <TipTitle>{day(b.start)}</TipTitle>
          {states
            .filter((s) => (b.states[s] ?? 0) > 0)
            .map((s) => (
              <TipRow
                key={s}
                name={
                  <>
                    <Swatch state={s} />
                    {names[s]}
                  </>
                }
                value={`${hours(b.states[s], 1)} h`}
              />
            ))}
          <p className="mt-1 border-t border-line pt-1 text-muted">{did(b, gpus)}</p>
        </Tip>
      )}
    </span>
  );
}

// Tiles are totals, each with its unit and a line about it.
export function Tiles({ children }: { children: React.ReactNode }) {
  return <dl className="grid grid-cols-[repeat(auto-fit,minmax(10.5rem,1fr))] gap-3">{children}</dl>;
}

export function Tile({ name, unit, about, children }: { name: string; unit?: string; about?: string; children: React.ReactNode }) {
  return (
    <div className="rounded-lg border border-line bg-card px-4 py-3">
      <dt className="text-[0.8125rem] text-muted">{name}</dt>
      <dd className="mt-0.5">
        <span className="text-[1.625rem] leading-tight font-semibold text-strong tabular-nums">
          {children}
          {unit && <span className="text-sm font-medium text-muted"> {unit}</span>}
        </span>
        {about && <span className="mt-0.5 block text-xs text-muted">{about}</span>}
      </dd>
    </div>
  );
}

// HowTo explains a chart or a table.
export function HowTo({ of, children }: { of?: string; children: React.ReactNode }) {
  return (
    <p className="text-[0.8125rem] text-muted">
      <strong className="font-semibold text-text">How to read{of && ` ${of}`}:</strong> {children}
    </p>
  );
}

// Segmented is a choice of one of a few, side by side.
export function Segmented<T extends string>({ label, value, options, onChange }: { label: string; value: T; options: [T, string][]; onChange: (v: T) => void }) {
  return (
    <div role="group" aria-label={label} className="segmented">
      {options.map(([v, text]) => (
        <button key={v} type="button" aria-pressed={v === value} onClick={() => onChange(v)}>
          {text}
        </button>
      ))}
    </div>
  );
}
