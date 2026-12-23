'use client';

import { useState } from 'react';
import { ApiError, type Setting, type TestResult } from '@/lib/api';
import { count, personText } from '@/lib/format';
import { effectNote, limitNote, limitProblem, within } from '@/lib/limits';
import { patternProblem, problem as fitProblem, rangeText, show } from '@/lib/values';
import { DurationField, HoursField, NetworkList, SizeField, TestButton, type FieldProps } from './SettingInputs';
import { ErrorText } from './ui';

export type Changes = Record<string, string | null>;

// valueProblem says why a value cannot be saved, or ''. The service checks
// again.
const valueProblem = (s: Setting, value: string) => fitProblem(s, value) || limitProblem(s, value);

// limits says what a value may be, without the patterns that it must fit:
// those are named only when a value does not fit.
export function limits(s: Setting): string {
  return s.type === 'int' ? rangeText(s) : '';
}

const sources = {
  machine: ['This machine', 'bg-brand-100 text-brand-800 dark:bg-brand-950 dark:text-brand-200'],
  draft: ['Not saved', 'bg-busy-bg text-busy'],
  limited: ['Limited by the profile', 'bg-busy-bg text-busy'],
  profile: ['Profile', 'bg-sunk text-text'],
  release: ['Release default', 'bg-sunk text-muted'],
  none: ['No value', 'bg-bad-bg text-bad'],
} as const;

// SettingsForm shows a machine's settings, where each value comes from, and
// edits those that the person may change. A value that is not set for the
// machine comes from the profile or the release.
export function SettingsForm({
  settings,
  onSave,
  onTest,
  pending,
  error,
}: {
  settings: Setting[];
  onSave: (changes: Changes, done: () => void) => void;
  onTest?: (name: string, value: string) => Promise<TestResult>;
  pending: boolean;
  error: Error | null;
}) {
  const [draft, setDraft] = useState<Changes>({});
  // What was typed that cannot be stored, by setting.
  const [typed, setTyped] = useState<Record<string, string>>({});
  // Starting over gives every field a new start too.
  const [round, setRound] = useState(0);
  const put = (s: Setting, value: string | null) =>
    setDraft((d) => {
      const next = { ...d, [s.name]: value };
      if (value === s.own || (value === (s.own ?? s.inherited) && s.own === null)) delete next[s.name];
      return next;
    });
  const reset = () => {
    setDraft({});
    setTyped({});
    setRound((r) => r + 1);
  };
  const problems = error instanceof ApiError ? error.problems : [];
  const changed = Object.keys(draft);
  const blocked = settings.filter((s) => {
    if (typed[s.name]) return true;
    const v = s.name in draft ? draft[s.name] : null;
    return v !== null && v !== undefined && s.type !== undefined && valueProblem(s, v) !== '';
  });
  // An owner may remove a value of their own that they may no longer set.
  const changeable = (s: Setting) => s.editable || (!!s.removable && s.own !== null);
  const mine = settings.filter(changeable);
  const others = settings.filter((s) => !changeable(s));
  const row = (s: Setting) => (
    <Row
      key={`${s.name}.${round}`}
      s={s}
      draft={draft}
      typed={typed[s.name] ?? ''}
      served={problems.find((p) => p.variable === s.name)?.reason}
      pending={pending}
      put={put}
      onTyped={(why) => setTyped((t) => ({ ...t, [s.name]: why }))}
      onTest={onTest}
    />
  );
  return (
    <form
      noValidate
      onSubmit={(e) => {
        e.preventDefault();
        if (blocked.length === 0) onSave(draft, reset);
      }}
    >
      <div className="divide-y divide-line">{mine.map(row)}</div>
      {others.length > 0 && (
        <details className="border-t border-line" open={mine.length === 0 || others.some((s) => s.problem)}>
          <summary className="min-h-10 cursor-pointer py-3 font-medium text-strong">Only staff can change these ({others.length})</summary>
          <div className="divide-y divide-line">{others.map(row)}</div>
        </details>
      )}
      {mine.length > 0 && (
        <div
          className={`space-y-2 border-t border-line pt-4 ${changed.length > 0 ? 'sticky bottom-0 z-10 -mx-4 bg-card px-4 pb-4 shadow-[0_-4px_8px_-6px_rgb(0_0_0/0.3)] sm:-mx-5 sm:px-5' : ''}`}
        >
          <ErrorText error={error} />
          <div className="flex flex-wrap items-center gap-2">
            <button type="submit" disabled={changed.length === 0 || blocked.length > 0 || pending} className="btn btn-primary">
              Save
            </button>
            {(changed.length > 0 || Object.values(typed).some(Boolean)) && (
              <button type="button" disabled={pending} onClick={reset} className="btn">
                Discard changes
              </button>
            )}
            {changed.length > 0 && (
              <p role="status" className="text-sm text-muted">
                {count(changed.length, 'change')} not saved yet: {changed.join(', ')}.
              </p>
            )}
            {blocked.length > 0 && <p className="text-sm text-bad">Fix {blocked.map((s) => s.name).join(', ')} first.</p>}
          </div>
        </div>
      )}
    </form>
  );
}

