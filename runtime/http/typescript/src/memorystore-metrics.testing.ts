/*
An in-memory MeterProvider for testing memory store metrics (D75) without
requiring @opentelemetry/sdk-metrics. Captures instrument metadata (unit and
description), counter increments and observable gauge callbacks.
*/

import {
  ATTR_DECLARATION,
  ATTR_OP,
  ATTR_OUTCOME,
  ATTR_STORE,
  METRIC_CONNECTION_UP,
  type MeterProvider,
  type MetricAttributes,
  type MetricCounter,
  type MetricMeter,
  type MetricObservableCallback,
  type MetricObservableGauge,
  type MetricOptions,
} from './memorystore-metrics.js';

export interface RecordedCounterPoint {
  readonly name: string;
  readonly value: number;
  readonly attributes: Record<string, string>;
}

export interface RecordedGaugePoint {
  readonly name: string;
  readonly value: number;
  readonly attributes: Record<string, string>;
}

export interface RecordedInstrument {
  readonly kind: 'counter' | 'observable_gauge';
  readonly name: string;
  readonly unit?: string;
  readonly description?: string;
}

export interface RecordingMeterProvider extends MeterProvider {
  readonly instruments: Map<string, RecordedInstrument>;
  readonly counterPoints: RecordedCounterPoint[];
  /** Sum of counter points matching name and every defined attribute filter. */
  counterSum(name: string, filter?: { store?: string; declaration?: string; op?: string; outcome?: string }): number;
  /** Runs all currently registered observable gauge callbacks and returns their observations. */
  collectGauges(): RecordedGaugePoint[];
  /** Returns the observed memorystore.connection.up value for store, or undefined if unobserved. */
  connectionUp(store: string): number | undefined;
  /** Fails if any recorded counter point or collected gauge point holds fragment in any attribute value. */
  assertNoPart(fragment: string): void;
}

function normalizeAttributes(attrs?: MetricAttributes): Record<string, string> {
  const out: Record<string, string> = {};
  if (!attrs) return out;
  for (const [key, value] of Object.entries(attrs)) {
    if (value !== undefined) out[key] = String(value);
  }
  return out;
}

export function createRecordingMeterProvider(): RecordingMeterProvider {
  const instruments = new Map<string, RecordedInstrument>();
  const counterPoints: RecordedCounterPoint[] = [];
  const gaugeCallbacks = new Map<string, Set<MetricObservableCallback>>();

  const meter: MetricMeter = {
    createCounter(name: string, options?: MetricOptions): MetricCounter {
      instruments.set(name, { kind: 'counter', name, unit: options?.unit, description: options?.description });
      return {
        add(value: number, attributes?: MetricAttributes): void {
          counterPoints.push({ name, value, attributes: normalizeAttributes(attributes) });
        },
      };
    },
    createObservableGauge(name: string, options?: MetricOptions): MetricObservableGauge {
      instruments.set(name, { kind: 'observable_gauge', name, unit: options?.unit, description: options?.description });
      let callbacks = gaugeCallbacks.get(name);
      if (!callbacks) {
        callbacks = new Set();
        gaugeCallbacks.set(name, callbacks);
      }
      const set = callbacks;
      return {
        addCallback(callback: MetricObservableCallback): void {
          set.add(callback);
        },
        removeCallback(callback: MetricObservableCallback): void {
          set.delete(callback);
        },
      };
    },
  };

  const collectGauges = (): RecordedGaugePoint[] => {
    const out: RecordedGaugePoint[] = [];
    for (const [name, callbacks] of gaugeCallbacks) {
      for (const callback of [...callbacks]) {
        void callback({
          observe(value: number, attributes?: MetricAttributes): void {
            out.push({ name, value, attributes: normalizeAttributes(attributes) });
          },
        });
      }
    }
    return out;
  };

  return {
    instruments,
    counterPoints,
    getMeter(): MetricMeter {
      return meter;
    },
    counterSum(name, filter = {}): number {
      let total = 0;
      for (const point of counterPoints) {
        if (point.name !== name) continue;
        if (filter.store !== undefined && point.attributes[ATTR_STORE] !== filter.store) continue;
        if (filter.declaration !== undefined && point.attributes[ATTR_DECLARATION] !== filter.declaration) continue;
        if (filter.op !== undefined && point.attributes[ATTR_OP] !== filter.op) continue;
        if (filter.outcome !== undefined && point.attributes[ATTR_OUTCOME] !== filter.outcome) continue;
        total += point.value;
      }
      return total;
    },
    collectGauges,
    connectionUp(store: string): number | undefined {
      const point = collectGauges().find(p => p.name === METRIC_CONNECTION_UP && p.attributes[ATTR_STORE] === store);
      return point?.value;
    },
    assertNoPart(fragment: string): void {
      const all = [...counterPoints, ...collectGauges()];
      for (const point of all) {
        for (const [key, value] of Object.entries(point.attributes)) {
          if (value.includes(fragment)) {
            throw new Error(`metric ${point.name} attribute ${key} holds part ${JSON.stringify(fragment)}: ${JSON.stringify(value)}`);
          }
        }
      }
    },
  };
}
