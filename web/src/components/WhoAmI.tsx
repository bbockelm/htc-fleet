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
        {g.altered && <Badge tone="busy">Name altered for display</Badge>}
      </span>
    ),
  },
  {
    key: 'counts',
    head: 'Access',
    sort: (g) => (g.staff ? 0 : g.enroll ? 1 : 2),
    ways: ['most access first', 'least access first'],
    cell: (g) => (g.staff || g.enroll ? <Badge tone="good">{counts(g)}</Badge> : <span className="text-muted">Nothing</span>),
  },
];

const filters: Filter<Group>[] = [{ key: 'counts', head: 'Access', values: counts, options: ['Staff', 'Adding machines', 'Nothing'] }];

const names = (groups: string[]) => (groups.length > 0 ? groups.map((g) => `“${g}”`).join(', ') : 'none');

function Code({ children }: { children: React.ReactNode }) {
  return <code className="rounded-sm bg-sunk px-1 font-mono text-sm break-all">{children}</code>;
}

// Why says what the person may do, and which groups decide it.
function Why({ me }: { me: Me }) {
  const staff = me.staff
    ? `Yes, as a member of ${names(me.matched_staff)}.`
    : 'No.';
  let enroll: string;
  if (me.staff) enroll = 'Yes, as staff.';
  else if (me.grant)
    enroll = `Yes, granted by ${personText(me.grant.by)} on ${day(me.grant.created_at)}${me.grant.expires_at ? `, until ${dateTime(me.grant.expires_at)}` : ''}.`;
  else if (me.may_enroll) enroll = `Yes, as a member of ${names(me.matched_enroll)}.`;
  else enroll = 'No. Staff must approve machines you add.';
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
        Groups are read from the <Code>{me.groups_claim}</Code> claim of the userinfo response, or of the ID token if the userinfo response lacks it.
        Neither had it. The claims received are listed below. If one of them holds your groups, an administrator can set{' '}
        <Code>groups_claim</Code> to its name.
      </p>
    </Notice>
  );
}

const from = {
  userinfo: 'From the userinfo response.',
  id_token: 'From the ID token, because the userinfo response had none.',
  '': '',
};

const idToken = {
  absent: 'The identity provider sent no ID token.',
  refused: 'The ID token was ignored: it had expired, or was issued for another service or person.',
  read: '',
  '': 'This session started before this was recorded. Sign out and sign in again to see it.',
};

// ClaimList names claims, and marks those that the service reads.
function ClaimList({ me, label, claims }: { me: Me; label: string; claims: string[] }) {
  return (
    <ul aria-label={label} className="flex flex-wrap gap-2">
      {claims.map((c, i) => (
        <li key={`${i}:${c}`} className="inline-flex items-center gap-1">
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
      <Card title="Identity">
        <Facts
          rows={[
            ['Name', me.name],
            ['Email address', me.email],
            ['eduPersonPrincipalName', me.eppn],
            ['Principal', <Code key="p">{me.principal}</Code>],
            ['Short form', `id ${shortPrincipal(me.principal)}`],
            ['Identity provider', <span key="i" title={me.issuer}>{me.provider}</span>],
            ['Identity claim', <Code key="c">{me.identity_claim}</Code>],
          ]}
        />
      </Card>
      <Card title="Permissions">
        <div className="space-y-3">
          <Why me={me} />
          <Missing me={me} />
          <p className="text-sm text-muted">
            Groups are read at sign-in. If yours have changed, sign out and sign in again.
            {me.staff && ` Staff groups: ${names(me.staff_groups ?? [])}. Groups that may add machines: ${names(me.enroll_groups ?? [])}.`}
          </p>
        </div>
      </Card>
      <Card title="Groups from the identity provider">
        {!me.recorded ? (
          <p>This session started before this was recorded. Sign out and sign in again to see it.</p>
        ) : me.groups.length === 0 ? (
          <p>
            {me.groups_from ? `It sent no groups in the claim “${me.groups_claim}”. ${from[me.groups_from]}` : `It sent no claim “${me.groups_claim}”.`}
          </p>
        ) : (
          <div className="space-y-3">
            <p className="text-sm text-muted">
              {from[me.groups_from]} Only you can see these. They are from your last sign-in.
            </p>
            <DataTable
              label="Groups from the identity provider"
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
      <Card title="Claims from the identity provider">
        {!me.recorded ? (
          <p>This session started before this was recorded. Sign out and sign in again to see it.</p>
        ) : (
          <div className="space-y-4">
            <p className="text-sm text-muted">Claim names only.</p>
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
      <Card title="Session">
        <Facts
          rows={[
            ['Signed in', <span key="s">{dateTime(me.signed_in_at)} (<Ago at={me.signed_in_at} />)</span>],
            ['Ends if idle', dateTime(me.idle_ends_at)],
            ['Ends no later than', dateTime(me.ends_at)],
            ['Service version', me.version],
          ]}
        />
      </Card>
    </>
  );
}
