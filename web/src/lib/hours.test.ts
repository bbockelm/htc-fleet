import { describe, expect, it } from 'vitest';
import cases from '../../../internal/lending/testdata/vectors.json';
import { describeHours, hoursPresets, hoursProblem, hoursRows, hoursWithin, parseHours, rowsHours, spans, type HoursRow } from './hours';

interface Vector {
  text: string;
  spans?: [number, number][];
  error?: string;
}

const vectors = cases.cases as Vector[];

describe('lending hours', () => {
  it('reads the values as the service and the machine do', () => {
    expect(vectors.length).toBeGreaterThan(20);
    for (const v of vectors) {
      const got = parseHours(v.text);
      if (v.error !== undefined) expect(got.error, v.text).toBe(v.error);
      else expect(got.minutes && spans(got.minutes), v.text).toEqual(v.spans);
    }
  });

  it('says what is wrong as a sentence', () => {
    expect(hoursProblem('Mon-Fri 18:00-08:00')).toBe('');
    expect(hoursProblem('Mon 25:00-08:00')).toBe('"25:00" is not a time of day; write 00:00 to 23:59.');
    expect(hoursProblem('Mon,')).toBe('An entry is empty; remove the extra comma.');
  });

  it('reads them in words', () => {
    for (const [text, words] of [
      ['Mon-Fri 18:00-08:00, Sat-Sun', 'Weekdays 6 pm to 8 am; all weekend'],
      ['', 'At any hour'],
      ['never', 'Never'],
      ['mon', 'All day Monday'],
      ['Mon-Fri', 'All day on weekdays'],
      ['Mon-Sun', 'All week'],
      ['Fri-Mon', 'All day Friday to Monday'],
      ['Sat-Sun 09:30-12:00', 'Weekends 9:30 am to noon'],
      ['Mon-Sun 22:00-00:00', 'Every day 10 pm to midnight'],
      ['Tue-Thu 00:15-12:45', 'Tuesday to Thursday 12:15 am to 12:45 pm'],
      ['Wed 08:00-08:00', 'Wednesday 8 am to 8 am the next day'],
      ['Mon 18:00', ''],
    ]) {
      expect(describeHours(text), text).toBe(words);
    }
  });

  it('compares them with a limit', () => {
    const limit = 'Mon-Fri 18:00-08:00, Sat-Sun';
    expect(hoursWithin('Sat-Sun', limit)).toBe(true);
    expect(hoursWithin('Mon-Fri 20:00-06:00', limit)).toBe(true);
    expect(hoursWithin('never', limit)).toBe(true);
    expect(hoursWithin('Sun 20:00-06:00', limit)).toBe(false);
    expect(hoursWithin('', limit)).toBe(false);
    expect(hoursWithin('Monday', limit)).toBe(false);
    expect(hoursWithin('Mon 09:00-17:00', '')).toBe(true);
  });

  it('reads every value it can as rows, and writes the rows as the same hours', () => {
    for (const v of vectors) {
      const choice = hoursRows(v.text);
      if (v.error !== undefined) {
        expect(choice, v.text).toBeNull();
        continue;
      }
      expect(choice, v.text).not.toBeNull();
      if (choice!.mode !== 'some') {
        expect(choice!.mode === 'never' ? 'never' : '', v.text).toBe(v.text.trim().toLowerCase());
        continue;
      }
      const back = rowsHours(choice!.rows);
      expect(back.error, v.text).toBeUndefined();
      expect(spans(parseHours(back.value!).minutes!), `${v.text} -> ${back.value}`).toEqual(v.spans);
      // And the rows of what was written are the same rows.
      expect(hoursRows(back.value!), back.value).toEqual(choice);
    }
  });

  it('puts the days of entries at the same times in one row', () => {
    const row = (days: string, allDay: boolean, from = '', to = ''): HoursRow => ({ days: [...days].map((d) => d === 'x'), allDay, from, to });
    expect(hoursRows('Mon-Fri 18:00-08:00, Sat-Sun')).toEqual({ mode: 'some', rows: [row('xxxxx..', false, '18:00', '08:00'), row('.....xx', true)] });
    expect(hoursRows('Mon 9:00-17:00, wed 09:00-17:00, Fri-Mon')).toEqual({ mode: 'some', rows: [row('x.x....', false, '09:00', '17:00'), row('x...xxx', true)] });
    expect(hoursRows('Mon 18:00-00:00')).toEqual({ mode: 'some', rows: [row('x......', false, '18:00', '00:00')] });
    expect(hoursRows(' Never ')).toEqual({ mode: 'never' });
    expect(hoursRows('')).toEqual({ mode: 'always' });
    expect(hoursRows('Mon 18:00')).toBeNull();
  });

  it('writes rows with ranges of days where the days follow each other', () => {
    const row = (days: string, from = '', to = ''): HoursRow => ({ days: [...days].map((d) => d === 'x'), allDay: from === '', from, to });
    for (const [rows, text] of [
      [[row('xxxxx..', '18:00', '08:00'), row('.....xx')], 'Mon-Fri 18:00-08:00, Sat-Sun'],
      [[row('xxxxxxx')], 'Mon-Sun'],
      [[row('x.x....', '18:00', '22:00')], 'Mon 18:00-22:00, Wed 18:00-22:00'],
      [[row('xx...xx', '20:00', '04:00')], 'Sat-Tue 20:00-04:00'],
      [[row('x.x.x.x')], 'Mon, Wed, Fri, Sun'],
      [[row('x.....x')], 'Mon, Sun'],
      [[row('x...xxx')], 'Fri-Mon'],
      [[row('......x')], 'Sun'],
      [[row('.......'), row('...x...', '09:00', '09:00')], 'Thu 09:00-09:00'],
    ] as [HoursRow[], string][]) {
      expect(rowsHours(rows), text).toEqual({ value: text });
    }
  });

  it('says what a row is missing', () => {
    const days = [true, false, false, false, false, false, false];
    expect(rowsHours([])).toEqual({ error: 'Choose at least one day.' });
    expect(rowsHours([{ days: Array<boolean>(7).fill(false), allDay: true, from: '', to: '' }])).toEqual({ error: 'Choose at least one day.' });
    expect(rowsHours([{ days, allDay: false, from: '18:00', to: '' }])).toEqual({ error: 'Give each row a time to start and a time to end, or choose All day.' });
    // A row without a day is left out, whatever its times.
    expect(rowsHours([{ days, allDay: true, from: '', to: '' }, { days: Array<boolean>(7).fill(false), allDay: false, from: '', to: '' }])).toEqual({ value: 'Mon' });
  });

  it('has presets that read as rows', () => {
    for (const [, text] of hoursPresets) {
      const choice = hoursRows(text);
      expect(choice?.mode, text).toBe('some');
      expect(choice?.mode === 'some' && rowsHours(choice.rows).value, text).toBe(text);
    }
  });
});
