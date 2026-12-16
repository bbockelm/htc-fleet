'use client';

import { useQuery } from '@tanstack/react-query';
import { useRouter } from 'next/navigation';
import { useState } from 'react';
import { Card, ErrorText, Page } from '@/components/ui';
import { api } from '@/lib/api';
import { shortKey } from '@/lib/format';
import { useChange } from '@/lib/hooks';

const maxFile = 16 * 1024;

export default function Register() {
  const router = useRouter();
  const configuration = useQuery({ queryKey: ['configuration'], queryFn: api.configuration }).data;
  const [key, setKey] = useState('');
  const [label, setLabel] = useState('');
  const [profile, setProfile] = useState<string | null>(null);
  const [fileError, setFileError] = useState<Error | null>(null);
  const chosen = profile ?? configuration?.default_profile ?? '';
  const check = useChange((text: string) => api.checkKey(text));
  const register = useChange(
    () => api.registerKey(key, label, chosen),
    (r) => router.push(`/machines/${r.machine_id}`),
  );
  const put = (text: string) => {
    setKey(text);
    setFileError(null);
    check.reset();
    register.reset();
  };
  return (
    <Page title="Register a key">
      <p>A machine whose key is registered here joins by itself, without a code.</p>
      <Card title="The machine's public key">
        <form
          className="space-y-3"
          onSubmit={(e) => {
            e.preventDefault();
            check.mutate(key);
          }}
        >
          <label htmlFor="key" className="block text-sm">
            Paste it, or choose the file. It is one long line that starts with <code>ml-dsa-87:</code>
          </label>
          <textarea id="key" value={key} onChange={(e) => put(e.target.value)} required rows={4} autoComplete="off" autoCapitalize="off" spellCheck={false} className="field font-mono text-xs break-all" />
          <input
            type="file"
            aria-label="Public key file"
            className="block w-full text-sm file:mr-3 file:min-h-10 file:rounded-sm file:border file:border-line file:bg-card file:px-3 file:text-text"
            onChange={async (e) => {
              const file = e.target.files?.[0];
              if (!file) return;
              if (file.size > maxFile) {
                put('');
                setFileError(new Error('That file is too large to be a public key.'));
                return;
              }
              put((await file.text()).trim());
            }}
          />
          <ErrorText error={fileError ?? check.error} />
          {!check.data && (
            <button type="submit" className="btn btn-primary" disabled={check.isPending}>
              Continue
            </button>
          )}
        </form>
      </Card>
      {check.data && (
        <Card title="Register it">
          <form
            className="space-y-4"
            onSubmit={(e) => {
              e.preventDefault();
              register.mutate(undefined);
            }}
          >
            <div className="text-sm">
              <p>The fingerprint starts with</p>
              <p className="my-2 font-mono text-xl font-bold tracking-wide text-strong">{shortKey(check.data.fingerprint)}</p>
              <p>Compare it with what the machine shows.</p>
            </div>
            <div>
              <label htmlFor="label" className="mb-1 block font-medium text-strong">
                Name
              </label>
              <input id="label" value={label} onChange={(e) => setLabel(e.target.value)} required maxLength={80} className="field sm:max-w-md" />
            </div>
            <div>
              <label htmlFor="profile" className="mb-1 block font-medium text-strong">
                Profile
              </label>
              <select id="profile" value={chosen} onChange={(e) => setProfile(e.target.value)} className="field sm:max-w-md">
                <option value="">none: run nothing</option>
                {configuration?.profiles?.map((p) => (
                  <option key={p.name}>{p.name}</option>
                ))}
              </select>
            </div>
            <p className="text-sm text-muted">You become the machine&rsquo;s owner.</p>
            <ErrorText error={register.error} />
            <button type="submit" className="btn btn-primary" disabled={register.isPending}>
              Register
            </button>
          </form>
        </Card>
      )}
    </Page>
  );
}
