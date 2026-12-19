// The record models of fixture-formula-cells-api, whose views show the
// state of a table's formula fields (#1319), run in bun:
// TestFormulaCellsPackageTypeChecksAndReadsACellsState copies this file
// into the generated package as formula-cells.test.ts and runs it there,
// beside the package's SDK and types package.
import { describe, expect, test } from 'bun:test';
import type { LineFailures, LinePlain, LineView } from '@schemas/fixture-formula-cells-api-types';
import { LineFailuresRecord, LinePlainRecord, LineViewRecord } from './models';
import { formulaCell, recordField } from './runtime';
import type { FormulaCell, FormulaMembers, FormulaStateKind, RecordField, RecordModel } from './runtime';

// The field of a record a test names, which the record holds.
function fieldOf(record: RecordModel, name: string): RecordField {
  const field = recordField(record, name);
  if (field === undefined) {
    throw new Error(`${record.type} has no field ${name}`);
  }
  return field;
}

// A line whose subtotal a person typed over, whose total's function
// failed for it, and whose total is out of date.
const line: LineView = {
  id: '6f1c2f0e-5d43-4b7a-9c53-0a1f6b3b9a01' as LineView['id'],
  item: 'Tea',
  quantity: 2,
  unitPrice: 5,
  subtotal: 12,
  errors: { total: { class: 'input', message: 'subtotal failed', input: 'subtotal' } },
  overridden: { subtotal: { by: 'alice', at: 1772323220000 } },
  stale: ['total'],
};

describe('a record of a view of a table with Formulas', () => {
  test('a member the view computes says which state it holds, and a formula field names the members', () => {
    const states: { [name: string]: FormulaStateKind | undefined } = {};
    const members: { [name: string]: FormulaMembers | undefined } = {};
    for (const field of LineViewRecord.fields) {
      states[field.name] = field.formulaState;
      members[field.name] = field.formula;
    }
    expect(states).toEqual({
      id: undefined, item: undefined, quantity: undefined, unitPrice: undefined, subtotal: undefined, total: undefined,
      errors: 'errors', overridden: 'overridden', stale: 'stale',
    });
    const all = { errors: 'errors', overridden: 'overridden', stale: 'stale' };
    expect(members).toEqual({
      id: undefined, item: undefined, quantity: undefined, unitPrice: undefined, subtotal: all, total: all,
      errors: undefined, overridden: undefined, stale: undefined,
    });
    // A record with the errors alone, under a name of its own.
    expect(fieldOf(LineFailuresRecord, 'total').formula).toEqual({ errors: 'failures' });
    expect(fieldOf(LineFailuresRecord, 'failures').formulaState).toBe('errors');
    // A record with none of the members links nothing.
    expect(LinePlainRecord.fields.some(field => field.formula !== undefined || field.formulaState !== undefined)).toBe(false);
  });
});

describe("a formula field's state in a row", () => {
  test('a value a person typed over the function', () => {
    const cell: FormulaCell | undefined = formulaCell(fieldOf(LineViewRecord, 'subtotal'), line);
    expect(cell).toEqual({ overridden: { by: 'alice', at: 1772323220000 }, stale: false });
  });

  test('a failed field that is out of date', () => {
    expect(formulaCell(fieldOf(LineViewRecord, 'total'), line)).toEqual({
      error: { class: 'input', message: 'subtotal failed', input: 'subtotal' },
      stale: true,
    });
  });

  test('a settled field has no error and no override, and is not stale', () => {
    const settled: LineView = { ...line, total: 15, errors: {}, overridden: {}, stale: [] };
    expect(formulaCell(fieldOf(LineViewRecord, 'subtotal'), settled)).toEqual({ stale: false });
    expect(formulaCell(fieldOf(LineViewRecord, 'total'), settled)).toEqual({ stale: false });
  });

  test('a field no formula computes has no state', () => {
    for (const name of ['id', 'item', 'quantity', 'unitPrice', 'errors', 'overridden', 'stale']) {
      expect(formulaCell(fieldOf(LineViewRecord, name), line)).toBeUndefined();
    }
  });

  test('a record with the errors alone reads them, under its own name for them', () => {
    const failed: LineFailures = { id: line.id, failures: { total: { message: 'tax rate must not be negative' } } };
    expect(formulaCell(fieldOf(LineFailuresRecord, 'total'), failed)).toEqual({
      error: { message: 'tax rate must not be negative' },
      stale: false,
    });
  });

  test('a member the row lacks, or one that holds something else, gives no state', () => {
    const total = fieldOf(LineViewRecord, 'total');
    expect(formulaCell(total, null)).toEqual({ stale: false });
    expect(formulaCell(total, { id: line.id })).toEqual({ stale: false });
    expect(formulaCell(total, { errors: null, overridden: 'alice', stale: 'total' })).toEqual({ stale: false });
    expect(formulaCell(total, { errors: { total: { class: 3 } }, overridden: { total: { by: 'alice' } }, stale: ['subtotal'] })).toEqual({ stale: false });
  });

  test('a record with none of the members gives no state', () => {
    const plain: LinePlain = { id: line.id, subtotal: 12 };
    expect(formulaCell(fieldOf(LinePlainRecord, 'subtotal'), plain)).toBeUndefined();
  });
});
