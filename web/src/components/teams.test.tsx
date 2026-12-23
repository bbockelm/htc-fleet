import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { TeamPage } from '@/app/teams/[id]/TeamPage';
import { api, type Board, type PeopleBoard, type Session, type Team, type TeamDetail } from '@/lib/api';
import { splitGroups } from './Institutions';
import { Leaderboard } from './Leaderboard';
import { MachineTeamChoice } from './MachineTeam';
import { CreateTeam, TeamTable } from './Teams';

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
  const lent = { machines: 2, products: ['DGX Spark'], gpus: true, offered_hours: 70, jobs: 0 };
  const teamBoard: Board = {
    unit: 'teams',
    period: '7d',
    by: 'gpu',
    entries: [
      { id: 'c', title: 'Biostat ML', institution: uw, mine: false, visible: true, rank: 2, gpu_hours: 10, core_hours: 100, hours: 50, ...lent },
      { id: 'a', title: 'Chen Lab', institution: uw, mine: true, visible: true, rank: 1, gpu_hours: 20.25, core_hours: 50, hours: 60, ...lent },
      { id: 'h', title: 'Hidden', mine: false, visible: false, rank: null, gpu_hours: 0, core_hours: 5, hours: 1, ...lent, gpus: false },
    ],
  };
  const people: PeopleBoard = {
    period: '7d',
    by: 'gpu',
    you: { shown: false, name: 'Olive Ortiz', public: false, hidden: false, machines: 1 },
    entries: [
      { rank: 1, you: false, name: 'Chen Lab GPU crew', gpu_hours: 40, core_hours: 400, hours: 90, ...lent, jobs: 12345 },
      { rank: 2, you: true, gpu_hours: 0, core_hours: 300, hours: 80, ...lent, gpus: false, products: ['Workstation'] },
      { rank: 3, you: false, gpu_hours: 2, core_hours: 30, hours: 10, ...lent },
    ],
  };
  const session = (staff: boolean) => vi.spyOn(api, 'session').mockResolvedValue({ signed_in: true, name: 'Olive', staff, may_enroll: true, provider: 'idp', version: 'v1' });
  const rows = () => screen.getAllByRole('row').slice(1);
  it('ranks people, without saying who they are', async () => {
    session(false);
    vi.spyOn(api, 'peopleBoard').mockResolvedValue(people);
    show(<Leaderboard />);
    await screen.findByText('Chen Lab GPU crew');
    expect(rows().map((r) => within(r).getAllByRole('cell')[1].textContent?.replace(/^Contributor/, ''))).toEqual(['Chen Lab GPU crew', 'You(shown to others as “A contributor”)', 'A contributor']);
    // A person whose machines have no GPU has no GPU-hours, not 0 of them.
    expect(within(rows()[1]).getByText('no GPU')).toBeInTheDocument();
    expect(within(rows()[0]).getByText((12345).toLocaleString())).toBeInTheDocument();
    expect(screen.getByRole('columnheader', { name: /Jobs finished/ })).toBeInTheDocument();
    expect(rows()[1]).toHaveClass('bg-busy-bg');
    expect(screen.queryByRole('button', { name: /^Hide/ })).toBeNull();
  });
  it('saves how the person appears', async () => {
    session(false);
    vi.spyOn(api, 'peopleBoard').mockResolvedValue(people);
    const set = vi.spyOn(api, 'setBoardName').mockResolvedValue({});
    show(<Leaderboard />);
    const name = await screen.findByLabelText('Name to show');
    expect(name).toBeDisabled();
    fireEvent.click(screen.getByLabelText('Show my name on the leaderboard'));
    fireEvent.change(name, { target: { value: ' Olive O. ' } });
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(set).toHaveBeenCalledWith(true, 'Olive O.', false));
    // Without a public leaderboard, there is no choice of one.
    expect(screen.queryByLabelText('Also show it on the public leaderboard')).toBeNull();
  });
  it('offers no choice of the public leaderboard, which shows nobody', async () => {
    vi.spyOn(api, 'session').mockResolvedValue({ signed_in: true, name: 'Olive', staff: false, may_enroll: true, provider: 'idp', version: 'v1', public_board: true });
    vi.spyOn(api, 'peopleBoard').mockResolvedValue({ ...people, you: { ...people.you, shown: true, public: true } });
    const set = vi.spyOn(api, 'setBoardName').mockResolvedValue({});
    show(<Leaderboard />);
    fireEvent.change(await screen.findByLabelText('Name to show'), { target: { value: 'Olive O.' } });
    expect(screen.queryByLabelText(/public leaderboard/)).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(set).toHaveBeenLastCalledWith(true, 'Olive O.', false));
    // Only staff are pointed to it.
    expect(screen.queryByRole('link', { name: 'Public leaderboard' })).toBeNull();
  });
  it('points staff to the public leaderboard when it is on', async () => {
    const s = { signed_in: true, name: 'Stan', staff: true, may_enroll: true, provider: 'idp', version: 'v1' };
    const session = vi.spyOn(api, 'session').mockResolvedValue(s);
    vi.spyOn(api, 'peopleBoard').mockResolvedValue(people);
    const { unmount } = show(<Leaderboard />);
    await screen.findByText('Chen Lab GPU crew');
    expect(screen.queryByRole('link', { name: 'Public leaderboard' })).toBeNull();
    unmount();
    session.mockResolvedValue({ ...s, public_board: true });
    show(<Leaderboard />);
    expect(await screen.findByRole('link', { name: 'Public leaderboard' })).toHaveAttribute('href', '/public/leaderboard');
  });
  it('lets staff hide a person', async () => {
    session(true);
    const staffView = { ...people, entries: people.entries.map((e, i) => ({ ...e, you: false, person: { principal: `p${i}`, name: `Person ${i}` } })) };
    vi.spyOn(api, 'peopleBoard').mockResolvedValue(staffView);
    const hide = vi.spyOn(api, 'hideOnBoard').mockResolvedValue({});
    show(<Leaderboard />);
    fireEvent.click(await screen.findByRole('button', { name: 'Hide Chen Lab GPU crew' }));
    await waitFor(() => expect(hide).toHaveBeenCalledWith('p0', true));
    expect(screen.getByText('· Person 2 (identifier p2)')).toBeInTheDocument();
  });
  it('ranks teams, and switches to institutions', async () => {
    session(false);
    act(() => window.history.replaceState(null, '', '/leaderboard?unit=teams'));
    const board = vi.spyOn(api, 'board').mockImplementation(async (unit) =>
      unit === 'teams'
        ? teamBoard
        : { ...teamBoard, unit: 'institutions', entries: [{ id: 'uw', title: 'UW–Madison', teams: 2, mine: true, visible: true, rank: 1, gpu_hours: 30, core_hours: 150, hours: 110, ...lent }] },
    );
    show(<Leaderboard />);
    await screen.findByLabelText('Rank by');
    expect(rows().map((r) => within(r).getAllByRole('link')[0].textContent)).toEqual(['Chen Lab', 'Biostat ML', 'Hidden']);
    expect(within(rows()[0]).getByText('(your team)')).toBeInTheDocument();
    expect(within(rows()[2]).getByText('Not yet visible')).toBeInTheDocument();
    expect(within(rows()[0]).getAllByRole('cell')[4]).toHaveTextContent('20');
    expect(within(rows()[2]).getByText('no GPU')).toBeInTheDocument();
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

describe('Staff and institutions', () => {
  const session: Session = { signed_in: true, name: 'Stan', staff: true, may_enroll: true, provider: 'idp', version: 'v1' };
  const mir = { id: 'mir', title: 'Morgridge' };
  const open = (detail: TeamDetail, s = session) => {
    act(() => window.history.replaceState(null, '', `/teams/${detail.team.id}`));
    vi.spyOn(api, 'session').mockResolvedValue(s);
    vi.spyOn(api, 'team').mockResolvedValue(detail);
    vi.spyOn(api, 'institutions').mockResolvedValue([
      { ...uw, teams: 2, admin: false },
      { ...mir, teams: 0, admin: false },
    ]);
    show(<TeamPage />);
  };
  const lead = { id: 1, person: { name: 'Mei Chen' }, lead: true, since: '2026-10-02T00:00:00Z', machines: 0 };
  it('lets staff put a team into an institution at once, instead of asking', async () => {
    const place = vi.spyOn(api, 'placeTeam').mockResolvedValue({});
    const ask = { team: { id: 'a', title: 'Chen Lab' }, team_visible: true, institution: mir, note: '', asked_at: '2026-12-17T00:00:00Z' };
    open({ team: { ...teams[0], institution: null }, members: [lead], requests: [], institution_request: ask });
    const select = await screen.findByRole('combobox', { name: 'Institution' });
    expect(screen.getByText(/Asked to join/)).toBeInTheDocument();
    expect(screen.queryByLabelText('Note to its admins (optional)')).toBeNull();
    await waitFor(() => expect(within(select).getAllByRole('option')).toHaveLength(3));
    fireEvent.change(select, { target: { value: 'uw' } });
    fireEvent.click(screen.getByRole('button', { name: 'Put in institution' }));
    await waitFor(() => expect(place).toHaveBeenCalledWith('a', 'uw'));
    expect(screen.queryByRole('dialog')).toBeNull();
  });
  it('asks staff before moving a team from one institution to another', async () => {
    const place = vi.spyOn(api, 'placeTeam').mockResolvedValue({});
    open({ team: teams[0], members: [lead], requests: [] });
    const select = await screen.findByLabelText('Move to');
    await waitFor(() => expect(within(select).getAllByRole('option').map((o) => o.textContent)).toEqual(['Choose one', 'Morgridge']));
    fireEvent.change(select, { target: { value: 'mir' } });
    fireEvent.click(screen.getByRole('button', { name: 'Move to institution' }));
    const dialog = await screen.findByRole('dialog', { name: 'Move Chen Lab from UW–Madison to Morgridge?' });
    expect(place).not.toHaveBeenCalled();
    fireEvent.click(within(dialog).getByRole('button', { name: 'Move' }));
    await waitFor(() => expect(place).toHaveBeenCalledWith('a', 'mir'));
    expect(screen.getByRole('button', { name: 'Leave the institution' })).toBeInTheDocument();
  });
  it('has a lead who is not staff ask instead', async () => {
    open({ team: { ...teams[0], institution: null }, members: [lead], requests: [] }, { ...session, staff: false });
    expect(await screen.findByLabelText('Note to its admins (optional)')).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Put in institution' })).toBeNull();
  });
  it('lets staff choose the institution of a team they create', async () => {
    vi.spyOn(api, 'session').mockResolvedValue(session);
    vi.spyOn(api, 'institutions').mockResolvedValue([{ ...uw, teams: 2, admin: false }]);
    const create = vi.spyOn(api, 'createTeam').mockResolvedValue(team('n', 'New Lab', { member: true, lead: true, institution: uw }));
    const created = vi.fn();
    show(<CreateTeam onCreated={created} />);
    const select = await screen.findByLabelText('Institution (optional)');
    await waitFor(() => expect(within(select).getAllByRole('option')).toHaveLength(2));
    fireEvent.change(screen.getByLabelText('Name'), { target: { value: 'New Lab' } });
    fireEvent.change(select, { target: { value: 'uw' } });
    fireEvent.click(screen.getByRole('button', { name: 'Create' }));
    await waitFor(() => expect(create).toHaveBeenCalledWith('New Lab', { institution: 'uw', visible: true }));
    await waitFor(() => expect(created).toHaveBeenCalled());
  });
  it('lets staff create a team that is not yet visible', async () => {
    vi.spyOn(api, 'session').mockResolvedValue(session);
    vi.spyOn(api, 'institutions').mockResolvedValue([{ ...uw, teams: 2, admin: false }]);
    const create = vi.spyOn(api, 'createTeam').mockResolvedValue(team('n', 'New Lab', { member: true, lead: true }));
    show(<CreateTeam onCreated={vi.fn()} />);
    const box = await screen.findByRole('checkbox', { name: /^Visible/ });
    expect(box).toBeChecked();
    fireEvent.click(box);
    fireEvent.change(screen.getByLabelText('Name'), { target: { value: 'New Lab' } });
    fireEvent.click(screen.getByRole('button', { name: 'Create' }));
    await waitFor(() => expect(create).toHaveBeenCalledWith('New Lab', { institution: '', visible: false }));
  });
  it('offers no institution to others who create a team', async () => {
    const s = vi.spyOn(api, 'session').mockResolvedValue({ ...session, staff: false });
    const create = vi.spyOn(api, 'createTeam').mockResolvedValue(team('n', 'New Lab', { member: true, lead: true }));
    show(<CreateTeam onCreated={vi.fn()} />);
    await waitFor(() => expect(s).toHaveBeenCalled());
    expect(screen.queryByLabelText('Institution (optional)')).toBeNull();
    expect(screen.queryByRole('checkbox', { name: /^Visible/ })).toBeNull();
    fireEvent.change(screen.getByLabelText('Name'), { target: { value: 'New Lab' } });
    fireEvent.click(screen.getByRole('button', { name: 'Create' }));
    await waitFor(() => expect(create).toHaveBeenCalledWith('New Lab', undefined));
  });
});

describe('splitGroups', () => {
  it('reads one to a line or with commas, without repeats', () => {
    expect(splitGroups(' a \nb, c\n\na')).toEqual(['a', 'b', 'c']);
  });
});