function Row({
  s,
  draft,
  typed,
  served,
  pending,
  put,
  onTyped,
  onTest,
}: {
  s: Setting;
  draft: Changes;
  typed: string;
  served?: string;
  pending: boolean;
  put: (s: Setting, value: string | null) => void;
  onTyped: (why: string) => void;
  onTest?: (name: string, value: string) => Promise<TestResult>;
}) {
  // Taking the value back gives the field a new start, without what was
  // typed in it.
  const [fresh, setFresh] = useState(0);
  const inDraft = s.name in draft;
  const own = inDraft ? draft[s.name] : s.own;
  const value = own ?? s.inherited;
  const fid = `setting-${s.name}`;
  const declared = s.type !== undefined;
  const writable = s.editable && declared;
  const local = typed || (inDraft && value !== null && declared ? valueProblem(s, value) : '');
  const problem = local || served || (inDraft ? '' : (s.problem ?? ''));
  const by = s.set_by_person ? ` by ${personText(s.set_by_person, s.set_by)}` : s.set_by ? ` by ${s.set_by}` : '';
  const before = s.from === 'profile' ? "the profile's value" : 'the release default';
  const origin =
    own !== null
      ? [inDraft ? 'Not saved yet.' : `Set for this machine${by}.`, s.inherited !== null && declared ? `Without it: ${show(s, s.inherited)}, ${before}.` : '']
          .filter(Boolean)
          .join(' ')
      : [inDraft ? 'Not saved yet.' : '', s.from === 'profile' ? 'From the profile.' : s.from === 'release' ? 'The release default.' : 'No value yet.']
          .filter(Boolean)
          .join(' ');
  const effect = inDraft ? '' : effectNote(s);
  const source = sources[inDraft ? 'draft' : effect ? 'limited' : own !== null ? 'machine' : s.from || 'none'];
  const description = s.description && !/[.!?]$/.test(s.description) ? `${s.description}.` : s.description;
  // The limit matters to whoever it binds, and to staff where the owner may
  // choose.
  const limit = s.limit && (s.limit.binds ? writable : s.owner_may_set) ? limitNote(s) : '';
  const about = [description, writable ? limits(s) : '', limit, origin, s.unused].filter(Boolean).join(' ');
  const described = `${fid}-about${effect ? ` ${fid}-effect` : ''}${problem ? ` ${fid}-problem` : ''}`;
  const field: FieldProps = {
    s,
    id: fid,
    value: value ?? '',
    disabled: pending,
    described,
    invalid: !!problem,
    onValue: (v) => put(s, v),
    onProblem: onTyped,
  };
  const common = { id: fid, disabled: pending, 'aria-describedby': described, 'aria-invalid': problem ? true : undefined };
  const choices = s.type === 'bool' ? ['true', 'false'] : s.type === 'enum' ? (s.enum ?? []) : null;
  let input: React.ReactNode;
  if (!writable) {
    input = (
      <output id={fid} aria-describedby={described} className="block font-mono text-sm break-all">
        {value === null ? '(none)' : show(s, value)}
      </output>
    );
  } else if (choices) {
    input = (
      <select {...common} className="field sm:max-w-md" value={value ?? ''} onChange={(e) => put(s, e.target.value)}>
        {(value === null || !choices.includes(value)) && (
          <option value={value ?? ''} disabled>
            {value ?? 'Choose…'}
          </option>
        )}
        {choices.map((c) => (
          <option key={c} value={c} disabled={!!s.limit?.binds && !within(s.limit, c, s.name)}>
            {show(s, c)}
          </option>
        ))}
      </select>
    );
  } else if (s.kind === 'duration') {
    input = <DurationField key={fresh} {...field} />;
  } else if (s.kind === 'megabytes') {
    input = <SizeField key={fresh} {...field} />;
  } else if (s.kind === 'hours') {
    input = <HoursField key={fresh} {...field} />;
  } else if (s.kind === 'networks') {
    input = <NetworkList key={fresh} {...field} check={(list) => patternProblem(s, list.join(',')) || limitProblem(s, list.join(','))} />;
  } else if (s.type === 'expr') {
    input = (
      <textarea
        {...common}
        rows={Math.min(6, Math.max(2, Math.ceil((value ?? '').length / 70)))}
        className="field w-full font-mono text-sm"
        spellCheck={false}
        value={value ?? ''}
        onChange={(e) => put(s, e.target.value)}
      />
    );
  } else if (s.type === 'int') {
    input = (
      <input
        {...common}
        type="number"
        step={1}
        min={s.min}
        max={s.max}
        className="field w-40 font-mono text-sm"
        value={value ?? ''}
        onChange={(e) => put(s, e.target.value)}
      />
    );
  } else {
    input = (
      <input
        {...common}
        type="text"
        className="field font-mono text-sm sm:max-w-md"
        autoComplete="off"
        autoCapitalize="off"
        spellCheck={false}
        value={value ?? ''}
        onChange={(e) => put(s, e.target.value)}
      />
    );
  }
  return (
    <div className="py-4 first:pt-1">
      <div className="mb-1 flex flex-wrap items-baseline gap-x-2 gap-y-1">
        <label id={`${fid}-label`} htmlFor={fid} className="font-mono text-sm font-semibold break-all text-strong">
          {s.name}
        </label>
        <span className={`rounded-sm px-1.5 text-xs font-semibold ${source[1]}`}>{source[0]}</span>
      </div>
      {input}
      {writable && onTest && (s.kind === 'pool' || s.kind === 'broker') && (
        <TestButton s={s} value={value ?? ''} disabled={pending || !!problem} onTest={onTest} />
      )}
      {effect && (
        <p id={`${fid}-effect`} className="mt-1 text-sm font-medium break-words text-busy">
          {effect}
        </p>
      )}
      {problem && (
        <p id={`${fid}-problem`} className="mt-1 text-sm font-medium break-words text-bad">
          {problem}
        </p>
      )}
      <p id={`${fid}-about`} className="mt-1 text-sm break-words text-muted">
        {about}
      </p>
      {(s.editable || s.removable) && own !== null && (
        <button
          type="button"
          disabled={pending}
          onClick={() => {
            put(s, null);
            onTyped('');
            setFresh((n) => n + 1);
          }}
          className="link mt-1 min-h-8 text-sm"
        >
          {s.inherited === null || !declared || !s.editable ? `Remove the value of ${s.name}` : `Use ${before}`}
        </button>
      )}
    </div>
  );
}
