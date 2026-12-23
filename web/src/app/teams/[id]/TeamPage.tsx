'use client';

import { useQuery } from '@tanstack/react-query';
import Link from 'next/link';
import { useRouter } from 'next/navigation';
import { useState } from 'react';
import { ConfirmDialog } from '@/components/ConfirmDialog';
import { DataTable } from '@/components/DataTable';
import { PersonName, personWords } from '@/components/Person';
import { StaffTitle } from '@/components/StaffTitle';
import { InstitutionChoice, role } from '@/components/Teams';
import { Ago, Badge, Card, ErrorText, Facts, Loaded, Page } from '@/components/ui';
import { api, type Team, type TeamDetail, type TeamMember, type TeamRequest } from '@/lib/api';
import { count, day, personText } from '@/lib/format';
import { useChange, useSession } from '@/lib/hooks';
import type { Column } from '@/lib/table';
import { useResolvedParams } from '@/lib/useResolvedParams';
import { useView } from '@/lib/useView';

export function TeamPage() {
  const { id } = useResolvedParams<{ id: string }>('/teams/[id]');
  const team = useQuery({ queryKey: ['team', id], queryFn: () => api.team(id), enabled: id !== '' && id !== '_' });
  const staff = useSession().data?.staff ?? false;
  return (
    <Page title={team.data?.team.title ?? 'Team'} actions={team.data && role(team.data.team) && <Badge tone="idle">{role(team.data.team)}</Badge>}>
      <Loaded query={team}>{(d) => <TeamView detail={d} staff={staff} />}</Loaded>
    </Page>
  );
}

function TeamView({ detail: d, staff }: { detail: TeamDetail; staff: boolean }) {
  const t = d.team;
  return (
    <>
      <Card>
        <Facts
          rows={[
            [
              'Institution',
              t.institution ? (
                <Link key="i" href={`/institutions/${t.institution.id}`} prefetch={false} className="link">
                  {t.institution.title}
                </Link>
              ) : (
                'none'
              ),
            ],
            ['Machines counting', String(t.machines)],
            ['Visible', t.visible ? 'Yes: anyone signed in can see it' : 'Not yet: only its members and staff see it'],
          ]}
        />
        <p className="mt-3 text-sm">
          <Link href="/leaderboard" prefetch={false} className="link">
            See the leaderboard
          </Link>
        </p>
      </Card>
      {!t.member && <Ask team={t} />}
      {d.requests && <Requests team={t} requests={d.requests} />}
      {d.members && <Members team={t} members={d.members} manage={t.lead || staff} />}
      {(t.lead || staff) && <InstitutionCard detail={d} staff={staff} />}
      {t.member && <Leave team={t} members={d.members ?? []} />}
      {staff && <Staff detail={d} />}
    </>
  );
}

function Ask({ team: t }: { team: Team }) {
  const [note, setNote] = useState('');
  const ask = useChange(() => api.askTeam(t.id, note.trim()), () => setNote(''));
  const withdraw = useChange(() => api.withdrawAsk(t.id));
  if (t.asked) {
    return (
      <Card title="Asking to join">
        <p className="mb-3 text-sm">You asked to join. The team&apos;s leads decide.</p>
        <button type="button" className="btn" disabled={withdraw.isPending} onClick={() => withdraw.mutate(undefined)}>
          Withdraw the request
        </button>
        <ErrorText error={withdraw.error} />
      </Card>
    );
  }
  return (
    <Card title="Ask to join">
      <form
        className="space-y-3"
        onSubmit={(e) => {
          e.preventDefault();
          ask.mutate(undefined);
        }}
      >
        <p className="text-sm">The team&apos;s leads decide. Only the team&apos;s members and staff will see that you are in it.</p>
        <div className="max-w-xl">
          <label htmlFor="ask-note" className="mb-1 block text-sm font-medium">
            Note to the leads (optional)
          </label>
          <input id="ask-note" className="field" maxLength={200} value={note} onChange={(e) => setNote(e.target.value)} />
        </div>
        <button type="submit" className="btn btn-primary" disabled={ask.isPending}>
          Ask to join
        </button>
        <ErrorText error={ask.error} />
      </form>
    </Card>
  );
}

