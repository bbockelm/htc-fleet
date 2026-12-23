'use client';

import { useId, useState } from 'react';
import { ApiError, type Setting, type TestResult } from '@/lib/api';
import { DAY, dayNames, describeHours, hoursPresets, hoursProblem, hoursRows, hoursWithin, parseHours, rowsHours, type HoursRow } from '@/lib/hours';
import { bestUnit, ipv4Only, networkProblem, parseDuration, parseSize, showDuration, sizeUnits, splitList, type Parsed, type SizeUnit } from '@/lib/values';
import { ErrorText } from './ui';

// What every field of a setting gets: the stored value, and where to put a
// new one or say why what was typed cannot be stored.
export interface FieldProps {
  s: Setting;
  id: string;
  value: string;
  disabled: boolean;
  described: string; // ids for aria-describedby
  invalid: boolean;
  onValue: (stored: string) => void;
  onProblem: (problem: string) => void;
}

const mono = 'field font-mono text-sm';

// useTyped keeps what was typed while it cannot be stored, and shows the
// stored value again when it changes from elsewhere.
function useTyped(value: string, format: (v: string) => string) {
  const [text, setText] = useState(() => format(value));
  const [seen, setSeen] = useState(value);
  if (seen !== value) {
    setSeen(value);
    setText(format(value));
  }
  return { text, setText, stored: (v: string) => setSeen(v) };
}

function typedField(p: FieldProps, parsed: Parsed, text: string, typed: ReturnType<typeof useTyped>) {
  typed.setText(text);
  if (parsed.value === undefined) {
    p.onProblem(parsed.error);
    return;
  }
  p.onProblem('');
  typed.stored(parsed.value);
  p.onValue(parsed.value);
}

// DurationField takes a duration as Go writes one, and stores seconds.
export function DurationField(p: FieldProps) {
  const typed = useTyped(p.value, showDuration);
  return (
    <div className="flex flex-wrap items-center gap-x-3 gap-y-1">
      <input
        id={p.id}
        type="text"
        className={`${mono} w-40`}
        autoComplete="off"
        spellCheck={false}
        disabled={p.disabled}
        aria-describedby={p.described}
        aria-invalid={p.invalid || undefined}
        value={typed.text}
        onChange={(e) => typedField(p, parseDuration(e.target.value), e.target.value, typed)}
      />
      <span className="text-sm text-muted">such as 90s, 15m or 2h30m</span>
    </div>
  );
}

type HoursMode = 'always' | 'never' | 'some';

interface HoursState {
  mode: HoursMode;
  rows: HoursRow[];
  text: string; // as typed in the text
  why: string; // why it cannot be stored, or ''
}

function hoursState(value: string): HoursState {
  const c = hoursRows(value);
  return { mode: c?.mode ?? 'some', rows: c?.mode === 'some' ? c.rows : [], text: value, why: '' };
}

const someRows = (text: string) => {
  const c = hoursRows(text);
  return c?.mode === 'some' ? c.rows : [];
};

const modes: [HoursMode, string][] = [
  ['always', 'Any time'],
  ['never', 'Never'],
  ['some', 'Only at certain hours'],
];

