'use client';

import Link from 'next/link';
import { useState } from 'react';
import { api, type Institution, type Person } from '@/lib/api';
import { personText } from '@/lib/format';
import { useChange } from '@/lib/hooks';
import type { Column, Filter } from '@/lib/table';
import { useView } from '@/lib/useView';
import { DataTable } from './DataTable';
import { FindPerson } from './FindPerson';
import { PersonName } from './Person';
import { ErrorText } from './ui';

const columns: Column<Institution>[] = [
  {
    key: 'title',
    head: 'Institution',
    sort: (i) => i.title,
    cell: (i) => (
      <Link href={`/institutions/${i.id}`} prefetch={false} className="link font-semibold wrap-anywhere">
        {i.title}
      </Link>
    ),
  },
  { key: 'teams', head: 'Teams', kind: 'number', down: true, sort: (i) => i.teams, cell: (i) => i.teams },
  { key: 'admin', head: 'You', sort: (i) => (i.admin ? 'Admin' : ''), cell: (i) => (i.admin ? 'Admin' : '') },
];

const filters: Filter<Institution>[] = [{ key: 'admin', head: 'You', values: (i) => (i.admin ? 'Admin' : 'Not an admin') }];

export function InstitutionTable({ institutions }: { institutions: Institution[] }) {
  const view = useView();
  return (
    <DataTable
      label="Institutions"
      noun="institutions"
      rows={institutions}
      rowKey={(i) => i.id}
      view={view}
      columns={columns}
      filters={filters}
      words={(i) => [i.title]}
      placeholder="Name"
      sort="title"
    />
  );
}

// splitGroups reads groups given one to a line, or with commas between.
export const splitGroups = (text: string) => [...new Set(text.split(/[\n,]/).map((g) => g.trim()).filter(Boolean))];

// AdminsFields picks an institution's admins: people who signed in, by
// principal, and groups that the identity provider sends.
export function AdminsFields({
  id,
  people,
  setPeople,
  groups,
  setGroups,
}: {
  id: string;
  people: Person[];
  setPeople: (p: Person[]) => void;
  groups: string;
  setGroups: (g: string) => void;
}) {
  const [round, setRound] = useState(0);
  return (
    <>
      <fieldset className="space-y-3">
        <legend className="mb-1 text-sm font-medium">Admin people</legend>
        {people.length > 0 && (
          <ul className="space-y-2">
            {people.map((p) => (
              <li key={p.principal} className="flex items-start justify-between gap-3 rounded-sm border border-line p-2">
                <PersonName person={p} />
                <button type="button" className="btn" onClick={() => setPeople(people.filter((x) => x.principal !== p.principal))}>
                  Take off <span className="sr-only">{personText(p)}</span>
                </button>
              </li>
            ))}
          </ul>
        )}
        <FindPerson
          key={round}
          id={id}
          picked={null}
          onPick={(p) => {
            if (!people.some((x) => x.principal === p.principal)) setPeople([...people, p]);
            setRound(round + 1);
          }}
        />
      </fieldset>
      <div className="max-w-xl">
        <label htmlFor={`${id}-groups`} className="mb-1 block text-sm font-medium">
          Admin groups, one to a line
        </label>
        <textarea id={`${id}-groups`} className="field min-h-20 font-mono" spellCheck={false} value={groups} onChange={(e) => setGroups(e.target.value)} />
        <p className="mt-1 text-sm text-muted">
          Use only groups that CILogon&apos;s COmanage manages, so that nobody can add themselves. Members of a group count as admins from their next
          sign-in.
        </p>
      </div>
    </>
  );
}

// CreateInstitution is for staff.
export function CreateInstitution() {
  const [title, setTitle] = useState('');
  const [people, setPeople] = useState<Person[]>([]);
  const [groups, setGroups] = useState('');
  const create = useChange(
    () =>
      api.createInstitution(
        title,
        people.map((p) => p.principal ?? ''),
        splitGroups(groups),
      ),
    () => {
      setTitle('');
      setPeople([]);
      setGroups('');
    },
  );
  return (
    <form
      className="space-y-4"
      onSubmit={(e) => {
        e.preventDefault();
        create.mutate(undefined);
      }}
    >
      <div className="max-w-96">
        <label htmlFor="inst-title" className="mb-1 block text-sm font-medium">
          Name
        </label>
        <input id="inst-title" className="field" maxLength={80} value={title} onChange={(e) => setTitle(e.target.value)} />
      </div>
      <AdminsFields id="inst-new" people={people} setPeople={setPeople} groups={groups} setGroups={setGroups} />
      <button type="submit" className="btn btn-primary" disabled={!title.trim() || create.isPending}>
        Create
      </button>
      <ErrorText error={create.error} />
    </form>
  );
}
