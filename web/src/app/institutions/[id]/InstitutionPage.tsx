'use client';

import { useQuery } from '@tanstack/react-query';
import { useState } from 'react';
import { ConfirmDialog } from '@/components/ConfirmDialog';
import { AdminsFields, splitGroups } from '@/components/Institutions';
import { PersonName } from '@/components/Person';
import { StaffTitle } from '@/components/StaffTitle';
import { TeamLink, TeamTable } from '@/components/Teams';
import { Ago, Badge, Card, ErrorText, Loaded, Page } from '@/components/ui';
import { api, type InstitutionAsk, type InstitutionDetail, type Person, type Team } from '@/lib/api';
import { useChange, useSession } from '@/lib/hooks';
import { useResolvedParams } from '@/lib/useResolvedParams';

export function InstitutionPage() {
  const { id } = useResolvedParams<{ id: string }>('/institutions/[id]');
  const inst = useQuery({ queryKey: ['institution', id], queryFn: () => api.institution(id), enabled: id !== '' && id !== '_' });
  const staff = useSession().data?.staff ?? false;
  return (
    <Page title={inst.data?.institution.title ?? 'Institution'} actions={inst.data?.institution.admin && <Badge tone="idle">Admin</Badge>}>
      <Loaded query={inst}>{(d) => <InstitutionView detail={d} staff={staff} />}</Loaded>
    </Page>
  );
}

function InstitutionView({ detail: d, staff }: { detail: InstitutionDetail; staff: boolean }) {
  const x = d.institution;
  const manage = x.admin || staff;
  return (
    <>
      {d.requests && (
        <Card title="Teams asking to join">
          {d.requests.length === 0 ? (
            <p className="text-sm">No team is asking to join.</p>
          ) : (
            <ul className="divide-y divide-line">
              {d.requests.map((r) => (
                <li key={r.team.id} className="flex flex-wrap items-start justify-between gap-3 py-3">
                  <div className="min-w-0 text-sm">
                    <p className="font-semibold wrap-anywhere">
                      {r.team_visible ? <TeamLink team={r.team} /> : r.team.title}
                      {!r.team_visible && (
                        <span className="ml-2">
                          <Badge tone="idle">Not yet visible</Badge>
                        </span>
                      )}
                    </p>
                    <p>
                      {r.asked_by ? (
                        <>
                          Asked by <PersonName person={r.asked_by} />,{' '}
                        </>
                      ) : (
                        'Asked by its lead, '
                      )}
                      <Ago at={r.asked_at} />
                    </p>
                    {r.note && <p className="wrap-anywhere">{r.note}</p>}
                  </div>
                  <Decide institution={x.id} ask={r} />
                </li>
              ))}
            </ul>
          )}
          <p className="mt-3 text-sm text-muted">Only this institution&apos;s admins and staff see requests.</p>
        </Card>
      )}
      <Card title="Teams">
        {d.teams.length > 0 ? <TeamTable teams={d.teams} label="Teams" prefix="teams" you={false} /> : <p className="text-sm">No visible team is in it yet.</p>}
        {manage && d.teams.length > 0 && <RemoveTeam institution={x.id} teams={d.teams} />}
      </Card>
      {d.admins && <Admins institution={x.id} admins={d.admins} staff={staff} />}
      {staff && (
        <Card title="Staff">
          <StaffTitle
            id="institution"
            what="institution"
            title={x.title}
            rename={(title) => api.renameInstitution(x.id, title)}
            remove={() => api.deleteInstitution(x.id)}
            after="/institutions"
          >
            <p>Its admins and the requests to join it go. Its teams leave it; what they did stays with it.</p>
          </StaffTitle>
        </Card>
      )}
    </>
  );
}

function Decide({ institution, ask: r }: { institution: string; ask: InstitutionAsk }) {
  const decide = useChange((accept: boolean) => api.decideInstitution(institution, r.team.id, accept));
  return (
    <div className="space-y-1">
      <div className="flex gap-2">
        <button type="button" className="btn btn-primary" disabled={decide.isPending} onClick={() => decide.mutate(true)}>
          Approve <span className="sr-only">{r.team.title}</span>
        </button>
        <button type="button" className="btn" disabled={decide.isPending} onClick={() => decide.mutate(false)}>
          Decline <span className="sr-only">{r.team.title}</span>
        </button>
      </div>
      <ErrorText error={decide.error} />
    </div>
  );
}

