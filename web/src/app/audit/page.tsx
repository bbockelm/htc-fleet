'use client';

import { AuditLog } from '@/components/AuditLog';
import { Page } from '@/components/ui';

export default function Audit() {
  return (
    <Page title="Audit log">
      <p>
        Who did what. Entries marked <em>From the machine</em> are what a machine says about itself; somebody who controls the machine can make them say
        anything.
      </p>
      <AuditLog />
    </Page>
  );
}
