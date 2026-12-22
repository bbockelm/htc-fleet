import { Ago, Card, ErrorText, Facts } from '@/components/ui';
import { api, type Notifications } from '@/lib/api';
import { useChange } from '@/lib/hooks';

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
          <TestMessage />
        </>
      ) : (
        <p className="text-sm">Off. Staff are not told in Slack when something needs them.</p>
      )}
    </Card>
  );
}

// TestMessage sends a test message to Slack and says whether it got there.
function TestMessage() {
  const send = useChange(api.testNotification);
  const r = send.data;
  return (
    <div className="mt-4 space-y-2">
      <button type="button" className="btn" disabled={send.isPending} onClick={() => send.mutate(undefined)}>
        {send.isPending ? 'Sending…' : 'Send a test message'}
      </button>
      <div aria-live="polite">
        {r && (
          <p className={`rounded-sm p-2 text-sm break-words ${r.sent ? 'bg-good-bg text-good' : 'bg-bad-bg text-bad'}`}>
            {r.sent ? 'Sent. It should be in the channel now.' : `Not sent. ${r.problem ?? ''}`}
          </p>
        )}
        <ErrorText error={send.error} />
      </div>
    </div>
  );
}
