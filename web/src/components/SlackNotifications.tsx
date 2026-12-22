import { Ago, Card, Facts } from '@/components/ui';
import type { Notifications } from '@/lib/api';

// SlackNotifications says whether staff are told in Slack, and how the last
// messages went.
export function SlackNotifications({ n }: { n: Notifications }) {
  const failedLast = !!n.failed_at && (!n.sent_at || Date.parse(n.failed_at) > Date.parse(n.sent_at));
  return (
    <Card title="Slack notifications">
      {n.on ? (
        <>
          <p className="mb-2 text-sm">Staff are told in Slack when something needs them, with a link to the page.</p>
          <Facts
            rows={[
              ['Last sent', <Ago key="s" at={n.sent_at} />],
              [
                'Last failure',
                n.failed_at && (
                  <span key="f" className={failedLast ? 'text-bad' : undefined}>
                    <Ago at={n.failed_at} />
                    {n.problem && `: ${n.problem}`}
                  </span>
                ),
              ],
            ]}
          />
        </>
      ) : (
        <p className="text-sm">Off. Staff are not told in Slack when something needs them.</p>
      )}
    </Card>
  );
}
