'use client';

import { useQuery } from '@tanstack/react-query';
import Link from 'next/link';
import { useRouter } from 'next/navigation';
import { MachineTeamChoice } from '@/components/MachineTeam';
import { CreateTeam, TeamTable } from '@/components/Teams';
import { Card, Loaded, Page } from '@/components/ui';
import { api } from '@/lib/api';
import { useSession } from '@/lib/hooks';

export default function Teams() {
  const teams = useQuery({ queryKey: ['teams'], queryFn: api.teams });
  const machines = useQuery({ queryKey: ['machines'], queryFn: api.myMachines });
  const router = useRouter();
  const staff = useSession().data?.staff ?? false;
  return (
    <Page title="Teams">
      <Loaded query={teams}>
        {(all) => {
          const mine = all.filter((t) => t.member);
          return (
            <>
              <Card title="Your teams">
                {mine.length > 0 ? <TeamTable teams={mine} label="Your teams" prefix="mine" /> : <p className="text-sm">You are in no team yet.</p>}
              </Card>
              <Card title="What your machines count toward">
                <p className="mb-3 text-sm text-muted">
                  Each machine counts toward one of your teams, or none. A change applies from now; earlier hours stay with the team they counted toward. You can
                  change a machine&apos;s team once every 7 days.
                </p>
                <Loaded query={machines}>
                  {(ms) =>
                    ms.filter((m) => m.state.key !== 'revoked').length === 0 ? (
                      <p className="text-sm">You have no machines.</p>
                    ) : (
                      <ul className="divide-y divide-line">
                        {ms
                          .filter((m) => m.state.key !== 'revoked')
                          .map((m) => (
                            <li key={m.id} className="grid gap-2 py-3 sm:grid-cols-[minmax(0,16rem)_1fr] sm:items-start">
                              <Link href={`/machines/${m.id}`} prefetch={false} className="link font-semibold wrap-anywhere">
                                {m.label || m.hostname || m.id}
                              </Link>
                              <MachineTeamChoice machine={m.id} label={m.label || m.hostname || m.id} staff={staff} />
                            </li>
                          ))}
                      </ul>
                    )
                  }
                </Loaded>
              </Card>
              <Card title="Create a team">
                <CreateTeam onCreated={(t) => router.push(`/teams/${t.id}`)} />
              </Card>
              <Card title="All teams">
                {all.length > 0 ? <TeamTable teams={all} label="All teams" prefix="all" /> : <p className="text-sm">No team is visible yet.</p>}
              </Card>
            </>
          );
        }}
      </Loaded>
    </Page>
  );
}
