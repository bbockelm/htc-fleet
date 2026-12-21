import type { Metadata } from 'next';

export const metadata: Metadata = {
  title: 'Leaderboard - Fleet',
  description: 'Computers lent to research computing through CHTC’s pool, ranked by the computing they gave to research.',
};

export default function PublicLayout({ children }: { children: React.ReactNode }) {
  return children;
}