// HoursField takes the hours of the week when the machine is lent: any time,
// never, or days and times, row by row, or as text. It shows them in a week
// and says in words what they are.
export function HoursField(p: FieldProps) {
  const [state, setState] = useState(() => hoursState(p.value));
  const [seen, setSeen] = useState(p.value);
  const [asText, setAsText] = useState(() => hoursRows(p.value) === null);
  if (seen !== p.value) {
    setSeen(p.value);
    setState(hoursState(p.value));
  }
  const limit = p.s.limit?.way === 'hours' && p.s.limit.binds ? p.s.limit.value : undefined;
  const store = (value: string, next: HoursState) => {
    setState(next);
    p.onProblem('');
    setSeen(value);
    p.onValue(value);
  };
  const choose = (mode: HoursMode, rows: HoursRow[]) => {
    const r = mode === 'always' ? { value: '' } : mode === 'never' ? { value: 'never' } : rowsHours(rows);
    if (r.value === undefined) {
      setState({ ...state, mode, rows, why: r.error });
      p.onProblem(r.error);
      return;
    }
    store(r.value, { mode, rows, text: r.value, why: '' });
  };
  const pickMode = (mode: HoursMode) => {
    // Certain hours start from the profile's, or from the first preset.
    const rows = state.rows.length > 0 || mode !== 'some' ? state.rows : someRows(limit ?? '').length > 0 ? someRows(limit ?? '') : someRows(hoursPresets[0][1]);
    choose(mode, rows);
  };
  const setRow = (i: number, row: HoursRow) => choose('some', state.rows.map((r, j) => (j === i ? row : r)));
  const typeText = (text: string) => {
    const why = hoursProblem(text);
    const c = hoursRows(text);
    if (why || !c) {
      setState({ ...state, text, why });
      p.onProblem(why);
      return;
    }
    store(text.trim(), { mode: c.mode, rows: c.mode === 'some' ? c.rows : state.rows, text, why: '' });
  };
  const reading = state.why ? '' : describeHours(p.value);
  const described = `${p.id}-reading ${p.described}`;
  return (
    <div className="space-y-3">
      <div
        id={p.id}
        role="radiogroup"
        aria-labelledby={`${p.id}-label`}
        aria-describedby={described}
        aria-invalid={p.invalid || undefined}
        className="flex flex-wrap gap-2"
      >
        {modes.map(([mode, label]) => (
          <label
            key={mode}
            className="btn cursor-pointer has-checked:border-ink-800 has-checked:bg-ink-800 has-checked:text-white has-focus-visible:outline-2 has-focus-visible:outline-brand-500 has-disabled:cursor-default has-disabled:opacity-60"
          >
            <input
              type="radio"
              name={`${p.id}-mode`}
              className="sr-only"
              disabled={p.disabled || (mode === 'always' && limit !== undefined && !hoursWithin('', limit))}
              checked={state.mode === mode}
              onChange={() => pickMode(mode)}
            />
            {label}
          </label>
        ))}
      </div>
      {state.mode === 'some' && (
        <div className="space-y-2">
          <div className="flex flex-wrap items-center gap-2 text-sm">
            <span className="text-muted">Start from:</span>
            {hoursPresets.map(([label, text]) => (
              <button key={label} type="button" className="btn min-h-8 py-1" disabled={p.disabled} onClick={() => choose('some', someRows(text))}>
                {label}
              </button>
            ))}
          </div>
          {state.rows.map((row, i) => (
            <HoursRowInput
              key={i}
              id={`${p.id}-row${i}`}
              n={i + 1}
              row={row}
              disabled={p.disabled}
              onRow={(r) => setRow(i, r)}
              onRemove={state.rows.length > 1 ? () => choose('some', state.rows.filter((_, j) => j !== i)) : undefined}
            />
          ))}
          <button
            type="button"
            className="btn"
            disabled={p.disabled}
            onClick={() => setState({ ...state, rows: [...state.rows, { days: Array<boolean>(7).fill(false), allDay: false, from: '', to: '' }] })}
          >
            Add more hours
          </button>
        </div>
      )}
      <WeekPreview value={p.value} limit={limit} stale={!!state.why} />
      <p id={`${p.id}-reading`} className="text-sm text-text">
        {reading && `${reading}.`}
      </p>
      <div>
        <button type="button" className="link min-h-8 text-sm" aria-expanded={asText} onClick={() => setAsText(!asText)}>
          {asText ? 'Hide the text' : 'Edit as text'}
        </button>
        {asText && (
          <div className="mt-1 space-y-1">
            <label htmlFor={`${p.id}-text`} className="block text-sm font-medium">
              Hours as text
            </label>
            <input
              id={`${p.id}-text`}
              type="text"
              className={`${mono} w-full sm:max-w-md`}
              placeholder="Such as Mon-Fri 18:00-08:00, Sat-Sun"
              autoComplete="off"
              autoCapitalize="off"
              spellCheck={false}
              disabled={p.disabled}
              aria-describedby={`${p.id}-syntax ${described}`}
              aria-invalid={p.invalid || undefined}
              value={state.text}
              onChange={(e) => typeText(e.target.value)}
            />
            <p id={`${p.id}-syntax`} className="text-sm text-muted">
              Days, and times unless all day, separated by commas, such as Mon-Fri 18:00-08:00, Sat-Sun. Empty is any time.
            </p>
          </div>
        )}
      </div>
    </div>
  );
}

const fullDays = ['Monday', 'Tuesday', 'Wednesday', 'Thursday', 'Friday', 'Saturday', 'Sunday'];

