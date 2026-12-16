import { renderHook } from '@testing-library/react';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { api, ApiError, type MachineSummary } from './api';
import { matches } from './filter';
import { ago, count, memory, shortImage, shortKey } from './format';
import { useResolvedParams } from './useResolvedParams';

const nav = vi.hoisted(() => ({ params: {} as Record<string, string>, path: '/' }));
vi.mock('next/navigation', () => ({ useParams: () => nav.params, usePathname: () => nav.path }));

describe('format', () => {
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

describe('matches', () => {
  const m = {
    id: 'h-1', label: 'Lab 4', hostname: 'lab4', owner: 'Olive', product: '', profile: 'default', release: 'sample 1.0', running: '',
    state: { key: 'running' }, agent: { version: '1.2.0', current: false },
  } as unknown as MachineSummary;
  it('wants every word and the state', () => {
    expect(matches(m, '', '')).toBe(true);
    expect(matches(m, 'olive SAMPLE', 'running')).toBe(true);
    expect(matches(m, 'olive other', '')).toBe(false);
    expect(matches(m, '', 'offline')).toBe(false);
    expect(matches(m, '', 'older')).toBe(true);
    expect(matches(m, '', 'update-failing')).toBe(false);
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
