import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import Approvals from '@/app/approvals/page';
import Approvers from '@/app/approvers/page';
import Authorize from '@/app/authorize/page';
import { api, type Approval, type Appointments, type Enrollment, type Session } from '@/lib/api';

vi.mock('next/navigation', async () => {
  const { useSyncExternalStore } = await import('react');
  const changed = new Set<() => void>();
  const replace = window.history.replaceState.bind(window.history);
  window.history.replaceState = (...args) => {
    replace(...args);
    changed.forEach((f) => f());
  };
  const subscribe = (f: () => void) => {
    changed.add(f);
    return () => changed.delete(f);
  };
  return {
    useSearchParams: () => new URLSearchParams(useSyncExternalStore(subscribe, () => window.location.search)),
    useParams: () => ({ id: '_' }),
    usePathname: () => window.location.pathname,
    useRouter: () => ({ push: vi.fn() }),
  };
});

const show = (ui: React.ReactNode) => render(<QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>{ui}</QueryClientProvider>);
HTMLDialogElement.prototype.showModal ??= function (this: HTMLDialogElement) {
  this.setAttribute('open', '');
};
afterEach(() => vi.restoreAllMocks());

const session = (more: Partial<Session> = {}) =>
  vi.spyOn(api, 'session').mockResolvedValue({ signed_in: true, name: 'Pat', principal: 'p', staff: false, may_enroll: false, provider: 'idp', version: 'v1', ...more });

const facts = { hostname: 'lab-1', product: 'Linux', os: 'linux', arch: 'amd64', cpus: 8, memory_mb: 1024, gpu: '' } as Approval['machine'];
const chen = { kind: 'team' as const, id: 't-chen', title: 'Chen Lab' };
const uw = { kind: 'institution' as const, id: 'i-uw', title: 'UW' };

describe('Authorize', () => {
  beforeEach(() => act(() => window.history.replaceState(null, '', '/authorize?user_code=BCDF-GHJK')));
  const request: Enrollment = {
    code: 'BCDF-GHJK',
    machine: facts,
    source_ip: '192.0.2.1',
    same_ip: true,
    created_at: '2026-12-22T00:00:00Z',
    expires_at: '2026-12-22T00:10:00Z',
    state: 'open',
    sponsors: [
      { ...chen, institution: { id: uw.id, title: uw.title }, approves: false },
      { ...uw, approves: true },
    ],
  };
  it('asks a team or institution of the owner', async () => {
    session();
    vi.spyOn(api, 'enrollment').mockResolvedValue(request);
    const decide = vi.spyOn(api, 'decideEnrollment').mockResolvedValue({ state: 'awaiting' });
    show(<Authorize />);
    fireEvent.click(await screen.findByRole('radio', { name: /Chen Lab/ }));
    expect(screen.getByRole('radio', { name: /^UW/ })).toHaveAccessibleName(/you approve for it/);
    fireEvent.click(screen.getByRole('button', { name: 'Ask Chen Lab to approve' }));
    await waitFor(() => expect(decide).toHaveBeenCalledWith('BCDF-GHJK', true, 'lab-1', expect.objectContaining({ kind: 'team', id: 't-chen' })));
    fireEvent.click(screen.getByRole('radio', { name: /^UW/ }));
    expect(screen.getByRole('button', { name: 'Authorize' })).toBeInTheDocument();
  });
  it('offers no choice to one who may add machines', async () => {
    session({ may_enroll: true });
    vi.spyOn(api, 'enrollment').mockResolvedValue(request);
    show(<Authorize />);
    await screen.findByRole('button', { name: 'Authorize' });
    expect(screen.queryByRole('radio')).toBeNull();
  });
});

