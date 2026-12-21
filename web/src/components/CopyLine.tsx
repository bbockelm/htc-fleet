'use client';

import { useState } from 'react';
import type { Step } from '@/lib/install';

// CopyLine is one command to paste into a terminal, with a Copy button. With
// scroll, a long command scrolls within a few lines.
export function CopyLine({ text, label = 'Copy', scroll = false }: { text: string; label?: string; scroll?: boolean }) {
  const [copied, setCopied] = useState<'idle' | 'ok' | 'failed'>('idle');
  return (
    <div className="flex flex-wrap items-start gap-2">
      <pre
        className={`min-w-0 flex-1 basis-60 rounded-sm border border-line bg-sunk px-3 py-2 font-mono text-sm break-all whitespace-pre-wrap ${scroll ? 'max-h-32 overflow-y-auto' : ''}`}
        tabIndex={scroll ? 0 : undefined}
      >
        {text}
      </pre>
      <button
        type="button"
        onClick={async () => {
          try {
            await navigator.clipboard.writeText(text);
            setCopied('ok');
            setTimeout(() => setCopied('idle'), 2000);
          } catch {
            setCopied('failed');
          }
        }}
        className="btn"
      >
        {copied === 'ok' ? 'Copied' : copied === 'failed' ? 'Copy failed' : label}
      </button>
    </div>
  );
}

// Steps are numbered steps, each with its commands.
export function Steps({ steps }: { steps: Step[] }) {
  return (
    <ol className="list-decimal space-y-3 pl-5">
      {steps.map((s) => (
        <li key={s.what} className="space-y-1">
          <p>{s.what}</p>
          <CopyLine text={s.command} />
        </li>
      ))}
    </ol>
  );
}
