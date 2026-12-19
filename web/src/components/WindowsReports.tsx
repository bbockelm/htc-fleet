import type { Machine } from '@/lib/api';
import { count, dateTime } from '@/lib/format';
import type { Column, Filter } from '@/lib/table';
import { useView } from '@/lib/useView';
import { DataTable } from './DataTable';

type Report = Machine['distress'][number];

const columns: Column<Report>[] = [
  { key: 'at', head: 'Time', kind: 'time', down: true, sort: (r) => r.at, cell: (r) => <time dateTime={r.at} className="text-muted md:whitespace-nowrap">{dateTime(r.at)}</time> },
  { key: 'problem', head: 'Problem', sort: (r) => r.problem, cell: (r) => <span className="wrap-anywhere">{r.problem}</span> },
  {
    key: 'log',
    head: 'Log',
    cell: (r) =>
      r.log.length > 0 && (
        <details>
          <summary className="min-h-8 cursor-pointer">{count(r.log.length, 'line')}</summary>
          <pre className="max-h-96 overflow-auto rounded-sm bg-sunk p-3 font-mono text-xs whitespace-pre-wrap wrap-anywhere" tabIndex={0}>
            {r.log.join('\n')}
          </pre>
        </details>
      ),
  },
];

const day = (r: Report) => r.at.slice(0, 10);
const reportFilters: Filter<Report>[] = [{ key: 'day', head: 'Day', values: day }];

/** What Windows reported while the machine itself did not run. */
export function WindowsReports({ reports }: { reports: Report[] }) {
  const view = useView('windows');
  return (
    <DataTable
      label="Reports from Windows"
      noun="reports"
      rows={reports}
      rowKey={(r) => r.at}
      small={10}
      view={view}
      columns={columns}
      filters={reportFilters}
      words={(r) => [r.problem, ...r.log]}
      sort="-at"
    />
  );
}
