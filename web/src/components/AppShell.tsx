'use client';

import Link from 'next/link';
import { usePathname, useSearchParams } from 'next/navigation';
import { useState } from 'react';
import { api, type Session } from '@/lib/api';
import { useChange, useSession } from '@/lib/hooks';
import { SignIn } from './SignIn';
import { ErrorText, Loaded, Notice } from './ui';

const mine: [string, string][] = [
  ['/', 'My machines'],
  ['/leaderboard', 'Leaderboard'],
  ['/teams', 'Teams'],
  ['/institutions', 'Institutions'],
  ['/add', 'Add a machine'],
  ['/apps', 'Connected apps'],
];
const staff: [string, string][] = [
  ['/fleet', 'Fleet'],
  ['/approvals', 'Approvals'],
  ['/approvers', 'Approvers'],
  ['/lists', 'Machine lists'],
  ['/grants', 'Grants'],
  ['/register', 'Register a key'],
  ['/configuration', 'Configuration'],
  ['/audit', 'Audit log'],
];

// approving are the pages of those who approve machines for a team or
// institution, and of an institution's admins, who are not staff.
const approving = (s: Session): [string, string][] => [
  ...(s.approves ? ([['/approvals', 'Approvals']] as [string, string][]) : []),
  ...(s.admin ? ([['/approvers', 'Approvers']] as [string, string][]) : []),
];

const under = (path: string, href: string) => path === href || path.startsWith(href + '/');

// safeReturn keeps a path on this site.
function safeReturn(path: string | null): string {
  return path && /^\/(?![/\\])/.test(path) ? path : '/';
}

// isPublic says that a page is for anybody, signed in or not.
export const isPublic = (path: string) => path.startsWith('/public/');

export function AppShell({ children }: { children: React.ReactNode }) {
  const path = usePathname() ?? '/';
  // Without the menu, and without asking who this is.
  if (isPublic(path)) {
    return (
      <main id="main" className="min-h-screen">
        {children}
      </main>
    );
  }
  return <Shell path={path}>{children}</Shell>;
}

function Shell({ path, children }: { path: string; children: React.ReactNode }) {
  const session = useSession();
  const search = useSearchParams();
  return (
    <Loaded query={session}>
      {(s) => {
        if (path === '/signin' && !s.signed_in) {
          return <SignIn session={s} returnTo={safeReturn(search.get('return_to'))} reason={search.get('reason')} />;
        }
        if (!s.signed_in) {
          return <SignIn session={s} returnTo={path + (search.size > 0 ? '?' + search : '')} />;
        }
        const refused = !s.staff && staff.some(([href]) => under(path, href)) && !approving(s).some(([href]) => under(path, href));
        return (
          <Frame session={s} path={path}>
            {refused ? (
              <div className="p-4 sm:p-8">
                <Notice title="Only staff can see this page.">
                  <p>If you were just added to staff, sign out and sign in again.</p>
                </Notice>
              </div>
            ) : (
              children
            )}
          </Frame>
        );
      }}
    </Loaded>
  );
}

function Frame({ session, path, children }: { session: Session; path: string; children: React.ReactNode }) {
  const [open, setOpen] = useState(false);
  const item = ([href, label]: [string, string]) => (
    <li key={href}>
      <Link
        href={href}
        prefetch={false}
        onClick={() => setOpen(false)}
        aria-current={path === href || (href !== '/' && path.startsWith(href + '/')) ? 'page' : undefined}
        className="flex items-center justify-between rounded-sm px-3 py-2 text-ink-100 hover:bg-ink-800 aria-[current=page]:bg-brand-700 aria-[current=page]:text-white"
      >
        {label}
        {href === '/approvals' && !!session.awaiting && (
          <span className="rounded-full bg-brand-500 px-2 text-xs font-semibold text-white" aria-label={`${session.awaiting} waiting`}>
            {session.awaiting}
          </span>
        )}
      </Link>
    </li>
  );
  return (
    <div className="min-h-screen md:flex">
      <a href="#main" className="sr-only focus:not-sr-only focus:absolute focus:z-50 focus:bg-card focus:p-3">
        Skip to content
      </a>
      <header className="flex items-center justify-between bg-ink-950 px-4 py-2 text-white md:hidden">
        <span className="font-semibold">Fleet</span>
        <button type="button" aria-expanded={open} aria-controls="nav" onClick={() => setOpen(!open)} className="min-h-10 px-3 text-sm">
          {open ? 'Close' : 'Menu'}
        </button>
      </header>
      <nav
        id="nav"
        aria-label="Main"
        className={`${open ? 'flex' : 'hidden'} flex-col bg-ink-950 p-3 text-sm text-ink-100 md:sticky md:top-0 md:flex md:h-screen md:w-60 md:shrink-0 md:overflow-y-auto`}
      >
        <p className="hidden px-3 pt-2 pb-4 text-lg font-semibold text-white md:block">Fleet</p>
        <ul className="space-y-1">{mine.filter(([href]) => href !== '/apps' || session.apps).map(item)}</ul>
        {session.staff ? (
          <>
            <p className="px-3 pt-5 pb-1 text-xs font-semibold text-ink-300">Staff</p>
            <ul className="space-y-1">{staff.map(item)}</ul>
          </>
        ) : (
          approving(session).length > 0 && (
            <>
              <p className="px-3 pt-5 pb-1 text-xs font-semibold text-ink-300">Approving</p>
              <ul className="space-y-1">{approving(session).map(item)}</ul>
            </>
          )
        )}
        <div className="mt-6 space-y-2 border-t border-ink-700 px-3 pt-3 md:mt-auto">
          <Link
            href="/info"
            prefetch={false}
            onClick={() => setOpen(false)}
            aria-current={path === '/info' ? 'page' : undefined}
            title="Your sign-in details"
            className="block break-words text-ink-100 underline hover:text-white aria-[current=page]:font-semibold aria-[current=page]:text-white"
          >
            {session.name || session.principal}
          </Link>
          <SignOut />
          <p className="text-xs break-all text-ink-300">Version {session.version}</p>
        </div>
      </nav>
      <main id="main" tabIndex={-1} className="min-w-0 flex-1 focus:outline-none">
        {children}
      </main>
    </div>
  );
}

function SignOut() {
  // A new load, so that nothing of this person's stays in memory.
  // eslint-disable-next-line @next/next/no-location-assign-relative-destination
  const out = useChange(api.logout, () => window.location.assign('/'));
  return (
    <>
      <button type="button" disabled={out.isPending} onClick={() => out.mutate(undefined)} className="min-h-8 text-ink-200 underline">
        Sign out
      </button>
      <ErrorText error={out.error} />
    </>
  );
}
