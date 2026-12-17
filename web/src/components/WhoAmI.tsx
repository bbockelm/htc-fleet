'use client';

import type { Me } from '@/lib/api';
import { dateTime, day, personText, shortPrincipal } from '@/lib/format';
import type { Column, Filter } from '@/lib/table';
import { useView } from '@/lib/useView';
import { DataTable } from './DataTable';
import { Ago, Badge, Card, Facts, Notice } from './ui';

type Group = Me['groups'][number];

const counts = (g: Group) => (g.staff ? 'Staff' : g.enroll ? 'Adding machines' : 'Nothing');

const columns: Column<Group>[] = [
  {
    key: 'name',
    head: 'Group',
    sort: (g) => g.name,
    cell: (g) => (
      <span className="inline-flex flex-wrap items-center gap-2">
        <span className="font-mono break-all">{g.name}</span>
        {g.altered && <Badge tone="busy">Shown changed</Badge>}
      </span>
    ),
  },
  {
    key: 'counts',
    head: 'Counts for',
    sort: (g) => (g.staff ? 0 : g.enroll ? 1 : 2),
    ways: ['what counts first', 'what counts last'],
    cell: (g) => (g.staff || g.enroll ? <Badge tone="good">{counts(g)}</Badge> : <span className="text-muted">Nothing</span>),
  },
];

const filters: Filter<Group>[] = [{ key: 'counts', head: 'Counts for', values: counts, options: ['Staff', 'Adding machines', 'Nothing'] }];

const names = (groups: string[]) => (groups.length > 0 ? groups.map((g) => `“${g}”`).join(', ') : 'none');

function Code({ children }: { children: React.ReactNode }) {
  return <code className="rounded-sm bg-sunk px-1 font-mono text-sm break-all">{children}</code>;
}

// Why says what the person may do, and which groups decide it.
function Why({ me }: { me: Me }) {
  const staff = me.staff
    ? `Yes, as a member of ${names(me.matched_staff)}.`
    : `No. Staff are the members of ${names(me.staff_groups)}, and the identity provider did not say that you are in one.`;
  let enroll: string;
  if (me.staff) enroll = 'Yes, as staff.';
  else if (me.grant)
    enroll = `Yes, granted by ${personText(me.grant.by)} on ${day(me.grant.created_at)}${me.grant.expires_at ? `, until ${dateTime(me.grant.expires_at)}` : ''}.`;
  else if (me.may_enroll) enroll = `Yes, as a member of ${names(me.matched_enroll)}.`;
  else if (me.enroll_groups.length > 0)
    enroll = `No. The members of ${names(me.enroll_groups)} may, and the identity provider did not say that you are in one. Staff approve the machines you add.`;
  else enroll = 'No. Only staff may. Staff approve the machines you add.';
  return (
    <Facts
      rows={[
        ['Staff', staff],
        ['May add machines without approval', enroll],
      ]}
    />
  );
}

// Missing explains a groups claim that did not come.
function Missing({ me }: { me: Me }) {
  if (!me.recorded || me.staff || me.groups_from !== '') return null;
  return (
    <Notice tone="busy" title={`The identity provider sent no “${me.groups_claim}” claim.`}>
      <p>
        The service reads groups from the claim <Code>{me.groups_claim}</Code> of the userinfo response, or of the ID token if userinfo has none, so it
        found none for you. The claims that came are listed below; if one of them holds your groups, the service&rsquo;s setting{' '}
        <Code>groups_claim</Code> may need to name it.
      </p>
    </Notice>
  );
}

const from = {
  userinfo: 'They came in the userinfo response.',
  id_token: 'They came in the ID token, because the userinfo response had none.',
  '': '',
};

const idToken = {
  absent: 'The identity provider sent no ID token.',
  refused: 'The ID token was not for this service and this person, or had expired, so the service did not read it.',
  read: '',
  '': 'This session began before the service kept this. Sign out and in again to see it.',
};

// ClaimList names claims, and marks those that the service reads.
function ClaimList({ me, label, claims }: { me: Me; label: string; claims: string[] }) {
  return (
    <ul aria-label={label} className="flex flex-wrap gap-2">
      {claims.map((c) => (
        <li key={c} className="inline-flex items-center gap-1">
          <Code>{c}</Code>
          {c === me.groups_claim && <Badge tone="good">groups</Badge>}
          {c === me.identity_claim && <Badge tone="idle">identity</Badge>}
        </li>
      ))}
    </ul>
  );
}

export function WhoAmI({ me }: { me: Me }) {
  const view = useView();
  return (
    <>
      <Card title="Who the service takes you to be">
        <Facts
          rows={[
            ['Name', me.name],
            ['Email address', me.email],
            ['eduPersonPrincipalName', me.eppn],
            ['Principal', <Code key="p">{me.principal}</Code>],
            ['Short form', `id ${shortPrincipal(me.principal)}`],
            ['Identity provider', <span key="i" title={me.issuer}>{me.provider}</span>],
            ['Identified by the claim', <Code key="c">{me.identity_claim}</Code>],
          ]}
        />
      </Card>
      <Card title="What you may do">
        <div className="space-y-3">
          <Why me={me} />
          <Missing me={me} />
          <p className="text-sm text-muted">
            Groups are read when you sign in. If yours changed since, sign out and in again. Staff groups: {names(me.staff_groups)}. Groups that may add
            machines: {names(me.enroll_groups)}.
          </p>
        </div>
      </Card>
      <Card title="Groups the identity provider sent">
        {!me.recorded ? (
          <p>This session began before the service kept this. Sign out and in again to see it.</p>
        ) : me.groups.length === 0 ? (
          <p>
            {me.groups_from ? `It sent no groups in the claim “${me.groups_claim}”. ${from[me.groups_from]}` : `It sent no claim “${me.groups_claim}”.`}
          </p>
        ) : (
          <div className="space-y-3">
            <p className="text-sm text-muted">
              {from[me.groups_from]} Only you can see these. They are as they were when you signed in.
            </p>
            <DataTable
              label="Groups the identity provider sent"
              noun="groups"
              rows={me.groups}
              rowKey={(g) => g.name}
              view={view}
              columns={columns}
              filters={filters}
              words={(g) => [g.name]}
              placeholder="Group"
              sort="counts"
            />
          </div>
        )}
      </Card>
      <Card title="Claims the identity provider sent">
        {!me.recorded ? (
          <p>This session began before the service kept this. Sign out and in again to see it.</p>
        ) : (
          <div className="space-y-4">
            <p className="text-sm text-muted">Their names, not their values.</p>
            <section aria-label="In the userinfo response" className="space-y-2">
              <h3 className="font-semibold text-strong">In the userinfo response</h3>
              <ClaimList me={me} label="Claims in the userinfo response" claims={me.claims} />
            </section>
            <section aria-label="In the ID token" className="space-y-2">
              <h3 className="font-semibold text-strong">In the ID token</h3>
              {me.id_token === 'read' ? <ClaimList me={me} label="Claims in the ID token" claims={me.id_token_claims} /> : <p>{idToken[me.id_token]}</p>}
            </section>
          </div>
        )}
      </Card>
      <Card title="This session">
        <Facts
          rows={[
            ['Signed in', <span key="s">{dateTime(me.signed_in_at)} (<Ago at={me.signed_in_at} />)</span>],
            ['Ends if not used', dateTime(me.idle_ends_at)],
            ['Ends at the latest', dateTime(me.ends_at)],
            ['Version of the service', me.version],
          ]}
        />
      </Card>
    </>
  );
}
