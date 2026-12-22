import { describe, expect, it } from 'vitest';
import cases from '../../../internal/lending/testdata/vectors.json';
import { describeHours, hoursProblem, hoursWithin, parseHours, spans } from './hours';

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
});
