import Link from 'next/link';
import { Page } from '@/components/ui';

export default function NotFound() {
  return (
    <Page title="Page not found">
      <p>
        Go to{' '}
        <Link href="/" prefetch={false} className="link">
          your machines
        </Link>
        .
      </p>
    </Page>
  );
}
