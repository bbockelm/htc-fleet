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
    fireEvent.change(unit, { target: { value: 'MB' } });
    expect(amount).toHaveValue(32);
    expect(screen.getByRole('button', { name: 'Save' })).toBeDisabled(); // 32 MB is below 1 GB
    type('RESERVED_MEMORY', '2048');
    save();
    expect(saved()).toEqual({ RESERVED_MEMORY: '2048' });
  });

  it('holds networks one at a time', () => {
    const s: Setting = { ...base, name: 'NETS', type: 'string', kind: 'networks', pattern: '([0-9.]+(/[0-9]+)?(,[0-9.]+(/[0-9]+)?)*)?', inherited: '10.1.2.0/24', from: 'profile' };
    render(<SettingsForm {...props} settings={[s]} />);
    const list = screen.getByRole('list', { name: 'NETS: networks' });
    expect(within(list).getAllByRole('listitem').map((l) => l.textContent)).toEqual(['10.1.2.0/24×']);
    const field = screen.getByLabelText('NETS');
    type('NETS', '10.300.0.0/16');
    fireEvent.keyDown(field, { key: 'Enter' });
    expect(field).toHaveAccessibleDescription(/10.300.0.0\/16 is not an IPv4 or IPv6 network/);
    expect(screen.getByRole('button', { name: 'Save' })).toBeDisabled();
    type('NETS', '2001:db8::/32');
    fireEvent.click(screen.getByRole('button', { name: 'Add' }));
    expect(field).toHaveAccessibleDescription(/2001:db8::\/32 does not fit. It must match/);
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

  it('discards what was typed', () => {
    render(<SettingsForm {...props} settings={[{ ...base, name: 'StartIdleTime', kind: 'duration', inherited: '900' }]} />);
    type('StartIdleTime', 'soon');
    fireEvent.click(screen.getByRole('button', { name: 'Discard changes' }));
    expect(screen.getByLabelText('StartIdleTime')).toHaveValue('15m');
    expect(screen.getByLabelText('StartIdleTime')).toBeValid();
  });
});
