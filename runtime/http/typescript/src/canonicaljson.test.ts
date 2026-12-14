import { describe, expect, test } from 'bun:test';
import { auditNumber, canonicalJson } from './canonicaljson';

describe('canonicalJson', () => {
  test('sorts members by UTF-16 code units and writes leaves as JSON.stringify does', () => {
    expect(canonicalJson({ '': 1, '\u{1f600}': 2, '10': 3, '9': 4, s: ' <>&' })).toBe(
      '{"10":3,"9":4,"s":" <>&","\u{1f600}":2,"":1}'
    );
    expect(canonicalJson([1.0, 1e21, 1e-7, -0, undefined, Infinity])).toBe('[1,1e+21,1e-7,0,null,null]');
    expect(canonicalJson({ a: undefined, b: null })).toBe('{"b":null}');
  });

  test('writes a value with toJSON as what that returns', () => {
    expect(canonicalJson({ at: new Date(Date.UTC(2026, 11, 13)) })).toBe('{"at":"2026-12-13T00:00:00.000Z"}');
  });
});

describe('auditNumber', () => {
  test('never writes an exponent', () => {
    expect(auditNumber(0)).toBe('0');
    expect(auditNumber(-0)).toBe('0');
    expect(auditNumber(1234567.5)).toBe('1234567.5');
    expect(auditNumber(1e21)).toBe('1000000000000000000000');
    expect(auditNumber(1.23456789012345e24)).toBe('1234567890123450000000000');
    expect(auditNumber(1e-7)).toBe('0.0000001');
    expect(auditNumber(-2.5e-10)).toBe('-0.00000000025');
    expect(auditNumber(2 ** 60)).toBe('1152921504606847000');
  });
});
