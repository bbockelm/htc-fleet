import { describe, expect, it } from 'vitest';
import type { Setting } from './api';
import { fits, formatDuration, formatMegabytes, ipv4Only, networkProblem, parseDuration, parseSize, patternProblem, problem, rangeText, show } from './values';

const base: Setting = { name: 'x', type: 'int', inherited: null, from: '', own: null, editable: true, owner_may_set: true };

describe('durations', () => {
  it('are shown as Go shows them, without the parts that are zero', () => {
    expect(formatDuration(0)).toBe('0s');
    expect(formatDuration(90)).toBe('1m30s');
    expect(formatDuration(900)).toBe('15m');
    expect(formatDuration(14280)).toBe('3h58m');
    expect(formatDuration(86400)).toBe('24h');
    expect(formatDuration(3601)).toBe('1h1s');
  });
  it('are read as Go reads them, or as seconds', () => {
    expect(parseDuration('90s')).toEqual({ value: '90' });
    expect(parseDuration('15m')).toEqual({ value: '900' });
    expect(parseDuration('2h30m')).toEqual({ value: '9000' });
    expect(parseDuration(' 1h 0m 5s ')).toEqual({ value: '3605' });
    expect(parseDuration('1.5h')).toEqual({ value: '5400' });
    expect(parseDuration('300')).toEqual({ value: '300' });
    expect(parseDuration('0')).toEqual({ value: '0' });
    expect(parseDuration('1.5s').error).toMatch(/whole number of seconds/);
    expect(parseDuration('soon').error).toMatch(/not a duration/);
    expect(parseDuration('15 minutes').error).toMatch(/not a duration/);
    expect(parseDuration('1d').error).toMatch(/not a duration/);
    expect(parseDuration('').error).toMatch(/Give a duration/);
    expect(parseDuration('2000ms')).toEqual({ value: '2' });
  });
  it('are refused clearly when they cannot be stored', () => {
    expect(parseDuration('500ms').error).toBe('500ms is not a whole number of seconds.');
    expect(parseDuration('277777.77777h').error).toBe('277777.77777h is not a whole number of seconds.');
    expect(parseDuration('0.1h')).toEqual({ value: '360' });
    expect(parseDuration('1500ms').error).toBe('1500ms is not a whole number of seconds.');
    expect(parseDuration('+5m').error).toBe('Write the duration without a sign, such as 90s, 15m or 2h30m.');
    expect(parseDuration('-5m').error).toBe('Write the duration without a sign, such as 90s, 15m or 2h30m.');
    expect(parseDuration('99999999999999999999999').error).toBe('99999999999999999999999 is too long.');
    expect(parseDuration('9999999999999999h').error).toBe('9999999999999999h is too long.');
    expect(parseDuration(`${'9'.repeat(400)}s`).error).toMatch(/is too long\.$/);
    for (const t of ['99999999999999999999999', '9999999999999999h', `${'9'.repeat(400)}s`]) expect(parseDuration(t).error ?? '', t).not.toMatch(/e\+/i);
  });
  it('that the page cannot read are shown as they are', () => {
    expect(show({ type: 'int', kind: 'duration' }, '900')).toBe('15m');
    expect(show({ type: 'int', kind: 'duration' }, '15 * $(MINUTE)')).toBe('15 * $(MINUTE)');
  });
});

describe('sizes', () => {
  it('count 1024 MB to the GB, as HTCondor does', () => {
    expect(formatMegabytes(24576)).toBe('24 GB');
    expect(formatMegabytes(1536)).toBe('1536 MB');
    expect(formatMegabytes(1048576)).toBe('1 TB');
    expect(parseSize('32', 'GB')).toEqual({ value: '32768' });
    expect(parseSize('1.5', 'GB')).toEqual({ value: '1536' });
    expect(parseSize('512', 'MB')).toEqual({ value: '512' });
    expect(parseSize('2 GiB')).toEqual({ value: '2048' });
    expect(parseSize('2G', 'MB')).toEqual({ value: '2048' });
    expect(parseSize('1 TB')).toEqual({ value: '1048576' });
    expect(parseSize('0.3', 'MB').error).toMatch(/whole number of MB/);
    expect(parseSize('lots').error).toMatch(/not an amount/);
    expect(parseSize('-1', 'GB').error).toMatch(/not an amount/);
    expect(parseSize('99999999999999999999', 'GB').error).toBe('99999999999999999999 is too large.');
  });
  it('say their range in sizes', () => {
    expect(rangeText({ ...base, kind: 'megabytes', min: 1024 })).toBe('At least 1 GB.');
    expect(rangeText({ ...base, kind: 'megabytes', min: 512, max: 16384 })).toBe('From 512 MB to 16 GB.');
    expect(rangeText({ ...base, kind: 'duration', min: 60, max: 86400 })).toBe('From 1m to 24h.');
    expect(rangeText({ ...base, min: 1, max: 16 })).toBe('A whole number from 1 to 16.');
    expect(problem({ ...base, kind: 'megabytes', min: 1024 }, '512')).toBe('At least 1 GB.');
    expect(problem({ ...base, kind: 'megabytes', min: 1024 }, '2048')).toBe('');
  });
});

