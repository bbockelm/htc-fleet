import { renderHook } from '@testing-library/react';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { api, ApiError } from './api';
import { ago, count, fromLocal, lasting, memory, personText, shortImage, shortKey, shortPrincipal, size, toLocal } from './format';
import { useResolvedParams } from './useResolvedParams';

const nav = vi.hoisted(() => ({ params: {} as Record<string, string>, path: '/' }));
vi.mock('next/navigation', () => ({ useParams: () => nav.params, usePathname: () => nav.path }));

describe('format', () => {
  it('says how long something lasts', () => {
    expect([lasting(14 * 86_400), lasting(86_400), lasting(7200), lasting(90), lasting(1)]).toEqual(['14 days', '1 day', '2 hours', '2 minutes', '1 minute']);
  });
  it('says how long ago', () => {
    const now = Date.parse('2026-05-01T12:00:00Z');
    expect(ago(null, now)).toBe('never');
    expect(ago('2026-05-01T11:59:40Z', now)).toBe('just now');
    expect(ago('2026-05-01T11:59:10Z', now)).toBe('1 minute ago');
    expect(ago('2026-05-01T10:00:00Z', now)).toBe('2 hours ago');
    expect(ago('2026-04-28T12:00:00Z', now)).toBe('3 days ago');
  });
  it('shortens', () => {
    expect(count(1, 'machine')).toBe('1 machine');
    expect(count(0, 'machine')).toBe('0 machines');
    expect(memory(131072)).toBe('128 GB');
    expect(shortKey('0123456789abcdef0123')).toBe('0123 4567 89ab cdef');
    expect(shortImage('docker.io/a/b@sha256:00')).toBe('docker.io/a/b');
  });
  it('shortens a principal to the end of its subject', () => {
    expect(shortPrincipal('https://cilogon.org,http://cilogon.org/serverA/users/12345')).toBe('12345');
    expect(shortPrincipal('http://localhost:1,olive')).toBe('olive');
    expect(shortPrincipal('f81d4fae-7dec-11d0-a765-00a0c91e6bf6')).toBe('…00a0c91e6bf6');
    expect(personText({ principal: 'i,http://x/users/7', name: 'Olive', email: 'o@x.org', eppn: 'o@x.org' })).toBe('Olive (o@x.org, identifier 7)');
    expect(personText({ name: 'Stan' })).toBe('Stan');
    expect(personText({}, 'someone')).toBe('someone');
    expect(personText({})).toBe('somebody');
    expect(personText({ principal: 'i,http://x/users/7' })).toBe('identifier 7');
  });
});

describe('times in fields', () => {
  it('turns them into UTC and back', () => {
    const at = fromLocal('2026-05-01T12:30');
    expect(at).toBe(new Date(2026, 4, 1, 12, 30).toISOString().replace('.000Z', 'Z'));
    expect(toLocal(at)).toBe('2026-05-01T12:30');
    expect(fromLocal('')).toBe('');
    expect(toLocal('nonsense')).toBe('');
  });
  it('shows sizes', () => {
    expect([999, 12_345, 5_240_000].map(size)).toEqual(['999 B', '12 kB', '5.2 MB']);
  });
});

describe('useResolvedParams', () => {
  it.each([
    ['a direct load', { id: '_' }, 'h-1'],
    ['a click in the application', { id: 'h-1' }, 'h-1'],
  ])('finds the machine after %s', (_, params, want) => {
    nav.params = params;
    nav.path = '/machines/h-1';
    expect(renderHook(() => useResolvedParams<{ id: string }>('/machines/[id]')).result.current.id).toBe(want);
  });
});

describe('api', () => {
  const answer = (status: number, body: unknown) => new Response(JSON.stringify(body), { status });
  const fetch = vi.fn<typeof globalThis.fetch>();
  beforeEach(() => {
    fetch.mockReset();
    vi.stubGlobal('fetch', fetch);
  });
  it('sends the session token with a change, and only there', async () => {
    fetch.mockResolvedValueOnce(answer(200, { signed_in: true, csrf: 'abc' }));
    await api.session();
    expect(fetch.mock.calls[0][1]?.headers).toEqual({});
    fetch.mockResolvedValueOnce(answer(200, {}));
    await api.setLabel('h/1', 'x');
    const [url, init] = fetch.mock.calls[1];
    expect(url).toBe('/web/v1/machines/h%2F1/label');
    expect(init?.headers).toMatchObject({ 'X-CSRF-Token': 'abc' });
    expect(init?.body).toBe('{"label":"x"}');
  });
  it('reports what the service said', async () => {
    fetch.mockResolvedValueOnce(answer(400, { error: 'invalid', message: 'No.', problems: [{ variable: 'a', reason: 'bad' }] }));
    const err = await api.setValues('h', { a: '1' }).catch((e) => e);
    expect(err).toBeInstanceOf(ApiError);
    expect(err).toMatchObject({ status: 400, code: 'invalid', message: 'No.', problems: [{ variable: 'a', reason: 'bad' }] });
  });
  it('copes with an answer that is not JSON', async () => {
    fetch.mockResolvedValueOnce(new Response('<html>', { status: 502 }));
    await expect(api.fleet()).rejects.toThrow('Something went wrong');
    fetch.mockRejectedValueOnce(new TypeError('network'));
    await expect(api.fleet()).rejects.toThrow('cannot be reached');
  });
});