describe('Approvals', () => {
  beforeEach(() => act(() => window.history.replaceState(null, '', '/approvals')));
  const waiting: Approval = {
    id: 'h-1',
    label: 'lab-1',
    owner: 'Olive',
    principal: '',
    owner_person: { name: 'Olive' },
    machine: facts,
    source_ip: '',
    created_at: '2026-12-21T00:00:00Z',
    asked_at: '2026-12-22T00:00:00Z',
    thumbprint: 'abc',
    first_seen: null,
    sponsor: chen,
  };
  it('shows an approver what their team was asked, and the machines it holds', async () => {
    session({ approves: true });
    vi.spyOn(api, 'approvals').mockResolvedValue({
      machines: [waiting],
      sponsored: [{ id: 'h-2', label: 'lab-2', owner: 'Ana', sponsors: [chen, uw], team: { id: chen.id, title: chen.title } }],
    });
    const unenroll = vi.spyOn(api, 'unenroll').mockResolvedValue({});
    show(<Approvals />);
    const table = await screen.findByRole('table', { name: 'Machines awaiting approval' });
    expect(within(table).queryByRole('columnheader', { name: /Address/ })).toBeNull();
    expect(within(table).getAllByText('Chen Lab').length).toBeGreaterThan(0);
    fireEvent.click(screen.getByRole('button', { name: 'Unenroll lab-2' }));
    fireEvent.click(screen.getByRole('button', { name: 'Unenroll the machine' }));
    await waitFor(() => expect(unenroll).toHaveBeenCalledWith('h-2'));
  });
});

describe('Approvers', () => {
  beforeEach(() => act(() => window.history.replaceState(null, '', '/approvers')));
  const all: Appointments = {
    institutions: [
      {
        id: uw.id,
        title: uw.title,
        admins: [{ role: 'admin', kind: 'person', value: 'a', person: { name: 'Ana' }, ends: '2027-06-01T00:00:00Z', live: true }],
        approvers: [],
        teams: [
          {
            id: chen.id,
            title: chen.title,
            visible: true,
            approvers: [{ role: 'approver', kind: 'group', value: 'chen-approvers', ends: '2027-01-01T00:00:00Z', live: true, by: 'Ana' }],
            may_appoint: true,
          },
        ],
        may_admins: false,
        may_appoint: true,
      },
    ],
    teams: [],
    latest_end: '2027-12-22T00:00:00Z',
  };
  it('lists appointments; an admin extends, ends and appoints approvers only', async () => {
    session({ admin: true });
    vi.spyOn(api, 'appointments').mockResolvedValue(all);
    const appoint = vi.spyOn(api, 'appoint').mockResolvedValue({});
    const end = vi.spyOn(api, 'endAppointment').mockResolvedValue({});
    show(<Approvers />);
    const table = await screen.findByRole('table', { name: 'Appointments' });
    expect(within(table).getAllByRole('row')).toHaveLength(3);
    expect(screen.queryByRole('button', { name: /Extend Ana/ })).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: 'Extend Group chen-approvers as approver of Chen Lab' }));
    await waitFor(() => expect(appoint).toHaveBeenCalledWith(expect.objectContaining({ role: 'approver', scope_id: chen.id, kind: 'group', value: 'chen-approvers', ends: undefined })));
    fireEvent.click(screen.getByRole('button', { name: 'End Group chen-approvers as approver of Chen Lab' }));
    fireEvent.click(screen.getByRole('button', { name: 'End the appointment' }));
    await waitFor(() => expect(end).toHaveBeenCalled());
    expect(screen.queryByRole('radio', { name: /Admin of the institution/ })).toBeNull();
    fireEvent.click(screen.getByRole('radio', { name: /A group/ }));
    fireEvent.change(screen.getByLabelText(/Group, as the identity provider/), { target: { value: 'uw-approvers' } });
    fireEvent.click(screen.getByRole('button', { name: 'Appoint' }));
    await waitFor(() => expect(appoint).toHaveBeenLastCalledWith(expect.objectContaining({ role: 'approver', scope_kind: 'institution', value: 'uw-approvers' })));
  });
  it('lets an admin find a member of the institution\'s teams, by name only', async () => {
    session({ admin: true });
    vi.spyOn(api, 'appointments').mockResolvedValue(all);
    const find = vi.spyOn(api, 'appointable').mockResolvedValue({ people: [{ name: 'Olive', ref: 'r1' }], more: false });
    const appoint = vi.spyOn(api, 'appoint').mockResolvedValue({});
    show(<Approvers />);
    fireEvent.change(await screen.findByLabelText(/Find a member/), { target: { value: 'ol' } });
    fireEvent.click(await screen.findByRole('radio', { name: 'Olive' }));
    expect(find).toHaveBeenCalledWith('institution', uw.id, 'ol', expect.anything());
    fireEvent.click(screen.getByRole('button', { name: 'Appoint' }));
    await waitFor(() => expect(appoint).toHaveBeenCalledWith(expect.objectContaining({ kind: 'person', value: '', ref: 'r1' })));
  });
});
