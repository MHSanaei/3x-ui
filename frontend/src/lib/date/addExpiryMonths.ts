import dayjs, { type Dayjs } from 'dayjs';

import type { CalendarKind } from '@/utils';

const isJalaliLeap = (year: number): boolean => ((year - 979) % 33) % 4 === 1;

export function jalaliMonthLength(year: number, month: number): number {
  if (month < 7) return 31;
  if (month < 12) return 30;
  return isJalaliLeap(year) ? 30 : 29;
}

export function gregorianToJalali(gy: number, gm: number, gd: number) {
  const g_d_m = [0, 31, 59, 90, 120, 151, 181, 212, 243, 273, 304, 334];
  let jy = gy <= 1600 ? 0 : 979;
  gy -= gy <= 1600 ? 621 : 1600;
  const gy2 = gm > 2 ? gy + 1 : gy;
  let days =
    365 * gy +
    Math.floor((gy2 + 3) / 4) -
    Math.floor((gy2 + 99) / 100) +
    Math.floor((gy2 + 399) / 400) -
    80 +
    gd +
    g_d_m[gm - 1];
  jy += 33 * Math.floor(days / 12053);
  days %= 12053;
  jy += 4 * Math.floor(days / 1461);
  days %= 1461;
  if (days > 365) {
    jy += Math.floor((days - 1) / 365);
    days = (days - 1) % 365;
  }
  const jm = days < 186 ? 1 + Math.floor(days / 31) : 7 + Math.floor((days - 186) / 30);
  const jd = 1 + (days < 186 ? days % 31 : (days - 186) % 30);
  return { jy, jm, jd };
}

export function jalaliToGregorian(jy: number, jm: number, jd: number) {
  let gy = jy <= 979 ? 621 : 1600;
  jy -= jy <= 979 ? 0 : 979;
  let days =
    365 * jy +
    Math.floor(jy / 33) * 8 +
    Math.floor(((jy % 33) + 3) / 4) +
    78 +
    jd +
    (jm < 7 ? (jm - 1) * 31 : (jm - 7) * 30 + 186);
  gy += 400 * Math.floor(days / 146097);
  days %= 146097;
  let leap = true;
  if (days >= 36525) {
    days--;
    gy += 100 * Math.floor(days / 36524);
    days %= 36524;
    if (days >= 365) days++;
    else leap = false;
  }
  gy += 4 * Math.floor(days / 1461);
  days %= 1461;
  if (days >= 366) {
    leap = false;
    days--;
    gy += Math.floor(days / 365);
    days %= 365;
  }
  const sal_a = [
    0,
    31,
    leap || (gy % 100 !== 0 && gy % 4 === 0) || gy % 400 === 0 ? 29 : 28,
    31,
    30,
    31,
    30,
    31,
    31,
    30,
    31,
    30,
    31,
  ];
  let gm = 0;
  for (gm = 0; gm < 13 && days >= sal_a[gm]; gm++) days -= sal_a[gm];
  return { gy, gm, gd: days + 1 };
}

export function addExpiryMonths(
  base: Dayjs,
  months: number,
  calendar: CalendarKind = 'gregorian',
): Dayjs {
  if (calendar === 'gregorian') return base.add(months, 'month');

  const j = gregorianToJalali(base.year(), base.month() + 1, base.date());
  let month = j.jm - 1 + months;
  let year = j.jy;
  while (month < 0) {
    year--;
    month += 12;
  }
  while (month >= 12) {
    year++;
    month -= 12;
  }
  const day = Math.min(j.jd, jalaliMonthLength(year, month + 1));
  const g = jalaliToGregorian(year, month + 1, day);
  return dayjs(
    new Date(g.gy, g.gm - 1, g.gd, base.hour(), base.minute(), base.second(), base.millisecond()),
  );
}