function Requests({ team: t, requests }: { team: Team; requests: TeamRequest[] }) {
  return (
    <Card title="Asking to join">
      {requests.length === 0 ? (
        <p className="text-sm">Nobody is asking to join.</p>
      ) : (
        <ul className="divide-y divide-line">
          {requests.map((r) => (
            <li key={r.id} className="flex flex-wrap items-start justify-between gap-3 py-3">
              <div className="min-w-0">
                <PersonName person={r.person} />
                {r.note && <p className="text-sm wrap-anywhere">{r.note}</p>}
                <p className="text-sm text-muted">
                  <Ago at={r.asked_at} />
                </p>
              </div>
              <Decide team={t} request={r} />
            </li>
          ))}
        </ul>
      )}
      <p className="mt-3 text-sm text-muted">Only the team&apos;s leads and staff see requests.</p>
    </Card>
  );
}

function Decide({ team: t, request: r }: { team: Team; request: TeamRequest }) {
  const decide = useChange((accept: boolean) => api.decideTeam(t.id, r.id, accept));
  const who = personText(r.person);
  return (
    <div className="space-y-1">
      <div className="flex gap-2">
        <button type="button" className="btn btn-primary" disabled={decide.isPending} onClick={() => decide.mutate(true)}>
          Approve <span className="sr-only">{who}</span>
        </button>
        <button type="button" className="btn" disabled={decide.isPending} onClick={() => decide.mutate(false)}>
          Decline <span className="sr-only">{who}</span>
        </button>
      </div>
      <ErrorText error={decide.error} />
    </div>
  );
}

// soleLead says whether m is the team's only lead while others are in it.
const soleLead = (members: TeamMember[], m: TeamMember) => m.lead && members.length > 1 && members.filter((x) => x.lead).length === 1;

function Members({ team: t, members, manage }: { team: Team; members: TeamMember[]; manage: boolean }) {
  const view = useView('members');
  const columns: Column<TeamMember>[] = [
    { key: 'person', head: 'Person', sort: (m) => personText(m.person), cell: (m) => <PersonName person={m.person} /> },
    { key: 'role', head: 'Role', sort: (m) => (m.lead ? 'Lead' : 'Member'), cell: (m) => (m.lead ? 'Lead' : 'Member') },
    { key: 'since', head: 'Since', kind: 'time', sort: (m) => m.since, cell: (m) => day(m.since) },
    { key: 'machines', head: 'Machines counting', kind: 'number', down: true, sort: (m) => m.machines, cell: (m) => m.machines },
    ...(manage ? [{ key: 'manage', head: 'Change', cell: (m: TeamMember) => <Manage team={t} member={m} only={soleLead(members, m)} /> }] : []),
  ];
  return (
    <Card title="Members">
      <p className="mb-3 text-sm text-muted">Only the team&apos;s members and staff see who is in it.</p>
      <DataTable
        label="Members"
        noun="members"
        rows={members}
        rowKey={(m) => String(m.id)}
        view={view}
        columns={columns}
        filters={[{ key: 'role', head: 'Role', values: (m) => (m.lead ? 'Lead' : 'Member') }]}
        words={(m) => personWords(m.person)}
        placeholder="Name"
        sort="person"
      />
    </Card>
  );
}

// Manage changes a member. The only lead of a team that others are in stays
// one until there is another.
function Manage({ team: t, member: m, only }: { team: Team; member: TeamMember; only: boolean }) {
  const [asking, setAsking] = useState(false);
  const [demoting, setDemoting] = useState(false);
  const lead = useChange(() => api.setLead(t.id, m.id, !m.lead), () => setDemoting(false));
  const remove = useChange(() => api.removeMember(t.id, m.id), () => setAsking(false));
  const who = personText(m.person);
  if (only) {
    return <p className="text-sm text-muted">The only lead. Make someone else a lead to change this.</p>;
  }
  return (
    <div className="space-y-1">
      <div className="flex flex-wrap gap-2">
        <button type="button" className="btn" disabled={lead.isPending} onClick={() => (m.lead ? setDemoting(true) : lead.mutate(undefined))}>
          {m.lead ? 'Make member' : 'Make lead'} <span className="sr-only">{who}</span>
        </button>
        <button type="button" className="btn" onClick={() => setAsking(true)}>
          Remove <span className="sr-only">{who}</span>
        </button>
      </div>
      <ErrorText error={lead.error} />
      {demoting && (
        <ConfirmDialog
          title={`Make ${who} no longer a lead of ${t.title}?`}
          confirmLabel="Make member"
          onConfirm={() => lead.mutate(undefined)}
          onClose={() => setDemoting(false)}
          pending={lead.isPending}
          error={lead.error}
        >
          <p>They can no longer let people in, remove members or ask an institution.</p>
        </ConfirmDialog>
      )}
      {asking && (
        <ConfirmDialog
          title={`Remove ${who} from ${t.title}?`}
          confirmLabel="Remove"
          onConfirm={() => remove.mutate(undefined)}
          onClose={() => setAsking(false)}
          pending={remove.isPending}
          error={remove.error}
        >
          <p>Their machines stop counting toward the team from now. What they did until now stays with the team.</p>
        </ConfirmDialog>
      )}
    </div>
  );
}

