'use client';

import { useEffect, useRef } from 'react';
import { ErrorText } from './ui';

// ConfirmDialog asks before something that is hard to undo.
export function ConfirmDialog({
  title,
  confirmLabel,
  onConfirm,
  onClose,
  pending = false,
  error,
  children,
}: {
  title: string;
  confirmLabel: string;
  onConfirm: () => void;
  onClose: () => void;
  pending?: boolean;
  error?: Error | null;
  children?: React.ReactNode;
}) {
  const ref = useRef<HTMLDialogElement>(null);
  useEffect(() => {
    ref.current?.showModal();
  }, []);
  return (
    <dialog
      ref={ref}
      aria-label={title}
      onClose={onClose}
      className="m-auto w-full max-w-lg rounded-lg border border-line bg-card p-5 text-text shadow-xl backdrop:bg-black/50"
    >
      <form
        className="space-y-4"
        onSubmit={(e) => {
          e.preventDefault();
          onConfirm();
        }}
      >
        <h2 className="text-lg font-semibold text-strong">{title}</h2>
        <div className="space-y-2 text-sm">{children}</div>
        <ErrorText error={error} />
        <div className="flex flex-wrap justify-end gap-2">
          <button type="button" onClick={() => ref.current?.close()} className="btn">
            Cancel
          </button>
          <button type="submit" disabled={pending} className="btn btn-primary">
            {confirmLabel}
          </button>
        </div>
      </form>
    </dialog>
  );
}
