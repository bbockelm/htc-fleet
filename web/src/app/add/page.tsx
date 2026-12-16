'use client';

import { useRouter } from 'next/navigation';
import { useState } from 'react';
import { CopyLine } from '@/components/CopyLine';
import { Card, Page, SignedElsewhere } from '@/components/ui';
import { useSession } from '@/lib/hooks';

const arches: Record<string, string> = { amd64: 'Intel or AMD', arm64: 'ARM' };

export default function AddMachine() {
  const session = useSession().data;
  const router = useRouter();
  const [code, setCode] = useState('');
  return (
    <Page title="Add a machine">
      <Card title="1. Install htc-zygote">
        {session?.install ? (
          <div className="space-y-3">
            <p>Run this on the machine:</p>
            <CopyLine text={session.install} />
            <p className="text-sm text-muted">
              It works on Linux with a 64-bit {(session.arches ?? []).map((a) => arches[a] ?? a).join(', or ')} processor.
            </p>
          </div>
        ) : (
          <p>Install htc-zygote on the machine from its package, and start it with this service&rsquo;s address.</p>
        )}
      </Card>
      <Card title="2. Enter the machine's code">
        <form
          className="space-y-3"
          onSubmit={(e) => {
            e.preventDefault();
            router.push('/authorize?user_code=' + encodeURIComponent(code.trim()));
          }}
        >
          <p>The machine shows a link and a code. Open the link, or enter the code here.</p>
          <label htmlFor="code" className="block font-medium text-strong">
            Code
          </label>
          <div className="flex flex-wrap gap-2">
            <input
              id="code"
              value={code}
              onChange={(e) => setCode(e.target.value)}
              required
              placeholder="BCDF-GHJK"
              autoComplete="off"
              autoCapitalize="characters"
              spellCheck={false}
              className="field max-w-52 font-mono uppercase"
            />
            <button type="submit" className="btn btn-primary">
              Continue
            </button>
          </div>
        </form>
      </Card>
      {session && !session.may_enroll && <p className="text-sm">You can ask to add a machine. Staff then approve it.</p>}
      <SignedElsewhere />
    </Page>
  );
}
