import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { TeamPage } from '@/app/teams/[id]/TeamPage';
import { api, type Board, type Session, type Team, type TeamDetail } from '@/lib/api';
import { splitGroups } from './Institutions';
import { Leaderboard } from './Leaderboard';
import { MachineTeamChoice } from './MachineTeam';
import { TeamTable } from './Teams';

// As Next does it: the parameters follow the address when a script changes it.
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
beforeEach(() => act(() => window.history.replaceState(null, '', '/teams')));
// jsdom has no modal dialogs.
HTMLDialogElement.prototype.showModal ??= function (this: HTMLDialogElement) {
  this.setAttribute('open', '');
};
afterEach(() => vi.restoreAllMocks());

const team = (id: string, title: string, more: Partial<Team> = {}): Team => ({
  id,
  title,
  visible: true,
  institution: null,
  machines: 0,
  member: false,
  lead: false,
  asked: false,
  ...more,
});
const uw = { id: 'uw', title: 'UW–Madison' };
const teams = [
  team('a', 'Chen Lab', { institution: uw, machines: 5, member: true, lead: true }),
  team('b', 'Spark tinkerers', { machines: 2, asked: true }),
  team('c', 'Biostat ML', { institution: uw, machines: 9 }),
];
const titles = () => screen.getAllByRole('row').slice(1).map((r) => within(r).getAllByRole('link')[0].textContent);

describe('TeamTable', () => {
  it('sorts by name, filters by institution and by what the viewer is', () => {
    show(<TeamTable teams={teams} label="All teams" prefix="all" />);
    expect(titles()).toEqual(['Biostat ML', 'Chen Lab', 'Spark tinkerers']);
    fireEvent.change(screen.getByLabelText('Institution'), { target: { value: 'None' } });
    expect(titles()).toEqual(['Spark tinkerers']);
    fireEvent.change(screen.getByLabelText('Institution'), { target: { value: '' } });
    fireEvent.change(screen.getByLabelText('You'), { target: { value: 'Lead' } });
    expect(titles()).toEqual(['Chen Lab']);
  });
  it('asks to join a team the viewer is not in', async () => {
    const ask = vi.spyOn(api, 'askTeam').mockResolvedValue({});
    show(<TeamTable teams={teams} label="All teams" prefix="all" />);
    expect(screen.getAllByRole('button', { name: /^Ask to join/ })).toHaveLength(1);
    fireEvent.click(screen.getByRole('button', { name: 'Ask to join Biostat ML' }));
    await waitFor(() => expect(ask).toHaveBeenCalledWith('c', ''));
  });
  it('leaves out what the viewer is, when told', () => {
    show(<TeamTable teams={teams} label="Teams" prefix="t" you={false} />);
    expect(screen.queryByRole('button', { name: /Ask to join/ })).toBeNull();
    expect(screen.queryByLabelText('You')).toBeNull();
  });
});

describe('MachineTeamChoice', () => {
  const info = { team: { id: 'a', title: 'Chen Lab' }, since: '2026-12-14T10:00:00Z', choices: [teams[0], team('d', 'New one', { visible: false, member: true })] };
  it('waits 7 days between changes for the owner', async () => {
    vi.spyOn(api, 'machineTeam').mockResolvedValue({ ...info, next_change: '2026-12-21T10:00:00Z' });
    show(<MachineTeamChoice machine="m1" label="Lab Spark" staff={false} />);
    const select = await screen.findByLabelText('Team that Lab Spark counts toward');
    expect(select).toBeDisabled();
    expect(within(select).getByRole('option', { name: 'New one (not yet visible)' })).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: /Save/ })).toBeNull();
    expect(screen.getByText(/can change again from/)).toBeInTheDocument();
  });
  it('lets staff change it at any time', async () => {
    vi.spyOn(api, 'machineTeam').mockResolvedValue({ ...info, next_change: '2026-12-21T10:00:00Z' });
    const set = vi.spyOn(api, 'setMachineTeam').mockResolvedValue({});
    show(<MachineTeamChoice machine="m1" label="Lab Spark" staff />);
    const select = await screen.findByLabelText('Team that Lab Spark counts toward');
    expect(screen.getByRole('button', { name: 'Save the team of Lab Spark' })).toBeDisabled();
    fireEvent.change(select, { target: { value: '' } });
    fireEvent.click(screen.getByRole('button', { name: 'Save the team of Lab Spark' }));
    await waitFor(() => expect(set).toHaveBeenCalledWith('m1', ''));
  });
  it('sends an owner in no team to the teams page', async () => {
    vi.spyOn(api, 'machineTeam').mockResolvedValue({ team: null, since: null, next_change: null, choices: [] });
    show(<MachineTeamChoice machine="m1" label="Lab Spark" staff={false} />);
    expect(await screen.findByRole('link', { name: 'Join or create one' })).toHaveAttribute('href', '/teams');
  });
});

