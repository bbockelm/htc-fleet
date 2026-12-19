import { describe, expect, it } from 'vitest';
import type { Setting, SettingLimit } from './api';
import { covered, effectNote, limitNote, limitProblem, parseNet, within } from './limits';

const order = ['none', 'vpn', 'nat'];
const lim = (way: SettingLimit['way'], value: string, binds = true): SettingLimit => ({ way, value, binds, ...(way === 'order' ? { order } : {}) });
const setting = (s: Partial<Setting>): Setting => ({ name: 'x', inherited: null, from: 'profile', own: null, editable: true, owner_may_set: true, ...s });

describe('limits', () => {
  it.each([
    ['at_least', '120', '120', true],
    ['at_least', '120', '600', true],
    ['at_least', '120', '60', false],
    ['at_least', '120', 'soon', false],
    ['at_most', '3600', '0', true],
    ['at_most', '3600', '3601', false],
    ['order', 'vpn', 'none', true],
    ['order', 'vpn', 'vpn', true],
    ['order', 'vpn', 'nat', false],
    ['order', 'none', 'vpn', false],
    ['order', 'vpn', 'other', false],
    ['subset', '10.0.0.0/8,2001:db8::/32', '', true],
    ['subset', '10.0.0.0/8,2001:db8::/32', '10.1.0.0/16, 10.1.2.3', true],
    ['subset', '10.0.0.0/8,2001:db8::/32', '2001:db8:1::/48,2001:db8::1', true],
    ['subset', '10.0.0.0/8,2001:db8::/32', '8.0.0.0/6', false],
    ['subset', '10.0.0.0/8,2001:db8::/32', '10.0.0.0/7', false],
    ['subset', '10.0.0.0/8,2001:db8::/32', '2001:db8::/31', false],
    ['subset', '10.0.0.0/8,2001:db8::/32', '::/0', false],
    ['subset', '10.0.0.0/8,2001:db8::/32', '::ffff:10.0.0.1', false],
    ['subset', '10.0.0.0/25,10.0.0.128/25', '10.0.0.0/24', true],
    ['subset', '', '10.0.0.1', false],
    ['superset', '192.168.0.0/16,fd00::/8', '192.168.0.0/16,fd00::/8,172.16.0.0/12', true],
    ['superset', '192.168.0.0/16,fd00::/8', '192.168.0.0/17,192.168.128.0/17,fc00::/7', true],
    ['superset', '192.168.0.0/16,fd00::/8', '192.168.0.0/17,fd00::/8', false],
    ['superset', '192.168.0.0/16,fd00::/8', '', false],
    ['superset', '', '10.0.0.0/8', true],
  ] as const)('%s %s: %s is within: %s', (way, value, v, ok) => {
    expect(within(lim(way, value), v)).toBe(ok);
  });

  it('read networks as the service does', () => {
    expect(parseNet('10.1.2.3/16')).toEqual({ n: 0x0a010000n, bits: 16, len: 32 });
    expect(parseNet('2001:db8::1')?.bits).toBe(128);
    expect(parseNet('10.0.0.0/33')).toBeNull();
    expect(parseNet('010.0.0.0/8')).toBeNull();
    expect(parseNet('::ffff:1.2.3.4')).toBeNull();
    expect(covered(parseNet('fd00::/8')!, [parseNet('fd00::/9')!, parseNet('fd80::/9')!])).toBe(true);
    expect(covered(parseNet('fd00::/8')!, [parseNet('fd00::/9')!])).toBe(false);
    expect(covered(parseNet('10.0.0.0/8')!, [parseNet('::/0')!])).toBe(false);
  });

  it('say what the profile allows, as the service does', () => {
    const s = setting({ kind: 'duration', type: 'int', inherited: '120', limit: lim('at_least', '120') });
    expect(limitNote(s)).toBe('Profile: 2m. You may choose 2m or longer.');
    expect(limitNote({ ...s, limit: lim('at_least', '120', false) })).toBe('Profile: 2m. The owner may choose 2m or longer.');
    expect(limitProblem(s, '60')).toBe("The profile's value is 2m. You can only choose a value that gives the same or less: 2m or longer.");
    expect(limitProblem(s, '600')).toBe('');
    expect(limitProblem({ ...s, limit: lim('at_least', '120', false) }, '60')).toBe('');

    const mem = setting({ kind: 'megabytes', type: 'int', from: 'release', inherited: '24576', limit: lim('at_least', '24576') });
    expect(limitProblem(mem, '1024')).toBe('The default is 24 GB. You can only choose a value that gives the same or less: 24 GB or more.');
    const drain = setting({ kind: 'duration', type: 'int', inherited: '3600', limit: lim('at_most', '3600') });
    expect(limitProblem(drain, '7200')).toBe("The profile's value is 1h. You can only choose a value that gives the same or less: 1h or shorter.");
    const job = setting({ type: 'enum', enum: ['vpn', 'none'], inherited: 'vpn', limit: lim('order', 'vpn') });
    expect(limitProblem(job, 'nat')).toBe("The profile's value is vpn. You can only choose a value that gives the same or less: vpn or none.");
    const allowed = setting({ kind: 'networks', type: 'string', inherited: '10.0.0.0/8,2001:db8::/32', limit: lim('subset', '10.0.0.0/8,2001:db8::/32') });
    expect(limitProblem(allowed, '10.1.0.0/16,192.168.1.5')).toBe(
      "The profile's value is 10.0.0.0/8, 2001:db8::/32. You can only choose a value that gives the same or less: networks within these. 192.168.1.5 is not within it.",
    );
    const blocked = setting({ kind: 'networks', type: 'string', inherited: '192.168.0.0/16', limit: lim('superset', '192.168.0.0/16') });
    expect(limitProblem(blocked, '192.168.0.0/17')).toBe(
      "The profile's value is 192.168.0.0/16. You can only choose a value that gives the same or less: these networks and any others. 192.168.0.0/16 is missing.",
    );
  });

  it('say what is in effect when the machine gives more', () => {
    const s = setting({ kind: 'duration', type: 'int', inherited: '900', own: '600', effective: '900', limit: lim('at_least', '900') });
    expect(effectNote(s)).toBe("In effect: 15m, the profile's value. This machine's value, 10m, gives more than the profile allows.");
    const allowed = setting({ kind: 'networks', type: 'string', inherited: '10.1.2.0/24,10.2.0.0/16', own: '10.1.0.0/16', effective: '10.1.2.0/24', limit: lim('subset', '10.1.2.0/24,10.2.0.0/16') });
    expect(effectNote(allowed)).toBe("In effect: 10.1.2.0/24, what both allow. This machine's value, 10.1.0.0/16, gives more than the profile allows.");
    expect(effectNote({ ...s, effective: undefined })).toBe('');
  });
});