// HoursRowInput is one row of the hours: the days, and all day or the times
// from and to.
function HoursRowInput({ id, n, row, disabled, onRow, onRemove }: { id: string; n: number; row: HoursRow; disabled: boolean; onRow: (r: HoursRow) => void; onRemove?: () => void }) {
  const chosen = row.days.some(Boolean);
  const next = !row.allDay && row.from !== '' && row.to !== '' && row.to <= row.from;
  return (
    <fieldset className="space-y-2 rounded-sm border border-line p-3">
      <legend className="sr-only">Hours {n}</legend>
      <div className="flex flex-wrap items-center gap-x-4 gap-y-2">
        <div role="group" aria-label={`Days of hours ${n}`} className="segmented">
          {dayNames.map((d, i) => (
            <button
              key={d}
              type="button"
              title={fullDays[i]}
              aria-pressed={row.days[i]}
              disabled={disabled}
              onClick={() => onRow({ ...row, days: row.days.map((on, j) => (j === i ? !on : on)) })}
            >
              {d}
            </button>
          ))}
        </div>
        <label className="inline-flex items-center gap-2 text-sm">
          <input type="checkbox" className="size-4" checked={row.allDay} disabled={disabled} onChange={(e) => onRow({ ...row, allDay: e.target.checked })} />
          All day
        </label>
      </div>
      <div className="flex flex-wrap items-center gap-x-3 gap-y-2">
        {!row.allDay && (
          <>
            <label htmlFor={`${id}-from`} className="text-sm">
              From
            </label>
            <input
              id={`${id}-from`}
              type="time"
              className={`${mono} w-32`}
              aria-label={`From, hours ${n}`}
              disabled={disabled}
              value={row.from}
              onChange={(e) => onRow({ ...row, from: e.target.value })}
            />
            <label htmlFor={`${id}-to`} className="text-sm">
              to
            </label>
            <input
              id={`${id}-to`}
              type="time"
              className={`${mono} w-32`}
              aria-label={`To, hours ${n}`}
              aria-describedby={next ? `${id}-next` : undefined}
              disabled={disabled}
              value={row.to}
              onChange={(e) => onRow({ ...row, to: e.target.value })}
            />
            {next && (
              <span id={`${id}-next`} className="text-sm text-muted">
                the next day
              </span>
            )}
          </>
        )}
        {onRemove && (
          <button type="button" className="btn ml-auto min-h-8 py-1" aria-label={`Remove hours ${n}`} disabled={disabled} onClick={onRemove}>
            Remove
          </button>
        )}
      </div>
      {!chosen && <p className="text-sm text-muted">Choose the days. Until then, these hours are left out.</p>}
    </fieldset>
  );
}

