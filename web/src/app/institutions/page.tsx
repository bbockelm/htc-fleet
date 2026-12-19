'use client';

import { useQuery } from '@tanstack/react-query';
import { CreateInstitution, InstitutionTable } from '@/components/Institutions';
import { Card, Loaded, Page } from '@/components/ui';
import { api } from '@/lib/api';
import { useSession } from '@/lib/hooks';

export default function Institutions() {
  const list = useQuery({ queryKey: ['institutions'], queryFn: api.institutions });
  const staff = useSession().data?.staff ?? false;
  return (
    <Page title="Institutions">
      <p>A team may ask to join one institution; its admins or staff decide. An institution counts the machines of its teams.</p>
      <Loaded query={list}>{(all) => (all.length > 0 ? <InstitutionTable institutions={all} /> : <Card>There are no institutions yet.</Card>)}</Loaded>
      {staff && (
        <Card title="Create an institution">
          <CreateInstitution />
        </Card>
      )}
    </Page>
  );
}
