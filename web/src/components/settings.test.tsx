import { act, fireEvent, render, screen, within } from '@testing-library/react';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { ApiError, type Setting, type TestResult } from '@/lib/api';
import { SettingsForm } from './SettingsForm';

const base: Setting = { name: 'workers', type: 'int', min: 1, max: 16, inherited: '1', from: 'release', own: null, editable: true, owner_may_set: true };
const props = { onSave: vi.fn(), onTest: vi.fn<(name: string, value: string) => Promise<TestResult>>(), pending: false, error: null };
beforeEach(() => {
  props.onSave.mockReset();
  props.onTest.mockReset();
});
const save = () => fireEvent.click(screen.getByRole('button', { name: 'Save' }));
const saved = () => props.onSave.mock.calls[0][0];
const type = (label: string, value: string) => fireEvent.change(screen.getByLabelText(label), { target: { value } });

describe('SettingsForm', () => {
  it('saves only what changed', () => {
    render(<SettingsForm {...props} settings={[base, { ...base, name: 'other', own: '3', set_by: 'Olive' }]} />);
    expect(screen.getByRole('button', { name: 'Save' })).toBeDisabled();
    expect(screen.getByLabelText('workers')).toHaveAccessibleDescription(/from 1 to 16.*The release default/);
    type('workers', '4');
    expect(screen.getByRole('status')).toHaveTextContent('1 change not saved yet: workers.');
    save();
    expect(saved()).toEqual({ workers: '4' });
  });

  it('has nothing to save once a change is undone by hand', () => {
    render(<SettingsForm {...props} settings={[base]} />);
    type('workers', '4');
    type('workers', '1');
    expect(screen.getByRole('button', { name: 'Save' })).toBeDisabled();
  });

  it('says where a value comes from, and goes back to it', () => {
    render(<SettingsForm {...props} settings={[{ ...base, own: '5', set_by: 'Olive', inherited: '2', from: 'profile' }]} />);
    expect(screen.getByText('This machine')).toBeInTheDocument();
    expect(screen.getByLabelText('workers')).toHaveAccessibleDescription(/Set for this machine by Olive. Without it: 2, the profile's value./);
    fireEvent.click(screen.getByRole('button', { name: "Use the profile's value" }));
    expect(screen.getByLabelText('workers')).toHaveValue(2);
    expect(screen.getByText('Not saved')).toBeInTheDocument();
    save();
    expect(saved()).toEqual({ workers: null });
  });

  it('shows a problem at its field', () => {
    const error = new ApiError(400, 'invalid', 'Some values do not fit.', [{ variable: 'workers', reason: 'at most 16' }]);
    render(<SettingsForm {...props} settings={[base]} error={error} />);
    expect(screen.getByLabelText('workers')).toBeInvalid();
    expect(screen.getByLabelText('workers')).toHaveAccessibleDescription(/at most 16/);
    expect(screen.getByRole('alert')).toHaveTextContent('Some values do not fit.');
  });

  it('checks a number before it is saved', () => {
    render(<SettingsForm {...props} settings={[base]} />);
    type('workers', '40');
    expect(screen.getByText('A whole number from 1 to 16.', { selector: '#setting-workers-problem' })).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Save' })).toBeDisabled();
    expect(screen.getByText('Fix workers first.')).toBeInTheDocument();
  });

  it('only shows what may not be changed, apart', () => {
    render(<SettingsForm {...props} settings={[{ ...base, name: 'mine' }, { ...base, editable: false, kind: 'duration', inherited: '900' }]} />);
    const group = screen.getByText('Only staff can change these (1)').closest('details')!;
    expect(group).not.toHaveAttribute('open');
    expect(within(group).getByLabelText('workers').tagName).toBe('OUTPUT');
    expect(within(group).getByLabelText('workers')).toHaveTextContent('15m');
    expect(within(group).queryByRole('button')).toBeNull();
  });

  it('has no Save when nothing may be changed', () => {
    render(<SettingsForm {...props} settings={[{ ...base, editable: false }]} />);
    expect(screen.queryByRole('button', { name: 'Save' })).toBeNull();
    expect(screen.getByText('Only staff can change these (1)').closest('details')).toHaveAttribute('open');
  });

  it('names a pattern only when a text does not fit it', () => {
    render(<SettingsForm {...props} settings={[{ ...base, name: 'a', type: 'string', inherited: 'x' }, { ...base, name: 'b', type: 'string', pattern: '[a-z]+', inherited: 'x' }]} />);
    expect(screen.getByLabelText('b')).not.toHaveAccessibleDescription(/\[a-z\]/);
    type('b', 'AB1');
    expect(screen.getByLabelText('b')).toBeInvalid();
    expect(screen.getByLabelText('b')).toHaveAccessibleDescription(/AB1 does not fit. It must match \[a-z\]\+/);
    expect(screen.getByRole('button', { name: 'Save' })).toBeDisabled();
    type('b', 'abc');
    type('a', 'a b');
    expect(screen.getByLabelText('a')).toHaveAccessibleDescription(/Only letters, digits/);
    type('a', 'ab');
    save();
    expect(saved()).toEqual({ a: 'ab', b: 'abc' });
  });

  it('offers the choices of a variable', () => {
    render(<SettingsForm {...props} settings={[{ ...base, name: 'on', type: 'bool', inherited: 'true' }, { ...base, name: 'site', type: 'enum', enum: ['a', 'b'], inherited: null, from: '' }]} />);
    expect(within(screen.getByLabelText('on')).getAllByRole('option').map((o) => o.textContent)).toEqual(['yes', 'no']);
    fireEvent.change(screen.getByLabelText('site'), { target: { value: 'b' } });
    save();
    expect(saved()).toEqual({ site: 'b' });
  });

  it('takes a duration as Go writes one, and saves seconds', () => {
    render(<SettingsForm {...props} settings={[{ ...base, name: 'StartIdleTime', kind: 'duration', inherited: '900', min: 60, max: 86400 }]} />);
    const field = screen.getByLabelText('StartIdleTime');
    expect(field).toHaveValue('15m');
    expect(field).toHaveAccessibleDescription(/From 1m to 24h./);
    type('StartIdleTime', 'soon');
    expect(field).toHaveAccessibleDescription(/soon is not a duration/);
    expect(screen.getByRole('button', { name: 'Save' })).toBeDisabled();
    type('StartIdleTime', '12h');
    expect(field).toHaveValue('12h');
    type('StartIdleTime', '2d');
    type('StartIdleTime', '2h30m');
    save();
    expect(saved()).toEqual({ StartIdleTime: '9000' });
  });

  it('checks the range of a duration in its own terms', () => {
    render(<SettingsForm {...props} settings={[{ ...base, name: 'StartIdleTime', kind: 'duration', inherited: '900', min: 60, max: 86400 }]} />);
    type('StartIdleTime', '30s');
    expect(screen.getByLabelText('StartIdleTime')).toHaveAccessibleDescription(/^From 1m to 24h\./);
    expect(screen.getByRole('button', { name: 'Save' })).toBeDisabled();
  });

  it('shows a duration that it cannot read as it is', () => {
    render(<SettingsForm {...props} settings={[{ ...base, name: 'StartIdleTime', kind: 'duration', inherited: '15 * $(MINUTE)' }]} />);
    expect(screen.getByLabelText('StartIdleTime')).toHaveValue('15 * $(MINUTE)');
  });

  it('takes a size in MB or GB, and saves MB', () => {
    render(<SettingsForm {...props} settings={[{ ...base, name: 'RESERVED_MEMORY', kind: 'megabytes', inherited: '24576', min: 1024, max: undefined }]} />);
    const amount = screen.getByLabelText('RESERVED_MEMORY');
    const unit = screen.getByLabelText('RESERVED_MEMORY unit');
    expect(amount).toHaveValue(24);
    expect(unit).toHaveValue('GB');
    expect(amount).toHaveAccessibleDescription(/At least 1 GB./);
    type('RESERVED_MEMORY', '0.5');
    expect(amount).toHaveAccessibleDescription(/^At least 1 GB\./);
    type('RESERVED_MEMORY', '32');
    expect(screen.getByRole('status')).toHaveTextContent('RESERVED_MEMORY');
    type('RESERVED_MEMORY', '2048');
    expect(screen.getByRole('button', { name: 'Save' })).not.toBeDisabled();
    fireEvent.change(unit, { target: { value: 'MB' } });
    type('RESERVED_MEMORY', '2048');
    save();
    expect(saved()).toEqual({ RESERVED_MEMORY: '2048' });
  });

  it.each(['1000', '100', '1536', '1'])('shows %s MB in GB and back without changing it', (mb) => {
    render(<SettingsForm {...props} settings={[{ ...base, name: 'RESERVED_MEMORY', kind: 'megabytes', inherited: mb, min: undefined, max: undefined }]} />);
    const amount = screen.getByLabelText('RESERVED_MEMORY');
    const unit = screen.getByLabelText('RESERVED_MEMORY unit');
    for (const u of ['GB', 'MB', 'GB', 'MB']) {
      fireEvent.change(unit, { target: { value: u } });
      expect(amount).toBeValid();
      expect(Number((amount as HTMLInputElement).value) * (u === 'GB' ? 1024 : 1)).toBe(Number(mb));
      expect(screen.queryByRole('status')).toBeNull(); // nothing changed
      expect(screen.queryByText(/first\.$/)).toBeNull();
    }
    expect(amount).toHaveValue(Number(mb));
  });

  it('shows the same size in the unit chosen', () => {
    render(<SettingsForm {...props} settings={[{ ...base, name: 'RESERVED_MEMORY', kind: 'megabytes', inherited: '1536', min: undefined, max: undefined }]} />);
    const amount = screen.getByLabelText('RESERVED_MEMORY');
    const unit = screen.getByLabelText('RESERVED_MEMORY unit');
    expect(amount).toHaveValue(1536);
    expect(unit).toHaveValue('MB');
    fireEvent.change(unit, { target: { value: 'GB' } });
    expect(amount).toHaveValue(1.5);
    expect(screen.queryByRole('status')).toBeNull(); // nothing changed
    type('RESERVED_MEMORY', '3');
    fireEvent.change(unit, { target: { value: 'MB' } });
    expect(amount).toHaveValue(3072);
    save();
    expect(saved()).toEqual({ RESERVED_MEMORY: '3072' });
  });

  it('holds networks one at a time', () => {
    const s: Setting = { ...base, name: 'NETS', type: 'string', kind: 'networks', pattern: '([0-9.]+(/[0-9]+)?(,[0-9.]+(/[0-9]+)?)*)?', inherited: '10.1.2.0/24', from: 'profile' };
    render(<SettingsForm {...props} settings={[s]} />);
    const list = screen.getByRole('list', { name: 'NETS: networks' });
    expect(within(list).getAllByRole('listitem').map((l) => l.textContent)).toEqual(['10.1.2.0/24×']);
    const field = screen.getByLabelText('NETS');
    type('NETS', '10.300.0.0/16');
    fireEvent.keyDown(field, { key: 'Enter' });
    expect(field).toHaveAccessibleDescription(/10.300.0.0\/16 is not an IPv4 network, such as 10.1.0.0\/16 or 192.168.1.5./);
    expect(screen.getByText('IPv4 networks only.')).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Save' })).toBeDisabled();
    type('NETS', '2001:db8::/32');
    fireEvent.click(screen.getByRole('button', { name: 'Add' }));
    expect(field).toHaveAccessibleDescription(/This setting takes IPv4 networks only./);
    type('NETS', '10.1.2.0/24');
    fireEvent.keyDown(field, { key: 'Enter' });
    expect(field).toHaveAccessibleDescription(/is in the list already/);
    type('NETS', '192.168.1.5, 172.16.0.0/12');
    fireEvent.keyDown(field, { key: 'Enter' });
    expect(field).toHaveValue('');
    fireEvent.click(screen.getByRole('button', { name: 'Remove 10.1.2.0/24' }));
    expect(within(screen.getByRole('list', { name: 'NETS: networks' })).getAllByRole('listitem')).toHaveLength(2);
    save();
    expect(saved()).toEqual({ NETS: '192.168.1.5,172.16.0.0/12' });
  });

  it('refuses a duration that gives more than the profile', () => {
    const s: Setting = { ...base, name: 'StartIdleTime', kind: 'duration', inherited: '120', from: 'profile', min: 60, max: undefined, limit: { way: 'at_least', value: '120', binds: true } };
    render(<SettingsForm {...props} settings={[s]} />);
    const field = screen.getByLabelText('StartIdleTime');
    expect(field).toHaveAccessibleDescription(/Profile: 2m. You may choose 2m or longer./);
    type('StartIdleTime', '1m');
    expect(field).toBeInvalid();
    expect(field).toHaveAccessibleDescription(/The profile's value is 2m. You can only choose a value that gives the same or less: 2m or longer./);
    expect(screen.getByRole('button', { name: 'Save' })).toBeDisabled();
    type('StartIdleTime', '10m');
    save();
    expect(saved()).toEqual({ StartIdleTime: '600' });
  });

  it('refuses a size that keeps less for the owner than the default', () => {
    const s: Setting = { ...base, name: 'RESERVED_MEMORY', kind: 'megabytes', inherited: '24576', from: 'release', min: 1024, max: undefined, limit: { way: 'at_least', value: '24576', binds: true } };
    render(<SettingsForm {...props} settings={[s]} />);
    type('RESERVED_MEMORY', '16');
    expect(screen.getByLabelText('RESERVED_MEMORY')).toHaveAccessibleDescription(/The default is 24 GB. You can only choose a value that gives the same or less: 24 GB or more./);
    expect(screen.getByRole('button', { name: 'Save' })).toBeDisabled();
  });

  it('reads the lending hours in words, or says what is wrong, as they are typed', () => {
    const s: Setting = { ...base, name: 'HTC_EP_LENDING_HOURS', type: 'string', kind: 'hours', pattern: '[A-Za-z0-9 :,-]*', min: undefined, max: undefined,
      inherited: '', from: 'release' };
    render(<SettingsForm {...props} settings={[s]} />);
    const field = screen.getByLabelText('HTC_EP_LENDING_HOURS');
    expect(field).toHaveAccessibleDescription(/^At any hour\./);
    type('HTC_EP_LENDING_HOURS', 'Mon-Fri 18:00');
    expect(field).toBeInvalid();
    expect(field).toHaveAccessibleDescription(/Cannot read "Mon-Fri 18:00"; write days, as Mon-Fri, and hours unless all day, as Mon-Fri 18:00-08:00\./);
    expect(screen.getByRole('button', { name: 'Save' })).toBeDisabled();
    type('HTC_EP_LENDING_HOURS', 'Mon-Fri 18:00-08:00, Sat-Sun ');
    expect(field).toBeValid();
    expect(field).toHaveAccessibleDescription(/^Weekdays 6 pm to 8 am; all weekend\./);
    save();
    expect(saved()).toEqual({ HTC_EP_LENDING_HOURS: 'Mon-Fri 18:00-08:00, Sat-Sun' });
  });

  it('refuses lending hours beyond the profile\'s', () => {
    const s: Setting = { ...base, name: 'HTC_EP_LENDING_HOURS', type: 'string', kind: 'hours', pattern: '[A-Za-z0-9 :,-]*', min: undefined, max: undefined,
      inherited: 'Mon-Fri 18:00-08:00, Sat-Sun', from: 'profile', limit: { way: 'hours', value: 'Mon-Fri 18:00-08:00, Sat-Sun', binds: true } };
    render(<SettingsForm {...props} settings={[s]} />);
    const field = screen.getByLabelText('HTC_EP_LENDING_HOURS');
    expect(field).toHaveAccessibleDescription(/Profile: Mon-Fri 18:00-08:00, Sat-Sun \(Weekdays 6 pm to 8 am; all weekend\). You may choose hours within these./);
    type('HTC_EP_LENDING_HOURS', 'Mon-Fri 17:00-08:00');
    expect(field).toBeInvalid();
    expect(field).toHaveAccessibleDescription(/You can only choose a value that gives the same or less: hours within these./);
    type('HTC_EP_LENDING_HOURS', 'Sat-Sun');
    save();
    expect(saved()).toEqual({ HTC_EP_LENDING_HOURS: 'Sat-Sun' });
  });

  it('says which lending hours are in effect when the profile allows fewer', () => {
    const s: Setting = { ...base, name: 'HTC_EP_LENDING_HOURS', type: 'string', kind: 'hours', min: undefined, max: undefined,
      inherited: 'Sat-Sun', from: 'profile', own: 'Fri-Sun', effective: 'Sat-Sun', limit: { way: 'hours', value: 'Sat-Sun', binds: true } };
    render(<SettingsForm {...props} settings={[s]} />);
    expect(screen.getByText(/^In effect: Sat-Sun \(All weekend\), the profile's value. This machine's value, Fri-Sun \(All day Friday to Sunday\), gives more/)).toBeInTheDocument();
  });

  it('lets staff choose anything, and says what the owner may', () => {
    const s: Setting = { ...base, name: 'StartIdleTime', kind: 'duration', inherited: '120', from: 'profile', min: 60, max: undefined, limit: { way: 'at_least', value: '120', binds: false } };
    render(<SettingsForm {...props} settings={[s]} />);
    expect(screen.getByLabelText('StartIdleTime')).toHaveAccessibleDescription(/Profile: 2m. The owner may choose 2m or longer./);
    type('StartIdleTime', '1m');
    save();
    expect(saved()).toEqual({ StartIdleTime: '60' });
  });

  it('offers only the choices that give the same or less', () => {
    const s: Setting = { ...base, name: 'HTC_EP_JOB_NETWORK', type: 'enum', enum: ['nat', 'vpn', 'none'], inherited: 'vpn', from: 'profile',
      limit: { way: 'order', value: 'vpn', order: ['none', 'vpn', 'nat'], binds: true } };
    render(<SettingsForm {...props} settings={[s]} />);
    const options = within(screen.getByLabelText('HTC_EP_JOB_NETWORK')).getAllByRole('option') as HTMLOptionElement[];
    expect(options.filter((o) => o.disabled).map((o) => o.value)).toEqual(['nat']);
    expect(screen.getByLabelText('HTC_EP_JOB_NETWORK')).toHaveAccessibleDescription(/Profile: vpn. You may choose vpn or none./);
  });

  it('adds only networks within those the profile allows', () => {
    const s: Setting = { ...base, name: 'ALLOWED', type: 'string', kind: 'networks', inherited: '10.0.0.0/8', from: 'profile', limit: { way: 'subset', value: '10.0.0.0/8', binds: true } };
    render(<SettingsForm {...props} settings={[s]} />);
    const field = screen.getByLabelText('ALLOWED');
    type('ALLOWED', '8.0.0.0/6');
    fireEvent.keyDown(field, { key: 'Enter' });
    expect(field).toHaveAccessibleDescription(/You can only choose a value that gives the same or less: networks within these. 8.0.0.0\/6 is not within it./);
    fireEvent.click(screen.getByRole('button', { name: 'Remove 10.0.0.0/8' }));
    type('ALLOWED', '10.1.0.0/16');
    fireEvent.keyDown(field, { key: 'Enter' });
    save();
    expect(saved()).toEqual({ ALLOWED: '10.1.0.0/16' });
  });

  it('keeps the networks that the profile blocks', () => {
    const s: Setting = { ...base, name: 'BLOCKED', type: 'string', kind: 'networks', inherited: '192.168.0.0/16', from: 'profile', limit: { way: 'superset', value: '192.168.0.0/16', binds: true } };
    render(<SettingsForm {...props} settings={[s]} />);
    type('BLOCKED', 'fd00::/8');
    fireEvent.keyDown(screen.getByLabelText('BLOCKED'), { key: 'Enter' });
    fireEvent.click(screen.getByRole('button', { name: 'Remove 192.168.0.0/16' }));
    expect(screen.getByLabelText('BLOCKED')).toHaveAccessibleDescription(/192.168.0.0\/16 is missing./);
    expect(screen.getByRole('button', { name: 'Save' })).toBeDisabled();
  });

  it('lets an owner only add conditions to START', () => {
    const s: Setting = { ...base, name: 'START', type: 'expr', min: undefined, max: undefined, inherited: '$(START) && (A)', from: 'profile',
      limit: { way: 'adds', value: '$(START) && (A)', binds: true } };
    render(<SettingsForm {...props} settings={[s]} />);
    type('START', '$(START) || true');
    expect(screen.getByLabelText('START')).toHaveAccessibleDescription(/You can only add conditions to the profile's START, written as \$\(START\) && \(conditions\)./);
    expect(screen.getByRole('button', { name: 'Save' })).toBeDisabled();
    type('START', '$(START) && (TARGET.B =?= true)');
    save();
    expect(saved()).toEqual({ START: '$(START) && (TARGET.B =?= true)' });
  });

  it('says when the profile limits the machine\'s own value', () => {
    const s: Setting = { ...base, name: 'StartIdleTime', kind: 'duration', inherited: '900', from: 'profile', own: '600', set_by: 'Olive', effective: '900',
      limit: { way: 'at_least', value: '900', binds: true } };
    render(<SettingsForm {...props} settings={[s]} />);
    expect(screen.getByText('Limited by the profile')).toBeInTheDocument();
    const field = screen.getByLabelText('StartIdleTime');
    expect(field).toHaveValue('10m');
    expect(field).toHaveAccessibleDescription(/In effect: 15m, the profile's value. This machine's value, 10m, gives more than the profile allows./);
    expect(field).toHaveAccessibleDescription(/Without it: 15m, the profile's value./);
  });

  it('offers IPv6 when the release takes it', () => {
    render(<SettingsForm {...props} settings={[{ ...base, name: 'NETS', type: 'string', kind: 'networks', inherited: '' }]} />);
    expect(screen.queryByText('IPv4 networks only.')).toBeNull();
    type('NETS', 'lab');
    fireEvent.keyDown(screen.getByLabelText('NETS'), { key: 'Enter' });
    expect(screen.getByLabelText('NETS')).toHaveAccessibleDescription(/lab is not an IPv4 or IPv6 network, such as .* or 2001:db8::\/32./);
    type('NETS', '2001:db8::/32');
    fireEvent.keyDown(screen.getByLabelText('NETS'), { key: 'Enter' });
    save();
    expect(saved()).toEqual({ NETS: '2001:db8::/32' });
  });

  it('adds a network that was typed but not added when the field is left', () => {
    render(<SettingsForm {...props} settings={[{ ...base, name: 'NETS', type: 'string', kind: 'networks', inherited: '' }]} />);
    type('NETS', '10.0.0.0/8');
    fireEvent.blur(screen.getByLabelText('NETS'));
    save();
    expect(saved()).toEqual({ NETS: '10.0.0.0/8' });
  });

  it('edits an expression as code', () => {
    render(<SettingsForm {...props} settings={[{ ...base, name: 'START', type: 'expr', inherited: '$(START)' }]} />);
    expect(screen.getByLabelText('START').tagName).toBe('TEXTAREA');
    type('START', '');
    expect(screen.getByLabelText('START')).toHaveAccessibleDescription(/may not be empty/);
    type('START', '$(START) && Owner == "x"');
    save();
    expect(saved()).toEqual({ START: '$(START) && Owner == "x"' });
  });

  it('tests a central manager from the service', async () => {
    const result: TestResult = { ok: false, text: 'cm.example.org cannot be reached from the fleet service.', steps: [{ ok: false, text: 'Port 9618 refuses connections.' }] };
    props.onTest.mockResolvedValue(result);
    render(<SettingsForm {...props} settings={[{ ...base, name: 'CONDOR_HOST', type: 'string', kind: 'pool', inherited: 'cm.example.org' }]} />);
    await act(async () => fireEvent.click(screen.getByRole('button', { name: 'Test' })));
    expect(props.onTest).toHaveBeenCalledWith('CONDOR_HOST', 'cm.example.org');
    expect(screen.getByText(result.text)).toBeInTheDocument();
    expect(screen.getByText('Port 9618 refuses connections.')).toBeInTheDocument();
    // The result is of the value that was tested.
    type('CONDOR_HOST', 'cm2.example.org');
    expect(screen.queryByText(result.text)).toBeNull();
    props.onTest.mockRejectedValue(new ApiError(422, 'invalid', 'Not tested.', [{ variable: 'CONDOR_HOST', reason: 'is not one host' }]));
    await act(async () => fireEvent.click(screen.getByRole('button', { name: 'Test' })));
    expect(screen.getByRole('alert')).toHaveTextContent('Not tested. is not one host');
  });

  it('offers no test to who may not change the value', () => {
    render(<SettingsForm {...props} settings={[{ ...base, name: 'CONDOR_HOST', type: 'string', kind: 'pool', inherited: 'cm.example.org', editable: false }]} />);
    expect(screen.queryByRole('button', { name: 'Test' })).toBeNull();
  });

  it('forgets what was typed when going back to the value before', () => {
    const settings: Setting[] = [
      { ...base, name: 'StartIdleTime', kind: 'duration', inherited: '900', own: '600', min: undefined, max: undefined },
      { ...base, name: 'RESERVED_MEMORY', kind: 'megabytes', inherited: '1024', own: '2048', min: undefined, max: undefined },
      { ...base, name: 'NETS', type: 'string', kind: 'networks', inherited: '', own: '10.0.0.0/8' },
    ];
    render(<SettingsForm {...props} settings={settings} />);
    type('StartIdleTime', 'soon');
    type('RESERVED_MEMORY', 'lots');
    type('NETS', 'lab');
    fireEvent.keyDown(screen.getByLabelText('NETS'), { key: 'Enter' });
    for (const name of ['StartIdleTime', 'RESERVED_MEMORY', 'NETS']) expect(screen.getByLabelText(name), name).toBeInvalid();
    expect(screen.getByText('Fix StartIdleTime, RESERVED_MEMORY, NETS first.')).toBeInTheDocument();
    for (const b of screen.getAllByRole('button', { name: 'Use the release default' })) fireEvent.click(b);
    for (const name of ['StartIdleTime', 'RESERVED_MEMORY', 'NETS']) expect(screen.getByLabelText(name), name).toBeValid();
    expect(screen.getByLabelText('StartIdleTime')).toHaveValue('15m');
    expect(screen.getByLabelText('RESERVED_MEMORY')).toHaveValue(1);
    expect(screen.getByLabelText('NETS')).toHaveValue('');
    expect(screen.queryByText(/first\.$/)).toBeNull();
    save();
    expect(saved()).toEqual({ StartIdleTime: null, RESERVED_MEMORY: null, NETS: null });
  });

  it('lets an owner remove a value they may no longer set', () => {
    const s: Setting = { ...base, editable: false, removable: true, own: '4', set_by: 'Olive', unused: 'The profile no longer lets the owner set this.' };
    render(<SettingsForm {...props} settings={[s, { ...base, name: 'staffs', editable: false, removable: false, own: '3' }]} />);
    expect(screen.getByLabelText('workers').tagName).toBe('OUTPUT');
    expect(screen.queryByRole('button', { name: /Remove the value of staffs|Use the release default/ })).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: 'Remove the value of workers' }));
    save();
    expect(saved()).toEqual({ workers: null });
  });

  it('discards what was typed', () => {
    render(<SettingsForm {...props} settings={[{ ...base, name: 'StartIdleTime', kind: 'duration', inherited: '900' }]} />);
    type('StartIdleTime', 'soon');
    fireEvent.click(screen.getByRole('button', { name: 'Discard changes' }));
    expect(screen.getByLabelText('StartIdleTime')).toHaveValue('15m');
    expect(screen.getByLabelText('StartIdleTime')).toBeValid();
  });
});
