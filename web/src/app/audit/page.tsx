'use client';

import { AuditLog } from '@/components/AuditLog';
import { Page } from '@/components/ui';

export default function Audit() {
  return (
    <Page title="Audit log">
      <p>
        Entries marked <em>From the machine</em> are reported by the machine itself. Anyone who controls a machine controls what it reports.
      </p>
      <AuditLog />
    </Page>
  );
}