describe('Leaderboard', () => {
  const pending: Board = {
    unit: 'teams',
    period: '7d',
    by: 'gpu',
    totals: 'pending',
    entries: [
      { id: 'c', title: 'Biostat ML', institution: uw, machines: 9, rank: null, gpu_hours: null, core_hours: null, hours: null },
      { id: 'a', title: 'Chen Lab', institution: uw, machines: 5, rank: null, gpu_hours: null, core_hours: null, hours: null },
    ],
  };
  it('lists by name, without ranks, until hours are counted', async () => {
    vi.spyOn(api, 'board').mockResolvedValue(pending);
    show(<Leaderboard />);
    expect(await screen.findByText(/Hours are not counted yet/)).toBeInTheDocument();
    expect(screen.queryByRole('columnheader', { name: /Rank/ })).toBeNull();
    expect(screen.queryByLabelText('Rank by')).toBeNull();
  });
  it('ranks, and switches to institutions', async () => {
    const board = vi.spyOn(api, 'board').mockImplementation(async (unit) =>
      unit === 'teams'
        ? {
            ...pending,
            totals: 'ready',
            entries: [
              { ...pending.entries[0], rank: 2, gpu_hours: 10, core_hours: 100, hours: 50 },
              { ...pending.entries[1], rank: 1, gpu_hours: 20.25, core_hours: 50, hours: 60 },
            ],
          }
        : { ...pending, unit: 'institutions', totals: 'ready', entries: [{ id: 'uw', title: 'UW–Madison', teams: 2, machines: 14, rank: 1, gpu_hours: 30, core_hours: 150, hours: 110 }] },
    );
    show(<Leaderboard />);
    await screen.findByLabelText('Rank by');
    expect(screen.getAllByRole('row').slice(1).map((r) => within(r).getAllByRole('link')[0].textContent)).toEqual(['Chen Lab', 'Biostat ML']);
    expect(screen.getByText('20.3')).toBeInTheDocument();
    fireEvent.change(screen.getByLabelText('Rank by'), { target: { value: 'cpu' } });
    await waitFor(() => expect(board).toHaveBeenLastCalledWith('teams', '7d', 'cpu'));
    fireEvent.click(screen.getByRole('button', { name: 'Institutions' }));
    await waitFor(() => expect(board).toHaveBeenLastCalledWith('institutions', '7d', 'cpu'));
    expect(await screen.findByRole('link', { name: 'UW–Madison' })).toHaveAttribute('href', '/institutions/uw');
    expect(screen.getByRole('button', { name: 'Institutions' })).toHaveAttribute('aria-pressed', 'true');
  });
});

describe('TeamPage', () => {
  const session: Session = { signed_in: true, name: 'Olive', staff: false, may_enroll: true, provider: 'idp', version: 'v1' };
  const open = (detail: TeamDetail, s = session) => {
    act(() => window.history.replaceState(null, '', `/teams/${detail.team.id}`));
    vi.spyOn(api, 'session').mockResolvedValue(s);
    vi.spyOn(api, 'team').mockResolvedValue(detail);
    show(<TeamPage />);
  };
  const members = [
    { id: 1, person: { name: 'Mei Chen' }, lead: true, since: '2026-10-02T00:00:00Z', machines: 3 },
    { id: 2, person: { name: 'Olive' }, lead: false, since: '2026-11-02T00:00:00Z', machines: 2 },
  ];
  it('shows an outsider the team, not its members, and lets them ask', async () => {
    const ask = vi.spyOn(api, 'askTeam').mockResolvedValue({});
    open({ team: teams[2] });
    await screen.findByRole('heading', { name: 'Biostat ML' });
    expect(screen.queryByRole('region', { name: 'Members' })).toBeNull();
    expect(screen.queryByRole('region', { name: 'Staff' })).toBeNull();
    fireEvent.change(screen.getByLabelText('Note to the leads (optional)'), { target: { value: 'New postdoc' } });
    fireEvent.click(screen.getByRole('button', { name: 'Ask to join' }));
    await waitFor(() => expect(ask).toHaveBeenCalledWith('c', 'New postdoc'));
  });
  it('shows a member the members, without the lead tools', async () => {
    open({ team: { ...teams[2], member: true }, members });
    const list = await screen.findByRole('region', { name: 'Members' });
    expect(within(list).getByText('Mei Chen')).toBeInTheDocument();
    expect(within(list).queryByRole('button', { name: /Remove/ })).toBeNull();
    expect(screen.queryByRole('region', { name: 'Asking to join' })).toBeNull();
    expect(screen.queryByRole('region', { name: 'Institution' })).toBeNull();
    expect(screen.getByRole('button', { name: 'Leave Biostat ML' })).toBeInTheDocument();
  });
  it('lets a lead decide requests and change members', async () => {
    const decide = vi.spyOn(api, 'decideTeam').mockResolvedValue({});
    const lead = vi.spyOn(api, 'setLead').mockResolvedValue({});
    vi.spyOn(api, 'institutions').mockResolvedValue([{ id: 'uw', title: 'UW–Madison', teams: 1, admin: false }]);
    open({ team: teams[0], members, requests: [{ id: 7, person: { name: 'Dan Kim' }, note: 'Rotation', asked_at: '2026-12-17T00:00:00Z' }] });
    fireEvent.click(await screen.findByRole('button', { name: 'Approve Dan Kim' }));
    await waitFor(() => expect(decide).toHaveBeenCalledWith('a', 7, true));
    fireEvent.click(screen.getByRole('button', { name: 'Make lead Olive' }));
    await waitFor(() => expect(lead).toHaveBeenCalledWith('a', 2, true));
    expect(screen.getByRole('button', { name: 'Leave the institution' })).toBeInTheDocument();
  });
  it('lets staff make a team visible', async () => {
    const visible = vi.spyOn(api, 'setTeamVisible').mockResolvedValue({});
    vi.spyOn(api, 'institutions').mockResolvedValue([]);
    open({ team: team('h', 'Hidden', { visible: false }), members: [], requests: [] }, { ...session, staff: true });
    fireEvent.click(await screen.findByRole('checkbox', { name: /Visible/ }));
    await waitFor(() => expect(visible).toHaveBeenCalledWith('h', true));
  });
});