// WeekPreview draws the hours of a value in a week, a line for each day,
// with the hours that the limit does not allow hatched. It is a picture of
// the words beside it.
function WeekPreview({ value, limit, stale }: { value: string; limit?: string; stale: boolean }) {
  const hatch = 'hatch' + useId().replace(/\W/g, '');
  const lent = parseHours(value).minutes;
  if (!lent) return null;
  const allowed = limit === undefined ? undefined : parseHours(limit).minutes;
  // What each minute is: 0 not lent, 1 lent, 2 lent but not allowed, 3 not
  // allowed.
  const kind = (i: number) => (allowed && !allowed[i] ? (lent[i] ? 2 : 3) : lent[i] ? 1 : 0);
  const fills = ['', 'fill-st-working', 'fill-st-problem', ''];
  const [width, left, top, line, gap] = [560, 40, 16, 14, 5];
  const x = (minute: number) => left + (minute / DAY) * (width - left);
  const ticks: [number, string][] = [
    [0, 'midnight'],
    [6, '6 am'],
    [12, 'noon'],
    [18, '6 pm'],
    [24, 'midnight'],
  ];
  const outside = allowed && lent.some((on, i) => on && !allowed[i]);
  return (
    <div aria-hidden="true" className={`chart max-w-xl ${stale ? 'opacity-50' : ''}`}>
      <svg viewBox={`0 0 ${width} ${top + 7 * (line + gap)}`} className="block h-auto w-full overflow-visible">
        <defs>
          <pattern id={hatch} width="5" height="5" patternUnits="userSpaceOnUse" patternTransform="rotate(45)">
            <rect width="5" height="5" className="fill-st-off-a" />
            <rect width="2" height="5" className="fill-st-off-b" />
          </pattern>
        </defs>
        {ticks.map(([h, label]) => (
          <text key={h} x={x(h * 60)} y={11} textAnchor={h === 0 ? 'start' : h === 24 ? 'end' : 'middle'} className="fill-muted text-[11px]">
            {label}
          </text>
        ))}
        {dayNames.map((d, day) => {
          const y = top + day * (line + gap);
          const segments: [number, number, number][] = [];
          for (let m = 0; m < DAY; ) {
            const k = kind(day * DAY + m);
            let end = m + 1;
            while (end < DAY && kind(day * DAY + end) === k) end++;
            if (k) segments.push([m, end, k]);
            m = end;
          }
          return (
            <g key={d}>
              <text x={0} y={y + line - 3} className="fill-muted text-[11px]">
                {d}
              </text>
              <rect x={left} y={y} width={width - left} height={line} rx={2} className="fill-sunk stroke-line" />
              {segments.map(([from, to, k]) => (
                <rect key={from} x={x(from)} y={y} width={x(to) - x(from)} height={line} className={fills[k]} fill={k === 3 ? `url(#${hatch})` : undefined} />
              ))}
              {[6, 12, 18].map((h) => (
                <line key={h} x1={x(h * 60)} x2={x(h * 60)} y1={y} y2={y + line} className="stroke-line" />
              ))}
            </g>
          );
        })}
      </svg>
      <div className="mt-1 ml-[7%] flex flex-wrap gap-x-4 gap-y-1 text-xs text-muted">
        <span className="inline-flex items-center gap-1.5">
          <span className="swatch bg-st-working" />
          Lent
        </span>
        {allowed && (
          <span className="inline-flex items-center gap-1.5">
            <span className="swatch swatch-off" />
            Not allowed by the profile
          </span>
        )}
        {outside && (
          <span className="inline-flex items-center gap-1.5">
            <span className="swatch bg-st-problem" />
            Chosen, but not allowed
          </span>
        )}
      </div>
    </div>
  );
}

// exactly is mb in unit, if it reads back as exactly mb.
function exactly(mb: number, unit: SizeUnit): string | null {
  const text = String(mb / sizeUnits[unit]);
  return parseSize(text, unit).value === String(mb) ? text : null;
}

// SizeField takes an amount in MB or GB, with steps, and stores MB.
export function SizeField(p: FieldProps) {
  const [unit, setUnit] = useState<SizeUnit>(() => (/^\d+$/.test(p.value) ? bestUnit(Number(p.value)) : 'MB'));
  const amount = (v: string) => (/^\d+$/.test(v) ? String(Number(v) / sizeUnits[unit]) : v);
  const typed = useTyped(p.value, amount);
  const per = sizeUnits[unit];
  return (
    <div className="flex flex-wrap items-center gap-2">
      <input
        id={p.id}
        type="number"
        inputMode="decimal"
        step="any"
        min={p.s.min !== undefined ? p.s.min / per : 0}
        max={p.s.max !== undefined ? p.s.max / per : undefined}
        className={`${mono} w-36`}
        disabled={p.disabled}
        aria-describedby={p.described}
        aria-invalid={p.invalid || undefined}
        value={typed.text}
        onChange={(e) => typedField(p, parseSize(e.target.value, unit), e.target.value, typed)}
      />
      <select
        aria-label={`${p.s.name} unit`}
        className="field w-24"
        disabled={p.disabled}
        value={unit}
        onChange={(e) => {
          const next = e.target.value as SizeUnit;
          setUnit(next);
          // The same amount in the other unit, exactly; what cannot be read
          // yet is read again in the unit chosen.
          const same = /^\d+$/.test(p.value) && parseSize(typed.text, unit).value === p.value ? exactly(Number(p.value), next) : null;
          if (same !== null) {
            typed.setText(same);
          } else if (parseSize(typed.text, unit).value === undefined) {
            typedField(p, parseSize(typed.text, next), typed.text, typed);
          } else {
            setUnit(unit); // no exact amount in that unit
          }
        }}
      >
        {Object.keys(sizeUnits).map((u) => (
          <option key={u}>{u}</option>
        ))}
      </select>
    </div>
  );
}

