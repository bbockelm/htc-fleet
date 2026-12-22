'use client';

import type { Session } from '@/lib/api';
import { useLocalView } from '@/lib/useView';
import { PublicStats, UnitSwitch } from './PublicLeaderboard';
import { Notice } from './ui';

const reasons: Record<string, string> = {
  busy: 'There were too many sign-ins from your network. Wait a minute and try again.',
  unavailable: 'Signing in does not work at the moment. Try again later.',
  expired: 'That took too long, or was started in another browser. Try again.',
  refused: 'The sign-in was not accepted. Try again, or ask the people who run this service.',
  cancelled: 'You cancelled the sign-in.',
};

const icon = {
  away: <path d="M21 12.79A9 9 0 1 1 11.21 3 7 7 0 0 0 21 12.79z" />,
  back: (
    <>
      <circle cx="9" cy="7" r="4" />
      <path d="M2 21v-2a4 4 0 0 1 4-4h6a4 4 0 0 1 4 4v2M16 11l2 2 4-4" />
    </>
  ),
  control: (
    <>
      <circle cx="12" cy="12" r="10" />
      <path d="M10 15V9M14 15V9" />
    </>
  ),
  see: <path d="M22 12h-4l-3 9L9 3l-3 9H2" />,
};

const points: { icon: keyof typeof icon; title: string; text: string }[] = [
  {
    icon: 'away',
    title: 'It works while you’re away',
    text: 'When you leave your machine, it runs jobs from the pool, each in a container of its own, apart from your files.',
  },
  {
    icon: 'back',
    title: 'It stops when you’re back',
    text: 'When you return, the jobs make way and your machine is yours again.',
  },
  {
    icon: 'control',
    title: 'You stay in control',
    text: 'Pause it at any time, adjust its settings, or take it out of the pool.',
  },
  {
    icon: 'see',
    title: 'See what your machine runs',
    text: 'Follow what it is doing, and read its logs, from any browser.',
  },
];

// An example day: hours of the owner's use and of the pool's jobs, in turn.
const day: { hours: string; pool: boolean }[] = [
  { hours: 'col-span-8', pool: true },
  { hours: 'col-span-4', pool: false },
  { hours: 'col-span-1', pool: true },
  { hours: 'col-span-5', pool: false },
  { hours: 'col-span-6', pool: true },
];

export function SignIn({ session, returnTo, reason }: { session: Session; returnTo: string; reason?: string | null }) {
  return (
    <main className="landing min-h-screen">
      <title>Contribute your machine to an HTCondor pool - Fleet</title>
      <div className="mx-auto flex max-w-5xl flex-col items-center px-5 pt-14 pb-12 text-center sm:px-8 sm:pt-24 sm:pb-16">
        {/* eslint-disable-next-line @next/next/no-img-element -- a static export, served as it is */}
        <img src="/htcondor.svg" alt="HTCondor" width={1868} height={681} className="h-auto w-44 drop-shadow-sm sm:w-60" />
        <p className="mt-8 text-sm font-semibold tracking-[0.2em] text-link uppercase">Fleet</p>
        <h1 className="mt-3 max-w-3xl text-4xl font-bold tracking-tight text-balance text-strong sm:text-6xl">
          Contribute your machine to an <span className="text-link">HTCondor</span> pool
        </h1>
        <p className="mt-5 max-w-2xl text-lg text-balance text-muted sm:text-xl">
          Lend its idle hours to research computing, and manage it from one place.
        </p>
        {reason && reasons[reason] && (
          <div className="mt-8 w-full max-w-md">
            <Notice tone="busy">{reasons[reason]}</Notice>
          </div>
        )}
        <div className="mt-8 flex w-full flex-col items-stretch justify-center gap-3 sm:w-auto sm:flex-row sm:items-center">
          <a
            href={'/login?return_to=' + encodeURIComponent(returnTo)}
            className="btn btn-primary min-h-12 rounded-md px-10 text-base font-semibold shadow-lg shadow-brand-600/25"
          >
            Sign in
          </a>
          <a href="#how" className="btn min-h-12 rounded-md px-6 text-base">
            How it works
          </a>
        </div>
      </div>

      <section id="how" aria-labelledby="how-title" className="mx-auto max-w-5xl scroll-mt-6 px-5 pb-16 sm:px-8">
        <h2 id="how-title" className="sr-only">
          How it works
        </h2>
        <figure className="rounded-xl border border-line bg-card p-5 shadow-sm sm:p-6">
          <figcaption className="mb-4 flex flex-wrap items-baseline justify-between gap-x-6 gap-y-2 text-left">
            <span className="font-semibold text-strong">An example day</span>
            <span className="flex flex-wrap gap-x-5 gap-y-1 text-sm text-muted">
              <span className="inline-flex items-center gap-2">
                <span aria-hidden className="size-3 rounded-sm bg-ink-400" />
                You use it
              </span>
              <span className="inline-flex items-center gap-2">
                <span aria-hidden className="landing-pool size-3 rounded-sm" />
                It runs the pool’s jobs
              </span>
            </span>
          </figcaption>
          <div
            role="img"
            aria-label="Overnight, over lunch and in the evening the machine runs the pool's jobs; in the morning and afternoon its owner uses it."
            className="grid h-10 grid-cols-24 gap-1"
          >
            {day.map((d, i) => (
              <div key={i} className={`${d.hours} rounded-md ${d.pool ? 'landing-pool' : 'bg-ink-400'}`} />
            ))}
          </div>
          <div aria-hidden className="mt-2 grid grid-cols-4 text-left text-xs text-muted">
            <span>Midnight</span>
            <span>6 am</span>
            <span>Noon</span>
            <span>6 pm</span>
          </div>
        </figure>

        <ul className="mt-6 grid gap-4 text-left sm:grid-cols-2 lg:grid-cols-4">
          {points.map((p) => (
            <li key={p.title} className="rounded-xl border border-line bg-card p-5 shadow-sm">
              <svg
                aria-hidden
                viewBox="0 0 24 24"
                fill="none"
                stroke="currentColor"
                strokeWidth="2"
                strokeLinecap="round"
                strokeLinejoin="round"
                className="landing-icon size-10 rounded-lg p-2"
              >
                {icon[p.icon]}
              </svg>
              <h3 className="mt-4 font-semibold text-strong">{p.title}</h3>
              <p className="mt-2 text-sm text-muted">{p.text}</p>
            </li>
          ))}
        </ul>

        {session.public_board && <FleetStats />}

        <p className="mt-10 text-center text-xs text-muted">Version {session.version}</p>
      </section>
    </main>
  );
}

// FleetStats is what the fleet's machines gave to research, by team and by
// institution, as on the public leaderboard.
function FleetStats() {
  const view = useLocalView();
  return (
    <section aria-labelledby="fleet-title" className="mt-12 space-y-4 text-left">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <h2 id="fleet-title" className="text-2xl font-bold tracking-tight text-strong">
          What the fleet gave to research
        </h2>
        <UnitSwitch view={view} />
      </div>
      <PublicStats view={view} />
      <p className="text-sm">
        <a href="/public/leaderboard" className="link">
          The leaderboard, to share
        </a>
      </p>
    </section>
  );
}
