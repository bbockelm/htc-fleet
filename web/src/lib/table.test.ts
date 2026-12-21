import { describe, expect, it } from 'vitest';
import { choices, choose, compare, compareVersions, type Rules, type View } from './table';

const view = (v: Record<string, string>): View => ({ get: (k) => v[k] ?? '', set: () => {} });

describe('compareVersions', () => {
  it('goes by the numbers', () => {
    const sorted = ['v1.2.0', 'v1.10.0', 'v1.9.9', '1.2.0-rc2', 'v1.2.0-rc10', 'v1.2.0-rc1', 'v0.9'].sort(compareVersions);
    expect(sorted).toEqual(['v0.9', 'v1.2.0-rc1', '1.2.0-rc2', 'v1.2.0-rc10', 'v1.2.0', 'v1.9.9', 'v1.10.0']);
    expect(['sample 1.10', 'sample 1.9', 'other 2.0'].sort(compareVersions)).toEqual(['other 2.0', 'sample 1.9', 'sample 1.10']);
  });
});

describe('compare', () => {
  it('goes by value, with empty ones last either way', () => {
    const sorted = (kind: Parameters<typeof compare>[0], list: (string | number | null)[], down: boolean) => [...list].sort((a, b) => compare(kind, a, b, down));
    expect(sorted('number', [10, 9, null, 100], false)).toEqual([9, 10, 100, null]);
    expect(sorted('number', [10, 9, null, 100], true)).toEqual([100, 10, 9, null]);
    // Both are the same moment apart by an hour, though not as text.
    expect(sorted('time', ['2026-05-01T12:00:00+02:00', '2026-05-01T11:00:00Z'], true)).toEqual(['2026-05-01T11:00:00Z', '2026-05-01T12:00:00+02:00']);
    expect(sorted('text', ['lab 10', 'Lab 9', ''], false)).toEqual(['Lab 9', 'lab 10', '']);
  });
});

interface Row {
  name: string;
  owner: string;
  tags: string[];
  size: number;
}
const rows: Row[] = Array.from({ length: 120 }, (_, i) => ({ name: `m${i}`, owner: i % 2 ? 'Olive' : 'Otto', tags: i % 3 ? ['a'] : ['a', 'b'], size: i }));
const rules: Rules<Row> = {
  sort: 'name',
  columns: [
    { key: 'name', head: 'Name', cell: (r) => r.name, sort: (r) => r.name },
    { key: 'size', head: 'Size', kind: 'number', cell: (r) => r.size, sort: (r) => r.size },
    { key: 'plain', head: 'Plain', cell: () => '' },
  ],
  filters: [
    { key: 'owner', head: 'Owner', values: (r) => r.owner },
    { key: 'tag', head: 'Tag', values: (r) => r.tags },
  ],
  words: (r) => [r.name, r.owner],
};

describe('choose', () => {
  it('combines filters and words', () => {
    const got = choose(rows, rules, view({ owner: 'Olive', tag: 'b', q: 'OLIVE m1' }), 50);
    expect(got.rows.map((r) => r.name)).toEqual(['m15', 'm105', 'm111', 'm117']);
    expect(choose(rows, rules, view({ q: 'olive otto' }), 50)).toMatchObject({ rows: [], matching: 0, pages: 1 });
  });
  it('sorts and gives a page', () => {
    const got = choose(rows, rules, view({ sort: '-size', page: '3' }), 50);
    expect(got).toMatchObject({ matching: 120, page: 3, pages: 3 });
    expect(got.rows.map((r) => r.size)).toEqual(Array.from({ length: 20 }, (_, i) => 19 - i));
  });
  it('keeps the rows that come last after the others, however they are sorted', () => {
    const last: Rules<Row> = { ...rules, last: (r) => r.size % 50 === 7 };
    for (const sort of ['name', '-name', 'size', '-size', 'plain']) {
      const got = choose(rows, last, view({ sort }), 200).rows.map((r) => r.size);
      expect(got.slice(-3).sort((a, b) => a - b), sort).toEqual([7, 57, 107]);
      expect(got).toHaveLength(120);
    }
  });
  it('makes do with an address that makes no sense', () => {
    expect(choose(rows, rules, view({ sort: 'plain', page: '-4' }), 50).rows[0].name).toBe('m0');
    expect(choose(rows, rules, view({ sort: '-nothing', page: 'x' }), 50).page).toBe(1);
    expect(choose(rows, rules, view({ page: '99' }), 50).page).toBe(3);
  });
});

describe('choices', () => {
  it('lists what there is, and what was chosen', () => {
    expect(choices(rows, rules.filters![0], 'Gone')).toEqual(['Gone', 'Olive', 'Otto']);
    expect(choices(rows, rules.filters![1], '')).toEqual(['a', 'b']);
  });
});