// NetworkList holds networks one at a time, and stores them separated by
// commas.
export function NetworkList(p: FieldProps & { check: (list: string[]) => string }) {
  const list = splitList(p.value);
  const v4only = ipv4Only(p.s);
  const [text, setText] = useState('');
  const [problem, setProblem] = useState('');
  const say = (why: string) => {
    setProblem(why);
    p.onProblem(why);
  };
  const add = () => {
    const items = text.split(/[\s,]+/).filter(Boolean);
    if (items.length === 0) return say('');
    const next = [...list];
    for (const item of items) {
      const why = networkProblem(item, v4only) || (next.includes(item) ? `${item} is in the list already.` : '');
      if (why) return say(why);
      next.push(item);
    }
    const why = p.check(next);
    if (why) return say(why);
    say('');
    setText('');
    p.onValue(next.join(','));
  };
  const remove = (item: string) => p.onValue(list.filter((n) => n !== item).join(','));
  return (
    <div className="space-y-2">
      {list.length > 0 ? (
        <ul aria-label={`${p.s.name}: networks`} className="flex flex-wrap gap-2">
          {list.map((n) => (
            <li key={n} className="inline-flex items-center gap-1 rounded-full border border-line bg-sunk py-0.5 pr-1 pl-3 font-mono text-sm">
              {n}
              <button
                type="button"
                aria-label={`Remove ${n}`}
                disabled={p.disabled}
                onClick={() => remove(n)}
                className="inline-grid size-7 place-items-center rounded-full text-muted hover:bg-line hover:text-strong"
              >
                <span aria-hidden="true">×</span>
              </button>
            </li>
          ))}
        </ul>
      ) : (
        <p className="text-sm text-muted">None.</p>
      )}
      <div className="flex flex-wrap gap-2">
        <input
          id={p.id}
          type="text"
          className={`${mono} w-60`}
          placeholder="Such as 10.1.0.0/16"
          autoComplete="off"
          spellCheck={false}
          disabled={p.disabled}
          aria-describedby={p.described}
          aria-invalid={p.invalid || !!problem || undefined}
          value={text}
          onChange={(e) => {
            setText(e.target.value);
            if (problem) say('');
          }}
          onKeyDown={(e) => {
            if (e.key === 'Enter') {
              e.preventDefault();
              add();
            }
          }}
          onBlur={() => {
            if (text.trim() && !problem) add();
          }}
        />
        <button type="button" className="btn" disabled={p.disabled || text.trim() === ''} onClick={add}>
          Add
        </button>
        {v4only && <span className="self-center text-sm text-muted">IPv4 networks only.</span>}
      </div>
    </div>
  );
}

// TestButton tests a central manager or a broker from the service.
export function TestButton({ s, value, disabled, onTest }: { s: Setting; value: string; disabled: boolean; onTest: (name: string, value: string) => Promise<TestResult> }) {
  const [state, setState] = useState<{ value: string; result?: TestResult; error?: Error; busy?: boolean } | null>(null);
  // A result is about the value that was tested.
  const shown = state?.value === value ? state : null;
  return (
    <div className="mt-2 space-y-2">
      <button
        type="button"
        className="btn"
        disabled={disabled || value.trim() === '' || !!shown?.busy}
        onClick={() => {
          setState({ value, busy: true });
          onTest(s.name, value).then(
            (result) => setState({ value, result }),
            (error: Error) => {
              const why = error instanceof ApiError ? error.problems.map((p) => p.reason).join(' ') : '';
              setState({ value, error: why ? new Error(`${error.message} ${why}`) : error });
            },
          );
        }}
      >
        {shown?.busy ? 'Testing…' : 'Test'}
      </button>
      <div aria-live="polite">
        {shown?.result && (
          <div className={`rounded-sm p-3 text-sm ${shown.result.ok ? 'bg-good-bg text-good' : 'bg-bad-bg text-bad'}`}>
            <p className="font-semibold break-words">{shown.result.text}</p>
            {shown.result.steps.length > 0 && (
              <ul className="mt-1 list-disc pl-5">
                {shown.result.steps.map((st, i) => (
                  <li key={i} className="break-words">
                    {st.text}
                  </li>
                ))}
              </ul>
            )}
          </div>
        )}
        <ErrorText error={shown?.error} />
      </div>
    </div>
  );
}
