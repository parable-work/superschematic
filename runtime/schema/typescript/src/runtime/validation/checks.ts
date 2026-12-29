// What a @check answers for one value. The schema runtime's validator and
// the validators of every generated types package judge with this file, so
// the two never differ, and testdata/check_vectors.json holds it to the
// answers of the other languages and of the databases. It imports nothing.

/** How two values of a field compare. The field's declared type decides it. */
export type CheckKind = 'whole' | 'decimal' | 'float' | 'time' | 'day' | 'bool' | 'text' | 'id' | 'presence' | 'json';

/** What a test compares a field with: a value, or another field. */
export type CheckOperand = string | number | boolean | { readonly field: string };

/** The tests of one field, every one of which must hold. */
export interface CheckTest {
  readonly eq?: CheckOperand;
  readonly ne?: CheckOperand;
  readonly gt?: CheckOperand;
  readonly gte?: CheckOperand;
  readonly lt?: CheckOperand;
  readonly lte?: CheckOperand;
  readonly between?: readonly CheckOperand[];
  readonly in?: readonly CheckOperand[];
  readonly notIn?: readonly CheckOperand[];
  readonly isNull?: boolean;
}

/**
 * A condition over the fields of one value, all parts of which must hold:
 * tests by the field's key, and the groups allOf and anyOf (conditions)
 * and hasValue (keys).
 */
export interface CheckCondition {
  readonly [key: string]: CheckTest | CheckOperand | readonly CheckCondition[] | CheckHas;
}

/** Which of several fields have a value. Each list must hold. */
export interface CheckHas {
  readonly exactlyOne?: readonly string[];
  readonly allOrNone?: readonly string[];
}

/** A @check, each field by its key in the value. */
export interface Check {
  readonly name: string;
  readonly when?: CheckCondition;
  readonly require: CheckCondition;
  readonly message: string;
  /** How the values of each field the check reads compare. */
  readonly kinds?: Readonly<Record<string, CheckKind>>;
  /**
   * The class whose view the value is, when the check is that class's. What
   * a value of a view leaves out is unchanged and not empty, so the check
   * says nothing of one that lacks a key it reads.
   */
  readonly from?: string;
}

/** An error of a check: the key it stands under, its validator and its message. */
export interface CheckRefusal {
  readonly key: string;
  readonly validator: string;
  readonly message: string;
}

type Values = Readonly<Record<string, unknown>>;
type Kinds = Readonly<Record<string, CheckKind>>;

/**
 * Judges a value by each check and returns the errors of those that refuse
 * it, one under each field that require tests. errors are the errors of the
 * value's own fields: a check that reads a field with one is not judged,
 * since that field holds nothing to compare.
 */
