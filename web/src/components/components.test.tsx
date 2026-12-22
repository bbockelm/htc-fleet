import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { describe, expect, it, vi } from 'vitest';
import { api, type Session, type Updates } from '@/lib/api';
import { AppShell } from './AppShell';
import { ComponentStatuses, running } from './ComponentStatuses';
import { CopyLine } from './CopyLine';
import { HostProblems } from './HostProblems';
import { spread, UpdateStatus } from './UpdateStatus';

const nav = vi.hoisted(() => ({ path: '/', search: '' }));
vi.mock('next/navigation', () => ({ usePathname: () => nav.path, useSearchParams: () => new URLSearchParams(nav.search) }));

describe('UpdateStatus', () => {
  const u: Updates = {
    version: '1.2.0', digest: 'd', offer: true, only_profiles: [], spread: '24h0m0s', stop_after: 3, stopped_at: null,
    current: 7, behind: 3, offered: 1, package: 1, off: 1, failing: [],
  };
  const props = { onResume: vi.fn(), pending: false, error: null };
  it('counts the machines behind', () => {
    render(<UpdateStatus {...props} updates={u} />);
    expect(screen.getByText(/3 of 10 machines are behind/)).toBeVisible();
    expect(screen.getByText(/rolls out over 1 day/)).toBeVisible();
  });
  it('says why there is none', () => {
    render(<UpdateStatus {...props} updates={{ ...u, problem: 'update.json is missing' }} />);
    expect(screen.getByText('Reason: update.json is missing.')).toBeVisible();
  });
  it('lets staff resume one that was stopped', () => {
    render(<UpdateStatus {...props} updates={{ ...u, stopped_at: '2026-05-01T12:00:00Z', stopped_reason: '3 machines failed', failing: [{ id: 'h-1', label: 'Lab 4', problem: 'no space' }] }} />);
    expect(screen.getByRole('link', { name: 'Lab 4' })).toHaveAttribute('href', '/machines/h-1');
    fireEvent.click(screen.getByRole('button', { name: 'Resume the update' }));
    expect(props.onResume).toHaveBeenCalledOnce();
  });
  it('reads durations', () => {
    expect(spread('1h30m0s')).toBe('1 hour and 30 minutes');
    expect(spread('720h0m0s')).toBe('30 days');
  });
});

describe('AppShell', () => {
  const out: Session = { signed_in: false, staff: false, may_enroll: false, provider: 'id.example.org', version: 'v1' };
  const show = (session: Session, path: string, search = '') => {
    nav.path = path;
    nav.search = search;
    vi.spyOn(api, 'session').mockResolvedValue(session);
    render(
      <QueryClientProvider client={new QueryClient()}>
        <AppShell>
          <p>the page</p>
        </AppShell>
      </QueryClientProvider>,
    );
  };
  it('asks a visitor to sign in, and brings them back', async () => {
    show(out, '/authorize', 'code=BCDF-GHJK');
    expect(await screen.findByRole('link', { name: 'Sign in' })).toHaveAttribute('href', '/login?return_to=%2Fauthorize%3Fcode%3DBCDF-GHJK');
    expect(screen.getByRole('heading', { level: 1 })).toHaveTextContent('Contribute your machine to an HTCondor pool');
    expect(screen.getByRole('img', { name: 'HTCondor' })).toHaveAttribute('src', '/htcondor.svg');
    expect(screen.queryByText('the page')).toBeNull();
  });
  it.each(['https://evil.example', '//evil.example', '/\\evil.example'])('does not send anybody to %s', async (to) => {
    show(out, '/signin', 'reason=cancelled&return_to=' + encodeURIComponent(to));
    expect(await screen.findByRole('link', { name: 'Sign in' })).toHaveAttribute('href', '/login?return_to=%2F');
    expect(screen.getByText('You cancelled the sign-in.')).toBeVisible();
  });
  it('shows an owner no staff pages', async () => {
    show({ ...out, signed_in: true, name: 'Olive' }, '/fleet');
    expect(await screen.findByText('Only staff can see this page.')).toBeInTheDocument();
    expect(screen.queryByText('the page')).toBeNull();
    expect(screen.queryByRole('link', { name: 'Fleet' })).toBeNull();
  });
  it('links the name to who the service takes the person to be', async () => {
    show({ ...out, signed_in: true, name: 'Olive', principal: 'https://id.example.org,olive' }, '/info');
    const link = await screen.findByRole('link', { name: 'Olive' });
    expect(link).toHaveAttribute('href', '/info');
    expect(link).toHaveAttribute('aria-current', 'page');
  });
  it('shows a public page to anybody, without the menu or a sign-in', async () => {
    show(out, '/public/leaderboard');
    expect(await screen.findByText('the page')).toBeInTheDocument();
    expect(screen.queryByRole('navigation')).toBeNull();
    expect(screen.queryByRole('link', { name: 'Sign in' })).toBeNull();
    expect(api.session).not.toHaveBeenCalled();
  });
  it('asks a visitor to sign in for a page that only begins like a public one', async () => {
    show(out, '/publicity');
    expect(await screen.findByRole('link', { name: 'Sign in' })).toBeInTheDocument();
    expect(screen.queryByText('the page')).toBeNull();
  });
  it('offers connected apps only when the fleet has them', async () => {
    show({ ...out, signed_in: true, name: 'Olive' }, '/');
    expect(await screen.findByRole('link', { name: 'My machines' })).toBeInTheDocument();
    expect(screen.queryByRole('link', { name: 'Connected apps' })).toBeNull();
    cleanup();
    show({ ...out, signed_in: true, name: 'Olive', apps: true }, '/');
    expect(await screen.findByRole('link', { name: 'Connected apps' })).toHaveAttribute('href', '/apps');
  });
  it('shows staff how many machines wait', async () => {
    show({ ...out, signed_in: true, staff: true, awaiting: 2 }, '/fleet');
    expect(await screen.findByText('the page')).toBeInTheDocument();
    expect(screen.getByLabelText('2 waiting')).toBeInTheDocument();
  });
});

