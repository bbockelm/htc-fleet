'use client';

import { useRouter } from 'next/navigation';
import { useState } from 'react';
import { useChange } from '@/lib/hooks';
import { ConfirmDialog } from './ConfirmDialog';
import { ErrorText } from './ui';

// StaffTitle lets staff rename a team or an institution, and delete it.
export function StaffTitle({
  id,
  what,
  title,
  rename,
  remove,
  after,
  children,
}: {
  id: string;
  what: string;
  title: string;
  rename: (title: string) => Promise<unknown>;
  remove: () => Promise<unknown>;
  // where to go once it is deleted
  after: string;
  // what deleting it does
  children: React.ReactNode;
}) {
  const [text, setText] = useState(title);
  const [asking, setAsking] = useState(false);
  const router = useRouter();
  const save = useChange(() => rename(text.trim()));
  const del = useChange(remove, () => router.push(after));
  return (
    <div className="space-y-4">
      <form
        className="flex flex-wrap items-end gap-3"
        onSubmit={(e) => {
          e.preventDefault();
          save.mutate(undefined);
        }}
      >
        <div className="min-w-60 flex-1">
          <label htmlFor={`${id}-rename`} className="mb-1 block text-sm font-medium">
            Name
          </label>
          <input id={`${id}-rename`} className="field" maxLength={80} value={text} onChange={(e) => setText(e.target.value)} />
        </div>
        <button type="submit" className="btn" disabled={!text.trim() || text.trim() === title || save.isPending}>
          Rename
        </button>
        <div className="w-full">
          <ErrorText error={save.error} />
        </div>
      </form>
      <button type="button" className="btn" onClick={() => setAsking(true)}>
        Delete the {what}
      </button>
      {asking && (
        <ConfirmDialog
          title={`Delete ${title}?`}
          confirmLabel="Delete"
          onConfirm={() => del.mutate(undefined)}
          onClose={() => setAsking(false)}
          pending={del.isPending}
          error={del.error}
        >
          {children}
        </ConfirmDialog>
      )}
    </div>
  );
}
