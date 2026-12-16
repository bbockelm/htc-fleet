'use client';

import { useState } from 'react';

// CopyLine is one command to paste into a terminal, with a Copy button.
export function CopyLine({ text, label = 'Copy' }: { text: string; label?: string }) {
  const [copied, setCopied] = useState<'idle' | 'ok' | 'failed'>('idle');
  return (
    <div className="flex flex-wrap items-start gap-2">
      <pre className="min-w-0 flex-1 basis-60 rounded-sm border border-line bg-sunk px-3 py-2 font-mono text-sm break-all whitespace-pre-wrap">{text}</pre>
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
