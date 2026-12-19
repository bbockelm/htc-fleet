import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { api, ApiError, type Session, type Setting, type Updates } from '@/lib/api';
import { AppShell } from './AppShell';
import { CopyLine } from './CopyLine';
import { HostProblems } from './HostProblems';
import { SettingsForm } from './SettingsForm';
import { spread, UpdateStatus } from './UpdateStatus';

const nav = vi.hoisted(() => ({ path: '/', search: '' }));
vi.mock('next/navigation', () => ({ usePathname: () => nav.path, useSearchParams: () => new URLSearchParams(nav.search) }));

describe('SettingsForm', () => {
  const base: Setting = { name: 'workers', type: 'int', min: 1, max: 16, inherited: '1', from: 'release', own: null, editable: true, owner_may_set: true };
  const props = { onSave: vi.fn(), pending: false, error: null };
  beforeEach(() => props.onSave.mockReset());

  it('saves only what changed', () => {
    render(<SettingsForm {...props} settings={[base, { ...base, name: 'other', own: '3', set_by: 'Olive' }]} />);
    const save = screen.getByRole('button', { name: 'Save' });
    expect(save).toBeDisabled();
    const workers = screen.getByLabelText('workers');
    expect(workers).toHaveAccessibleDescription(/from 1 to 16.*From the release/);
    fireEvent.change(workers, { target: { value: '4' } });
    fireEvent.click(save);
    expect(props.onSave.mock.calls[0][0]).toEqual({ workers: '4' });
  });

  it('has nothing to save once a change is undone by hand', () => {
    render(<SettingsForm {...props} settings={[base]} />);
    fireEvent.change(screen.getByLabelText('workers'), { target: { value: '4' } });
    fireEvent.change(screen.getByLabelText('workers'), { target: { value: '1' } });
    expect(screen.getByRole('button', { name: 'Save' })).toBeDisabled();
  });

  it('goes back to the default', () => {
    render(<SettingsForm {...props} settings={[{ ...base, own: '5' }]} />);
    fireEvent.click(screen.getByRole('button', { name: 'Reset to default (1)' }));
    expect(screen.getByLabelText('workers')).toHaveValue('1');
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    expect(props.onSave.mock.calls[0][0]).toEqual({ workers: null });
  });

  it('shows a problem at its field', () => {
    const error = new ApiError(400, 'invalid', 'Some values do not fit.', [{ variable: 'workers', reason: 'at most 16' }]);
    render(<SettingsForm {...props} settings={[base]} error={error} />);
    expect(screen.getByLabelText('workers')).toBeInvalid();
    expect(screen.getByLabelText('workers')).toHaveAccessibleDescription(/at most 16/);
    expect(screen.getByRole('alert')).toHaveTextContent('Some values do not fit.');
  });

  it('only shows what may not be changed', () => {
    render(<SettingsForm {...props} settings={[{ ...base, editable: false }]} />);
    expect(screen.getByLabelText('workers').tagName).toBe('OUTPUT');
    expect(screen.queryByRole('button')).toBeNull();
  });

  it('says what a text may hold', () => {
    render(<SettingsForm {...props} settings={[{ ...base, name: 'a', type: 'string' }, { ...base, name: 'b', type: 'string', pattern: '[a-z]+' }]} />);
    expect(screen.getByLabelText('a')).toHaveAccessibleDescription(/Letters, digits/);
    expect(screen.getByLabelText('b')).toHaveAccessibleDescription(/Must match \[a-z\]\+/);
  });

  it('offers the choices of a variable', () => {
    render(<SettingsForm {...props} settings={[{ ...base, name: 'on', type: 'bool', inherited: 'true' }, { ...base, name: 'site', type: 'enum', enum: ['a', 'b'], inherited: null, from: '' }]} />);
    expect(within(screen.getByLabelText('on')).getAllByRole('option').map((o) => o.textContent)).toEqual(['yes', 'no']);
    fireEvent.change(screen.getByLabelText('site'), { target: { value: 'b' } });
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    expect(props.onSave.mock.calls[0][0]).toEqual({ site: 'b' });
  });
});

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

describe('HostProblems', () => {
  it('shows what the machine reported', () => {
    render(<HostProblems machine={{ docker_problem: 'cannot reach Docker', send_problem: 'the service answered: busy', isolation_problem: 'nftables is missing' }} />);
    expect(screen.getByRole('alert')).toHaveTextContent('Docker: cannot reach Docker');
    expect(screen.getByRole('alert')).toHaveTextContent("Isolating the release's networks: nftables is missing");
    expect(screen.getByRole('alert')).toHaveTextContent('Sending audit trail and logs: the service answered: busy');
  });

  it('shows nothing without problems', () => {
    const { container } = render(<HostProblems machine={{ docker_problem: '', send_problem: '', isolation_problem: '' }} />);
    expect(container).toBeEmptyDOMElement();
  });
});
