import { describe, expect, test } from 'bun:test';
import {
  agentLimitsOf, enableInternetOf, enableNodeScriptOf, profileOf, sizeOf, toolSurfaceOf, vfsConfigOf,
} from './agents-limits.js';

describe('agent definition limits', () => {
  test('the launch default does not advertise a budget to the model', () => {
    for (const def of [null, {}, { limits: null }]) {
      const limits = agentLimitsOf(def);
      expect(limits.launchSeconds).toBe(3600);
      expect(limits.signalSeconds).toBeUndefined();
      expect(limits.signalTurns).toBeUndefined();
      expect(limits.turnsEnv).toBeUndefined();
      expect(limits.resourceSignalPrompt).toBeUndefined();
      expect(limits.memory()).toEqual({ coreMaxBytes: 65535, coldMaxBytes: 262144 });
      expect(limits.maxContextRecoveriesPerTurn).toBe(3);
      expect(limits.maxTokenRecoveriesPerTurn).toBe(3);
      expect(limits.minCompactionBudgetBytes).toBe(8192);
      expect(limits.stopMaxRejections).toBe(2);
      expect(limits.maxReplyReminders).toBe(2);
      expect(limits.maxSubagentDepth).toBe(0);
      expect(limits.warmHoldSeconds).toBe(0);
    }
  });

  test('dedicated columns win, including explicit false and zero, and null falls back to JSON', () => {
    const def = {
      limits: {
        toolSurface: 'vfs', size: 'lite', enableInternet: true, enableNodeScript: true, maxSubagentDepth: 2,
        canDelegateTo: ['a', 'b'], pacing: 'fast', effort: 'low', vfs: { mode: 'thin' }, searchSlot: 'default',
      },
      size: null, toolSurface: ' HYBRID ', capabilityProfile: ' Coding ', enableInternet: false, enableNodeScript: false,
      maxSubagentDepth: 0, canDelegateTo: [' x ', 'x', ''], pacing: ' THOROUGH ', effort: ' MAX ',
      vfs: { mode: 'full', maxInlineChars: 6.9 }, searchSlot: 'other',
    };
    const limits = agentLimitsOf(def);
    expect(toolSurfaceOf(def, { toolSurface: 'mcp' })).toBe('hybrid');
    expect(sizeOf(def)).toBe('lite');
    expect(profileOf(def)).toBe('coding');
    expect(enableInternetOf(def)).toBe(false);
    expect(enableNodeScriptOf(def, { enableNodeScript: true })).toBe(false);
    expect(vfsConfigOf(def)).toEqual({ mode: 'full', maxInlineChars: 6 });
    expect(limits.canDelegateTo).toEqual(['x']);
    expect(limits.maxSubagentDepth).toBe(0);
    expect(limits.pacing).toBe('thorough');
    expect(limits.effort).toBe('max');
    expect(limits.searchSlot).toBe('other');
  });

  test('legacy numeric inputs, memory overrides, clamping and reply defaults stay distinct', () => {
    const limits = agentLimitsOf({ limits: {
      maxTurns: '0', wallSeconds: 7.5, maxTokens: '42', maxSubagentsPerRun: '3',
      maxContextRecoveriesPerTurn: -2, maxTokenRecoveriesPerTurn: '4', minCompactionBudgetBytes: 0,
      stopMaxRejections: 0, maxReplyReminders: 1.9, warmHoldSeconds: 15.8, coreMaxBytes: 0,
      replyToolNames: [' ', ' reply '], handoffTargets: [' forward '], resourceSignalPrompt: false,
    } });
    expect(limits.turnsEnv).toBe('0');
    expect(limits.signalTurns).toBe(0);
    expect(limits.maxTurns).toBe(0);
    expect(limits.maxSeconds).toBeUndefined();
    expect(limits.signalSeconds).toBe(7);
    expect(limits.maxTokens).toBe(42);
    expect(limits.maxSubagentsPerRun).toBe(3);
    expect(limits.maxContextRecoveriesPerTurn).toBe(0);
    expect(limits.maxTokenRecoveriesPerTurn).toBe(3);
    expect(limits.minCompactionBudgetBytes).toBe(1);
    expect(limits.stopMaxRejections).toBe(0);
    expect(limits.maxReplyReminders).toBe(1);
    expect(limits.warmHoldSeconds).toBe(15);
    expect(limits.memory({ coreMaxBytes: 1, coldMaxBytes: 2 })).toEqual({ coreMaxBytes: 0, coldMaxBytes: 2 });
    expect(limits.replyToolNames).toEqual(['reply']);
    expect(limits.handoffTargets).toEqual(['forward']);
    expect(limits.resourceSignalPrompt).toBe(false);
  });
});