function InstitutionCard({ detail: d, staff }: { detail: TeamDetail; staff: boolean }) {
  const t = d.team;
  const ask = d.institution_request;
  const [asking, setAsking] = useState(false);
  const leave = useChange(() => api.teamInstitution(t.id, ''), () => setAsking(false));
  return (
    <Card title="Institution">
      {t.institution ? (
        <>
          <p className="mb-3 text-sm">
            {t.title} counts toward <b>{t.institution.title}</b>.
          </p>
          <button type="button" className="btn" onClick={() => setAsking(true)}>
            Leave the institution
          </button>
          {asking && (
            <ConfirmDialog
              title={`Take ${t.title} out of ${t.institution.title}?`}
              confirmLabel="Leave"
              onConfirm={() => leave.mutate(undefined)}
              onClose={() => setAsking(false)}
              pending={leave.isPending}
              error={leave.error}
            >
              <p>The team stops counting toward it from now.{!staff && ' To join again, its admins must approve.'}</p>
            </ConfirmDialog>
          )}
          {staff && <PlaceInstitution team={t} />}
        </>
      ) : (
        <>
          {ask && <Asked team={t} institution={ask.institution.title} at={ask.asked_at} />}
          {staff ? <PlaceInstitution team={t} /> : <AskInstitution team={t} />}
        </>
      )}
      <p className="mt-3 text-sm text-muted">
        {staff
          ? 'A team belongs to at most one institution. Staff put it into one, or move it, at once.'
          : 'A team belongs to at most one institution. To move, leave and ask another; its admins decide.'}
      </p>
    </Card>
  );
}

function Asked({ team: t, institution, at }: { team: Team; institution: string; at: string }) {
  const withdraw = useChange(() => api.withdrawInstitutionAsk(t.id));
  return (
    <div className="mb-4 space-y-2">
      <p className="text-sm">
        Asked to join <b>{institution}</b> <Ago at={at} />. Its admins decide. Asking another institution replaces this request.
      </p>
      <button type="button" className="btn" disabled={withdraw.isPending} onClick={() => withdraw.mutate(undefined)}>
        Withdraw the request
      </button>
      <ErrorText error={withdraw.error} />
    </div>
  );
}

function AskInstitution({ team: t }: { team: Team }) {
  const list = useQuery({ queryKey: ['institutions'], queryFn: api.institutions });
  const [inst, setInst] = useState('');
  const [note, setNote] = useState('');
  const ask = useChange(() => api.teamInstitution(t.id, inst, note.trim()), () => setNote(''));
  return (
    <Loaded query={list}>
      {(all) =>
        all.length === 0 ? (
          <p className="text-sm">There are no institutions yet. Staff create them.</p>
        ) : (
          <form
            className="flex flex-wrap items-end gap-3"
            onSubmit={(e) => {
              e.preventDefault();
              ask.mutate(undefined);
            }}
          >
            <div>
              <label htmlFor="team-inst" className="mb-1 block text-sm font-medium">
                Institution
              </label>
              <select id="team-inst" className="field" value={inst} onChange={(e) => setInst(e.target.value)}>
                <option value="">Choose one</option>
                {all.map((i) => (
                  <option key={i.id} value={i.id}>
                    {i.title}
                  </option>
                ))}
              </select>
            </div>
            <div className="min-w-60 flex-1">
              <label htmlFor="team-inst-note" className="mb-1 block text-sm font-medium">
                Note to its admins (optional)
              </label>
              <input id="team-inst-note" className="field" maxLength={200} value={note} onChange={(e) => setNote(e.target.value)} />
            </div>
            <button type="submit" className="btn btn-primary" disabled={!inst || ask.isPending}>
              Ask to join
            </button>
            <div className="w-full">
              <ErrorText error={ask.error} />
            </div>
          </form>
        )
      }
    </Loaded>
  );
}

