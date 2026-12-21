import type { Metadata } from 'next';

export const metadata: Metadata = {
  title: 'Leaderboard - Fleet',
  description: 'Computers lent to research computing, and the computing they gave to research, by team and by institution.',
};

export default function PublicLayout({ children }: { children: React.ReactNode }) {
  return children;
}
