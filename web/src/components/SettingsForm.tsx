'use client';

import { useState } from 'react';
import { ApiError, type Setting } from '@/lib/api';
import { personText } from '@/lib/format';
import { ErrorText } from './ui';

export type Changes = Record<string, string | null>;

// limits says what a value may be.
export function limits(s: Setting): string {
  if (s.type === 'int') {
    if (s.min !== undefined && s.max !== undefined) return `A whole number from ${s.min} to ${s.max}.`;
    if (s.min !== undefined) return `A whole number, at least ${s.min}.`;
    if (s.max !== undefined) return `A whole number, at most ${s.max}.`;
    return 'A whole number.';
  }
  if (s.type !== 'string') return '';
  return s.pattern ? `Must match ${s.pattern}` : 'Letters, digits and . _ : / @ , + - only.';
}

const show = (s: Setting, v: string) => (s.type === 'bool' ? (v === 'true' ? 'yes' : 'no') : v === '' ? '(empty)' : v);

// SettingsForm edits a machine's own values. A value that is not set comes
// from the profile or the release.
export function SettingsForm({
  settings,
  onSave,
  pending,
  error,
}: {
  settings: Setting[];
  onSave: (changes: Changes, done: () => void) => void;
  pending: boolean;
  error: Error | null;
}) {
  const [draft, setDraft] = useState<Changes>({});
  const put = (s: Setting, value: string | null) =>
    setDraft((d) => {
      const next = { ...d, [s.name]: value };
      if (value === s.own || (value === (s.own ?? s.inherited) && s.own === null)) delete next[s.name];
      return next;
    });
  const problems = error instanceof ApiError ? error.problems : [];
  const dirty = Object.keys(draft).length > 0;
  return (
    <form
      className="space-y-5"
      onSubmit={(e) => {
        e.preventDefault();
        onSave(draft, () => setDraft({}));
      }}
    >
      {settings.map((s) => {
        const own = s.name in draft ? draft[s.name] : s.own;
        const value = own ?? s.inherited;
        const fid = `setting-${s.name}`;
        const problem = problems.find((p) => p.variable === s.name)?.reason ?? (s.name in draft ? '' : s.problem);
        const origin =
          own !== null
            ? s.name in draft
              ? 'Changed, not saved yet.'
              : `Set for this machine${s.set_by_person ? ` by ${personText(s.set_by_person, s.set_by)}` : s.set_by ? ` by ${s.set_by}` : ''}.`
            : s.from
              ? `From the ${s.from}.`
              : 'It has no value yet.';
        const about = [s.description, s.editable ? limits(s) : '', origin, s.unused].filter(Boolean).join(' ');
        const common = {
          id: fid,
          disabled: pending,
          'aria-describedby': `${fid}-about${problem ? ` ${fid}-problem` : ''}`,
          'aria-invalid': problem ? true : undefined,
          className: 'field sm:max-w-md',
        };
        const choices = s.type === 'bool' ? ['true', 'false'] : s.type === 'enum' ? (s.enum ?? []) : null;
        return (
          <div key={s.name}>
            <label htmlFor={fid} className="mb-1 block font-medium text-strong">
              {s.name}
            </label>
            {!s.editable || s.type === undefined ? (
              <output id={fid} className="block font-mono text-sm break-all">
                {value === null ? '(none)' : show(s, value)}
              </output>
            ) : choices ? (
              <select {...common} value={value ?? ''} onChange={(e) => put(s, e.target.value)}>
                {(value === null || !choices.includes(value)) && (
                  <option value={value ?? ''} disabled>
                    {value ?? 'Choose…'}
                  </option>
                )}
                {choices.map((c) => (
                  <option key={c} value={c}>
                    {show(s, c)}
                  </option>
                ))}
              </select>
            ) : (
              <input
                {...common}
                type="text"
                inputMode={s.type === 'int' ? 'numeric' : undefined}
                autoComplete="off"
                autoCapitalize="off"
                spellCheck={false}
                value={value ?? ''}
                onChange={(e) => put(s, e.target.value)}
              />
            )}
            <p id={`${fid}-about`} className="mt-1 text-sm break-words text-muted">
              {about}
            </p>
            {problem && (
              <p id={`${fid}-problem`} className="mt-1 text-sm font-medium text-bad">
                {problem}
              </p>
            )}
            {s.editable && own !== null && (
              <button type="button" disabled={pending} onClick={() => put(s, null)} className="link mt-1 min-h-8 text-sm">
                {s.inherited === null ? `Remove the value of ${s.name}` : `Use the default, ${show(s, s.inherited)}`}
              </button>
            )}
          </div>
        );
      })}
      <ErrorText error={error} />
      {settings.some((s) => s.editable) && (
        <div className="flex flex-wrap gap-2">
          <button type="submit" disabled={!dirty || pending} className="btn btn-primary">
            Save
          </button>
          {dirty && (
            <button type="button" disabled={pending} onClick={() => setDraft({})} className="btn">
              Discard changes
            </button>
          )}
        </div>
      )}
    </form>
  );
}