describe('TeamPage, its leads and staff', () => {
  const session: Session = { signed_in: true, name: 'Mei', staff: false, may_enroll: true, provider: 'idp', version: 'v1' };
  const open = (detail: TeamDetail, s = session) => {
    act(() => window.history.replaceState(null, '', `/teams/${detail.team.id}`));
    vi.spyOn(api, 'session').mockResolvedValue(s);
    vi.spyOn(api, 'team').mockResolvedValue(detail);
    vi.spyOn(api, 'institutions').mockResolvedValue([]);
    show(<TeamPage />);
  };
  const lead = { id: 1, person: { name: 'Mei Chen' }, lead: true, since: '2026-10-02T00:00:00Z', machines: 0 };
  const member = { id: 2, person: { name: 'Olive' }, lead: false, since: '2026-11-02T00:00:00Z', machines: 0 };
  it('keeps the only lead from leaving or stepping down while others are in it', async () => {
    open({ team: teams[0], members: [lead, member], requests: [] });
    expect(await screen.findByRole('button', { name: 'Leave Chen Lab' })).toBeDisabled();
    expect(screen.getByText(/only lead. Make someone else a lead before you leave/)).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Make member Mei Chen' })).toBeNull();
    expect(screen.queryByRole('button', { name: 'Remove Mei Chen' })).toBeNull();
    expect(screen.getByRole('button', { name: 'Make lead Olive' })).toBeInTheDocument();
  });
  it('asks before a lead steps down, when there is another', async () => {
    const set = vi.spyOn(api, 'setLead').mockResolvedValue({});
    open({ team: teams[0], members: [lead, { ...member, lead: true }], requests: [] });
    fireEvent.click(await screen.findByRole('button', { name: 'Make member Mei Chen' }));
    const dialog = await screen.findByRole('dialog');
    fireEvent.click(within(dialog).getByRole('button', { name: 'Make member' }));
    await waitFor(() => expect(set).toHaveBeenCalledWith('a', 1, false));
  });
  it('warns that leaving an empty hidden team deletes it', async () => {
    open({ team: team('h', 'Solo', { visible: false, member: true, lead: true }), members: [lead], requests: [] });
    fireEvent.click(await screen.findByRole('button', { name: 'Leave Solo' }));
    expect(await screen.findByText(/it will be deleted/)).toBeInTheDocument();
  });
  it('withdraws the request to join an institution', async () => {
    const withdraw = vi.spyOn(api, 'withdrawInstitutionAsk').mockResolvedValue({});
    const ask = { team: { id: 'a', title: 'Chen Lab' }, team_visible: true, institution: uw, note: '', asked_at: '2026-12-17T00:00:00Z' };
    open({ team: { ...teams[0], institution: null }, members: [lead], requests: [], institution_request: ask });
    fireEvent.click(await screen.findByRole('button', { name: 'Withdraw the request' }));
    await waitFor(() => expect(withdraw).toHaveBeenCalledWith('a'));
  });
  it('shows staff the visible team whose name looks the same, and keeps the team hidden', async () => {
    open(
      { team: team('h', 'Chen Lab', { visible: false }), members: [], requests: [], lookalikes: [{ id: 'a', title: 'Сhen Lab' }] },
      { ...session, staff: true },
    );
    expect(await screen.findByRole('checkbox', { name: /Visible/ })).toBeDisabled();
    expect(screen.getByRole('link', { name: 'Сhen Lab' })).toHaveAttribute('href', '/teams/a');
    expect(screen.getByRole('button', { name: 'Delete the team' })).toBeInTheDocument();
  });
});

describe('splitGroups', () => {
  it('reads one to a line or with commas, without repeats', () => {
    expect(splitGroups(' a \nb, c\n\na')).toEqual(['a', 'b', 'c']);
  });
});