export function refusedChecks(checks: readonly Check[], value: object, errors: object): CheckRefusal[] {
  const failed = new Set(Object.keys(errors).map((path) => /^[^.[]*/.exec(path)![0]));
  return checks
    .filter((check) => !Object.keys(check.kinds ?? {}).some((key) => failed.has(key)) && !checkHolds(check, value as Values))
    .flatMap((check) => [...testedKeys(check.require)].sort().map((key) => ({ key, validator: check.name, message: check.message })));
}

/** Whether a check allows a value: when does not hold for it, or require does. */
export function checkHolds(check: Check, value: Values): boolean {
  const kinds = check.kinds ?? {};
  if (check.from && Object.keys(kinds).some((key) => value[key] === undefined)) return true;
  return (check.when !== undefined && !holds(check.when, kinds, value)) || holds(check.require, kinds, value);
}

// The keys a condition tests. One that is only compared with is none.
function testedKeys(condition: CheckCondition, into: Set<string> = new Set()): Set<string> {
  for (const [key, part] of Object.entries(condition)) {
    if (key === 'allOf' || key === 'anyOf') (part as readonly CheckCondition[]).forEach((each) => testedKeys(each, into));
    else if (key === 'hasValue') hasLists(part as CheckHas).forEach(([, keys]) => keys.forEach((each) => into.add(each)));
    else into.add(key);
  }
  return into;
}

function hasLists(has: CheckHas): [string, readonly string[]][] {
  return Object.entries(has) as [string, readonly string[]][];
}

// An empty text and an empty list are values. null is one only in a field
// that holds any JSON.
function hasValue(key: string, kinds: Kinds, value: Values): boolean {
  return value[key] !== undefined && (value[key] !== null || kinds[key] === 'json');
}

function holds(condition: CheckCondition, kinds: Kinds, value: Values): boolean {
  return Object.entries(condition).every(([key, part]) => {
    if (key === 'allOf') return (part as readonly CheckCondition[]).every((each) => holds(each, kinds, value));
    if (key === 'anyOf') return (part as readonly CheckCondition[]).some((each) => holds(each, kinds, value));
    if (key === 'hasValue') {
      return hasLists(part as CheckHas).every(([word, keys]) => {
        const count = keys.filter((each) => hasValue(each, kinds, value)).length;
        return word === 'exactlyOne' ? count === 1 : count === 0 || count === keys.length;
      });
    }
    // A value alone is what the field must equal.
    return testHolds(key, typeof part === 'object' ? (part as CheckTest) : { eq: part }, kinds, value);
  });
}

function testHolds(key: string, test: CheckTest, kinds: Kinds, value: Values): boolean {
  const kind = kinds[key];
  const there = hasValue(key, kinds, value);
  const compares = (operand: CheckOperand | undefined, answer: (order: number) => boolean, oneMissing = false): boolean => {
    if (operand === undefined) return true;
    const other = typeof operand === 'object' ? operand.field : undefined;
    const thereToo = other === undefined || hasValue(other, kinds, value);
    if (!there || !thereToo) return oneMissing && there !== thereToo;
    return answer(compareValues(value[key], other === undefined ? operand : value[other], kind));
  };
  const among = (list: readonly CheckOperand[]): boolean => there && list.some((entry) => compareValues(value[key], entry, kind) === 0);
  return (
    (test.isNull === undefined || test.isNull !== there) &&
    (test.in === undefined || among(test.in)) &&
    (test.notIn === undefined || !among(test.notIn)) &&
    compares(test.eq, (order) => order === 0) &&
    // One side with a value and one without are not the same.
    compares(test.ne, (order) => order !== 0, true) &&
    compares(test.gt, (order) => order > 0) &&
    compares(test.gte, (order) => order >= 0) &&
    compares(test.lt, (order) => order < 0) &&
    compares(test.lte, (order) => order <= 0) &&
    compares(test.between?.[0], (order) => order >= 0) &&
    compares(test.between?.[1], (order) => order <= 0)
  );
}

function inOrder<T extends string | number | boolean>(a: T, b: T): number {
  return a < b ? -1 : a > b ? 1 : 0;
}

// Below 0, 0 for the same, and above.
function compareValues(a: unknown, b: unknown, kind: CheckKind | undefined): number {
  switch (kind) {
    case 'whole':
    case 'decimal':
      return inDigits(digitsOf(a), digitsOf(b));
    case 'float':
      return inOrder(Number(a), Number(b));
    case 'time':
      return inOrder(milliseconds(a), milliseconds(b));
    case 'day':
      return inOrder(day(a), day(b));
    case 'bool':
      return inOrder(Boolean(a), Boolean(b));
    case 'id':
      return inOrder(idOf(a), idOf(b));
    default:
      return inOrder(String(a), String(b));
  }
}

const BASE62 = '0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz';

// An id as the hexadecimal digits of its UUID, whichever of its two forms it
// has: the one with hyphens, whose letters may be large or small, or the
// short one in base 62, which tells large letters from small.
function idOf(value: unknown): string {
  const text = String(value);
  const digits = text.replace(/-/g, '').toLowerCase();
  if (/^[0-9a-f]{32}$/.test(digits)) return digits;
  if (!/^[0-9A-Za-z]{1,22}$/.test(text)) return text;
  let number = BigInt(0);
  for (const letter of text) number = number * BigInt(62) + BigInt(BASE62.indexOf(letter));
  return number.toString(16).padStart(32, '0');
}

interface Digits {
  readonly negative: boolean;
  readonly whole: string;
  readonly part: string;
}

// Two exact numbers by their digits. A JavaScript number loses the last
// ones of a large decimal.
function inDigits(a: Digits, b: Digits): number {
  if (a.negative !== b.negative) return a.negative ? -1 : 1;
  const size = a.whole.length - b.whole.length || inOrder(a.whole, b.whole) || inOrder(a.part, b.part);
  return a.negative ? -size : size;
}

function digitsOf(value: unknown): Digits {
  // JavaScript writes a number from 1e21 on, and below 1e-6, with an exponent.
  const [, sign, before = '', after = '', exponent = '0'] = /^([+-]?)(\d*)\.?(\d*)(?:e([+-]?\d+))?$/i.exec(String(value).trim()) ?? [];
  const point = before.length + Number(exponent);
  const digits = '0'.repeat(Math.max(0, -point)) + before + after + '0'.repeat(Math.max(0, point - before.length - after.length));
  const whole = digits.slice(0, Math.max(0, point)).replace(/^0+/, '');
  const part = digits.slice(Math.max(0, point)).replace(/0+$/, '');
  return { negative: sign === '-' && whole + part !== '', whole, part };
}

// A moment in whole milliseconds. Finer digits are cut off here and not
// read by Date.parse, which one engine rounds and another cuts.
function milliseconds(value: unknown): number {
  if (value instanceof Date) return value.getTime();
  const [, year, month, date, hour, minute, second, part = '', sign, offsetHour, offsetMinute] =
    /^(\d{4})-(\d\d)-(\d\d)[T ](\d\d):(\d\d):(\d\d)(?:\.(\d+))?(?:Z|([+-])(\d\d):?(\d\d))$/i.exec(String(value)) ?? [];
  const at = new Date(0);
  at.setUTCFullYear(Number(year), Number(month) - 1, Number(date));
  at.setUTCHours(Number(hour), Number(minute), Number(second), 0);
  const offset = sign === undefined ? 0 : (sign === '-' ? -1 : 1) * (Number(offsetHour) * 60 + Number(offsetMinute)) * 60_000;
  return at.getTime() + Number(`${part}000`.slice(0, 3)) - offset;
}

function day(value: unknown): string {
  return value instanceof Date ? value.toISOString().slice(0, 10) : String(value);
}
