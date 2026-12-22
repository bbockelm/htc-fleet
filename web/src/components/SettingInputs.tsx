'use client';

import { useState } from 'react';
import { ApiError, type Setting, type TestResult } from '@/lib/api';
import { describeHours, hoursProblem } from '@/lib/hours';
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

// HoursField takes the hours of the week when the machine is lent, and says
// in words what they are, or what is wrong, as they are typed.
export function HoursField(p: FieldProps) {
  const typed = useTyped(p.value, (v) => v);
  const reading = hoursProblem(typed.text) ? '' : describeHours(typed.text);
  return (
    <div className="space-y-1">
      <input
        id={p.id}
        type="text"
        className={`${mono} w-full sm:max-w-md`}
        placeholder="Such as Mon-Fri 18:00-08:00, Sat-Sun"
        autoComplete="off"
        autoCapitalize="off"
        spellCheck={false}
        disabled={p.disabled}
        aria-describedby={`${p.id}-reading ${p.described}`}
        aria-invalid={p.invalid || undefined}
        value={typed.text}
        onChange={(e) => {
          const text = e.target.value;
          const why = hoursProblem(text);
          typedField(p, why ? { error: why } : { value: text.trim() }, text, typed);
        }}
      />
      <p id={`${p.id}-reading`} className="text-sm text-text">
        {reading && `${reading}.`}
      </p>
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