// PlaceInstitution is for staff: it puts the team into an institution at
// once, or moves it from the one it is in.
function PlaceInstitution({ team: t }: { team: Team }) {
  const [inst, setInst] = useState('');
  const [confirming, setConfirming] = useState(false);
  const list = useQuery({ queryKey: ['institutions'], queryFn: api.institutions });
  const place = useChange(
    () => api.placeTeam(t.id, inst),
    () => {
      setInst('');
      setConfirming(false);
    },
  );
  const from = t.institution;
  const to = list.data?.find((i) => i.id === inst)?.title ?? '';
  return (
    <>
      <form
        className="mt-4 flex flex-wrap items-end gap-3"
        onSubmit={(e) => {
          e.preventDefault();
          if (from) setConfirming(true);
          else place.mutate(undefined);
        }}
      >
        <InstitutionChoice id="team-place" label={from ? 'Move to' : 'Institution'} value={inst} onChange={setInst} none="Choose one" except={from?.id} />
        <button type="submit" className="btn btn-primary" disabled={!inst || place.isPending}>
          {from ? 'Move to institution' : 'Put in institution'}
        </button>
        <div className="w-full">
          <ErrorText error={place.error} />
        </div>
      </form>
      {confirming && from && (
        <ConfirmDialog
          title={`Move ${t.title} from ${from.title} to ${to}?`}
          confirmLabel="Move"
          onConfirm={() => place.mutate(undefined)}
          onClose={() => setConfirming(false)}
          pending={place.isPending}
          error={place.error}
        >
          <p>
            From now, the team counts toward {to} and no longer toward {from.title}. What it did until now stays with {from.title}.
          </p>
        </ConfirmDialog>
      )}
    </>
  );
}

function Leave({ team: t, members }: { team: Team; members: TeamMember[] }) {
  const [asking, setAsking] = useState(false);
  // The person asking is the only lead if the team has one lead and they lead it.
  const only = t.lead && members.length > 1 && members.filter((m) => m.lead).length === 1;
  const last = members.length <= 1;
  const router = useRouter();
  const leave = useChange(
    () => api.leaveTeam(t.id),
    () => {
      setAsking(false);
      router.push('/teams');
    },
  );
  return (
    <Card title="Leave the team">
      <p className="mb-3 text-sm">Your machines stop counting toward {t.title} from now. What they did until now stays with the team.</p>
      <button type="button" className="btn" disabled={only} onClick={() => setAsking(true)}>
        Leave {t.title}
      </button>
      {only && <p className="mt-2 text-sm text-bad">You are the team&apos;s only lead. Make someone else a lead before you leave.</p>}
      {asking && (
        <ConfirmDialog
          title={`Leave ${t.title}?`}
          confirmLabel="Leave"
          onConfirm={() => leave.mutate(undefined)}
          onClose={() => setAsking(false)}
          pending={leave.isPending}
          error={leave.error}
        >
          {only && <p>You are the team&apos;s only lead. Make someone else a lead first, or the team will refuse.</p>}
          {!only && last && !t.visible && <p>Nobody else is in the team, and it is not visible yet: it will be deleted.</p>}
          {!only && !(last && !t.visible) && (
            <p>{t.visible ? 'To join again, a lead must approve.' : 'The team is not yet visible: you cannot ask to join it again until it is.'}</p>
          )}
        </ConfirmDialog>
      )}
    </Card>
  );
}

function Staff({ detail: d }: { detail: TeamDetail }) {
  const t = d.team;
  const set = useChange((visible: boolean) => api.setTeamVisible(t.id, visible));
  const same = d.lookalikes ?? [];
  const blocked = !t.visible && same.length > 0;
  return (
    <Card title="Staff">
      <div className="space-y-4">
        <div>
          <label className="flex items-start gap-3 text-sm">
            <input
              type="checkbox"
              className="mt-1"
              checked={t.visible}
              disabled={set.isPending || blocked}
              onChange={(e) => set.mutate(e.target.checked)}
            />
            <span>Visible: anyone signed in can see this team and ask to join, and it is ranked.</span>
          </label>
          {blocked && (
            <div className="mt-2 text-sm text-bad">
              <p>A visible team has a name that looks the same. Rename one of them first:</p>
              <ul className="list-disc pl-5">
                {same.map((x) => (
                  <li key={x.id}>
                    <Link href={`/teams/${x.id}`} prefetch={false} className="link">
                      {x.title}
                    </Link>
                  </li>
                ))}
              </ul>
            </div>
          )}
          <p className="mt-2 text-sm text-muted">{count(t.machines, 'machine')} count toward it.</p>
          <ErrorText error={set.error} />
        </div>
        <StaffTitle
          id="team"
          what="team"
          title={t.title}
          rename={(title) => api.renameTeam(t.id, title)}
          remove={() => api.deleteTeam(t.id)}
          after="/teams"
        >
          <p>Its members and requests go. Its machines stop counting toward it; what they did stays with it.</p>
        </StaffTitle>
      </div>
    </Card>
  );
}