// RemoveTeam takes a team out; its admins and staff may.
function RemoveTeam({ institution, teams }: { institution: string; teams: Team[] }) {
  const [team, setTeam] = useState('');
  const [asking, setAsking] = useState(false);
  const remove = useChange(
    () => api.removeInstitutionTeam(institution, team),
    () => {
      setAsking(false);
      setTeam('');
    },
  );
  const title = teams.find((t) => t.id === team)?.title ?? '';
  return (
    <div className="mt-4 flex flex-wrap items-end gap-3 border-t border-line pt-4">
      <div>
        <label htmlFor="inst-remove" className="mb-1 block text-sm font-medium">
          Take a team out
        </label>
        <select id="inst-remove" className="field" value={team} onChange={(e) => setTeam(e.target.value)}>
          <option value="">Choose one</option>
          {teams.map((t) => (
            <option key={t.id} value={t.id}>
              {t.title}
            </option>
          ))}
        </select>
      </div>
      <button type="button" className="btn" disabled={!team} onClick={() => setAsking(true)}>
        Take out
      </button>
      {asking && (
        <ConfirmDialog
          title={`Take ${title} out of the institution?`}
          confirmLabel="Take out"
          onConfirm={() => remove.mutate(undefined)}
          onClose={() => setAsking(false)}
          pending={remove.isPending}
          error={remove.error}
        >
          <p>Its machines stop counting toward the institution from now. What they did until now stays.</p>
        </ConfirmDialog>
      )}
    </div>
  );
}

function Admins({ institution, admins, staff }: { institution: string; admins: { people: Person[]; groups: string[] }; staff: boolean }) {
  const [editing, setEditing] = useState(false);
  return (
    <Card title="Admins">
      {editing ? (
        <EditAdmins institution={institution} admins={admins} onDone={() => setEditing(false)} />
      ) : (
        <>
          <div className="space-y-2 text-sm">
            <div>
              <p className="font-medium">People</p>
              {admins.people.length === 0 ? (
                <p className="text-muted">none</p>
              ) : (
                <ul>
                  {admins.people.map((p, i) => (
                    <li key={p.principal ?? i}>
                      <PersonName person={p} />
                    </li>
                  ))}
                </ul>
              )}
            </div>
            <div>
              <p className="font-medium">Groups</p>
              {admins.groups.length === 0 ? (
                <p className="text-muted">none</p>
              ) : (
                <ul>
                  {admins.groups.map((g) => (
                    <li key={g}>
                      <code>{g}</code>
                    </li>
                  ))}
                </ul>
              )}
            </div>
          </div>
          <p className="mt-3 text-sm text-muted">Members of a group count from their next sign-in. Only staff change the admins.</p>
          {staff && (
            <button type="button" className="btn mt-3" onClick={() => setEditing(true)}>
              Change admins
            </button>
          )}
        </>
      )}
    </Card>
  );
}

function EditAdmins({ institution, admins, onDone }: { institution: string; admins: { people: Person[]; groups: string[] }; onDone: () => void }) {
  const [people, setPeople] = useState(admins.people);
  const [groups, setGroups] = useState(admins.groups.join('\n'));
  const save = useChange(
    () =>
      api.setInstitutionAdmins(
        institution,
        people.map((p) => p.principal ?? ''),
        splitGroups(groups),
      ),
    onDone,
  );
  return (
    <form
      className="space-y-4"
      onSubmit={(e) => {
        e.preventDefault();
        save.mutate(undefined);
      }}
    >
      <AdminsFields id="inst-admins" people={people} setPeople={setPeople} groups={groups} setGroups={setGroups} />
      <div className="flex gap-2">
        <button type="submit" className="btn btn-primary" disabled={save.isPending}>
          Save
        </button>
        <button type="button" className="btn" onClick={onDone}>
          Cancel
        </button>
      </div>
      <ErrorText error={save.error} />
    </form>
  );
}