describe('CopyLine', () => {
  it('copies the line', async () => {
    const writeText = vi.fn().mockResolvedValue(undefined);
    vi.stubGlobal('navigator', { ...navigator, clipboard: { writeText } });
    render(<CopyLine text="curl x | sh" />);
    fireEvent.click(screen.getByRole('button', { name: 'Copy' }));
    await waitFor(() => expect(screen.getByRole('button')).toHaveTextContent('Copied'));
    expect(writeText).toHaveBeenCalledWith('curl x | sh');
  });
});

describe('ComponentStatuses', () => {
  it('shows the image of a container and the program of a process', () => {
    render(
      <ComponentStatuses
        components={[
          { name: 'ep', image: 'ghcr.io/x/ep@sha256:abc', state: 'running', since: '2026-05-01T12:00:00Z' },
          { name: 'condor', program: '/opt/htc-mac/libexec/start-condor', state: 'failed', since: '2026-05-01T12:00:00Z', error: 'exited with status 127' },
        ]}
      />,
    );
    expect(screen.getByText('ghcr.io/x/ep')).toBeVisible();
    expect(screen.getByText('/opt/htc-mac/libexec/start-condor')).toBeVisible();
    expect(screen.getByText('exited with status 127')).toBeVisible();
  });
  it('counts containers and programs', () => {
    expect(running([{}, {}])).toBe('2 containers');
    expect(running([{ program: '/a' }])).toBe('1 program');
    expect(running([{}, { program: '/a' }, { program: '/b' }])).toBe('1 container, 2 programs');
  });
});

describe('HostProblems', () => {
  it('shows what the machine reported', () => {
    render(<HostProblems machine={{ docker_problem: 'cannot reach Docker', send_problem: 'the service answered: busy', isolation_problem: 'nftables is missing', install_problem: 'a unit file is from another version' }} />);
    expect(screen.getByRole('alert')).toHaveTextContent('Docker: cannot reach Docker');
    expect(screen.getByRole('alert')).toHaveTextContent("Isolating the release's networks: nftables is missing");
    expect(screen.getByRole('alert')).toHaveTextContent('Sending audit trail and logs: the service answered: busy');
    expect(screen.getByRole('alert')).toHaveTextContent('Installation: a unit file is from another version');
  });

  it('shows nothing without problems', () => {
    const { container } = render(<HostProblems machine={{ docker_problem: '', send_problem: '', isolation_problem: '', install_problem: '' }} />);
    expect(container).toBeEmptyDOMElement();
  });
});
