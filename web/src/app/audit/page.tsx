'use client';

import { useInfiniteQuery } from '@tanstack/react-query';
import Link from 'next/link';
import { Card, Loaded, Page } from '@/components/ui';
import { api } from '@/lib/api';
import { dateTime } from '@/lib/format';

export default function Audit() {
  const log = useInfiniteQuery({
    queryKey: ['audit'],
    queryFn: ({ pageParam }) => api.audit(pageParam),
    initialPageParam: 0,
    getNextPageParam: (last) => (last.more ? last.entries[last.entries.length - 1].id : undefined),
  });
  return (
    <Page title="Audit log">
      <p>Who did what. Nothing here can be changed or removed.</p>
      <Loaded query={log}>
        {(d) => (
          <Card>
            <ol className="divide-y divide-line text-sm">
              {d.pages
                .flatMap((p) => p.entries)
                .map((e) => (
                  <li key={e.id} className="py-2 sm:flex sm:gap-4">
                    <time dateTime={e.at} className="block shrink-0 text-muted sm:w-44">
                      {dateTime(e.at)}
                    </time>
                    <div className="min-w-0 break-words">
                      <span title={e.principal}>{e.who}</span> {e.action}
                      {e.host && (
                        <>
                          {' '}
                          <Link href={`/machines/${e.host}`} prefetch={false} className="link">
                            {e.host}
                          </Link>
                        </>
                      )}
                      {e.detail && <p className="text-muted">{e.detail}</p>}
                    </div>
                  </li>
                ))}
            </ol>
            {log.hasNextPage && (
              <button type="button" className="btn mt-4" disabled={log.isFetchingNextPage} onClick={() => log.fetchNextPage()}>
                Show older entries
              </button>
            )}
          </Card>
        )}
      </Loaded>
    </Page>
  );
}