describe('networks', () => {
  it('are IPv4 or IPv6, with a length or not', () => {
    expect(networkProblem('10.0.0.0/08')).not.toBe('');
    for (const n of ['10.1.0.0/16', '192.168.1.5', '0.0.0.0/0', '2001:db8::/32', '::1', 'fe80::1/64', '2001:db8:0:0:0:0:0:1']) expect(networkProblem(n), n).toBe('');
    for (const n of ['10.300.0.0/16', '10.1.0/16', '10.1.0.0/33', '10.1.0.0/', '010.1.0.0', '2001:db8::/129', 'gggg::1', '::ffff:10.0.0.1', 'example.org', '10.0.0.1/8/8', '1:2:3'])
      expect(networkProblem(n), n).toMatch(/is not an IPv4 or IPv6 network/);
  });
  it('fit the release as a list', () => {
    const s: Setting = { ...base, type: 'string', kind: 'networks', pattern: '([0-9.]+(/[0-9]+)?(,[0-9.]+(/[0-9]+)?)*)?' };
    expect(problem(s, '10.1.0.0/16,192.168.1.5')).toBe('');
    expect(problem(s, '')).toBe('');
    expect(problem(s, '2001:db8::/32')).toBe('This setting takes IPv4 networks only.');
    expect(problem({ ...s, pattern: '[0-9.,/:a-f]{0,20}' }, '10.1.0.0/16,10.2.0.0/16,10.3.0.0/16')).toMatch(/does not fit. It must match \[0-9/);
    expect(problem(s, '10.300.0.0/16')).toMatch(/is not an IPv4 network,/);
    expect(show(s, '10.1.0.0/16,192.168.1.5')).toBe('10.1.0.0/16, 192.168.1.5');
    expect(show(s, '')).toBe('none');
  });
  it('take IPv4 only when the release refuses IPv6', () => {
    const s: Setting = { ...base, type: 'string', kind: 'networks', pattern: '[0-9.,/]*' };
    expect(ipv4Only(s)).toBe(true);
    expect(ipv4Only({ pattern: undefined })).toBe(false);
    expect(ipv4Only({ pattern: '[0-9A-Fa-f.:,/]*' })).toBe(false);
    // One that takes some IPv6 is not IPv4 only; what it refuses does not fit.
    for (const pattern of ['([0-9.]+(/[0-9]+)?|fd00::/8)(,([0-9.]+(/[0-9]+)?|fd00::/8))*', '[0-9.,/]*|::/0']) {
      expect(ipv4Only({ pattern }), pattern).toBe(false);
      expect(problem({ ...s, pattern }, '2001:db8::/32'), pattern).toMatch(/does not fit/);
    }
    expect(problem(s, '2001:db8::/32')).toBe('This setting takes IPv4 networks only.');
    expect(problem(s, 'lab')).toBe('lab is not an IPv4 network, such as 10.1.0.0/16 or 192.168.1.5.');
    expect(networkProblem('lab', true)).not.toMatch(/IPv6|2001/);
  });
});

describe('patterns', () => {
  it('are named only when a value does not fit', () => {
    const s: Setting = { ...base, type: 'string', pattern: 'docker://[a-z0-9][A-Za-z0-9._:/@-]+' };
    expect(patternProblem(s, 'docker://ghcr.io/x')).toBe('');
    expect(patternProblem(s, 'ghcr.io/x')).toBe('ghcr.io/x does not fit. It must match docker://[a-z0-9][A-Za-z0-9._:/@-]+');
    expect(patternProblem({ ...s, pattern: undefined }, 'a b')).toBe('Only letters, digits and . _ : / @ , + - are allowed.');
    // in full, not in part
    expect(fits('[a-z]+', 'abc1')).toBe(false);
    // one that this browser cannot read is left to the service
    expect(fits('(?P<x>a)', 'b')).toBe(true);
  });
});
