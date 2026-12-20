// The days of machines in the fleet, asked for together: the rows that a
// table shows ask in the same moment.

import { api, type ActivityBucket } from './api';

const most = 200;
let batch: { ids: Set<string>; result: Promise<Record<string, ActivityBucket[]>> } | null = null;

export function fleetDays(id: string): Promise<ActivityBucket[]> {
  if (!batch || batch.ids.size >= most) {
    const ids = new Set<string>();
    const result = new Promise<void>((r) => setTimeout(r, 0)).then(() => {
      if (batch?.ids === ids) batch = null;
      return api.fleetDays([...ids]);
    });
    batch = { ids, result };
  }
  batch.ids.add(id);
  return batch.result.then((days) => days[id] ?? []);
}
