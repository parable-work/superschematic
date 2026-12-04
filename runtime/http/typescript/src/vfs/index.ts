// @superschematic/http-runtime/vfs — Virtual Filesystem + virtual bash session
// over any caller-scoped McpToolSet.
//
// Combines just-bash/browser (pure TypeScript, compatible with Node, Bun, and
// Cloudflare Workers under nodejs_compat), MountableFs (read-only /skills and
// /ops, optional lazy read-only /data, writable /tmp), and the `api` CLI
// command wired directly into McpToolSet.call(...).
import { Bash, InMemoryFs, MountableFs, type CustomCommand, type InitialFiles } from 'just-bash/browser';
import { isHiddenLifecycleHookName, type McpTool, type McpToolSet } from '../mcp.js';
import type { ModelTool } from '../providers/model.js';
import {
  callLifecycleHooks,
  lifecycleProviderFromMcp,
  type LifecycleHookName,
  type LifecycleHookProvider,
} from '../agents-lifecycle.js';
import type { CoreMemoryHydrationResult } from '../agents-memory.js';
import { createApiCommand, parseApiCliArgs, type VfsApiCallRecord, type VfsExtraApiTool } from './api-command.js';
import { createVfsChecklist, type VfsTodoItem } from './checklist.js';
import {
  createVfsDataFs,
  inferDataBindings,
  type InferDataBindingsOptions,
  type VfsDataBinding,
  type VfsDataReadRecord,
} from './data-projection.js';
import { createVfsMemoryFs, type VfsMemoryConfig } from './memory-projection.js';
import {
  defaultToolArea,
  extractOpenApiResponseShapes,
  formatToolManPage,
  projectMcpOps,
  summarizeOutputSchema,
  summarizeToolParams,
  type OpsProjectionOptions,
  type ProjectedOps,
} from './ops-projection.js';
import { DynamicLazyFs, ReadOnlyFs, type DynamicFileRule } from './readonly-fs.js';

const textEncoder = new TextEncoder();

export type VfsMode = 'thin' | 'full';

export interface VfsSkillDoc {
  /** Filename slug mounted at `/skills/<slug>.md`. */
  readonly slug: string;
  /** One-line description listed in `/skills/INDEX.md` and `systemPrompt()`. */
  readonly summary: string;
  /** Full Markdown contents of the skill file. */
  readonly content: string;
}

export interface VfsBashExecMetrics {
  readonly command: string;
  readonly exitCode: number;
  readonly durationMs: number;
  readonly stdoutBytes: number;
  readonly stderrBytes: number;
  readonly truncated: boolean;
}

export interface VfsSessionMetrics {
  readonly mode: VfsMode;
  readonly bashCalls: readonly VfsBashExecMetrics[];
  readonly apiCalls: readonly VfsApiCallRecord[];
  readonly dataReads: readonly VfsDataReadRecord[];
}

export interface VfsExecResult {
  readonly exitCode: number;
  readonly stdout: string;
  readonly stderr: string;
  readonly truncated: boolean;
  readonly durationMs: number;
}

export interface VfsExecutionLimits {
  readonly maxCommandCount?: number;
  readonly maxLoopIterations?: number;
  readonly maxCallDepth?: number;
  readonly maxExecutionTimeMs?: number;
  readonly maxInputBytes?: number;
}

export interface VfsDataConfig {
  /** Also auto-project zero-required-arg read-only `list_*` and `get_*` tools (defaults to `false` when `bindings` is provided, `true` otherwise). */
  readonly auto?: boolean;
  /** Options forwarded to `inferDataBindings` when `auto` is enabled. */
  readonly autoOptions?: InferDataBindingsOptions;
  /** Explicit lazy JSON, JSONL, dynamic pattern, static, or loader bindings. Explicit paths take precedence over auto-inferred paths. */
  readonly bindings?: readonly VfsDataBinding[];
  /** Optional custom `/data/README.md` contents. */
  readonly readme?: string;
}

export interface CreateVfsSessionOptions {
  /** Caller-scoped MCP tool set (e.g. from `agents.userMcpTools(...)` or `mcpBridge(...)`). */
  readonly toolSet: McpToolSet;
  /** Optional pre-fetched tool list; defaults to `await toolSet.list()`. */
  readonly tools?: readonly McpTool[];
  /**
   * `'full'` mounts `/skills`, `/ops`, lazy `/data`, and `/tmp`.
   * `'thin'` mounts `/skills`, `/ops`, and `/tmp` (no `/data` mount).
   * Defaults to `'thin'` when `data === false`, otherwise `'full'`.
   */
  readonly mode?: VfsMode;
  /**
   * Configures `/data` projection:
   * - `'auto'` (default in `'full'` mode): auto-projects zero-required-arg read-only `list_*` / `get_*` tools.
   * - `VfsDataConfig`: custom declarative bindings, optionally combined with `auto: true`.
   * - `false`: disables `/data` mount (equivalent to `mode: 'thin'`).
   */
  readonly data?: 'auto' | false | VfsDataConfig;
  /** Optional modular domain guides mounted under `/skills/<slug>.md`. */
  readonly skills?: readonly VfsSkillDoc[];
  /** Optional server/domain instructions mounted at `/skills/instructions.md`; defaults to `toolSet.instructions`. */
  readonly instructions?: string;
  /** Optional OpenAPI 3.x document (JSON string or object) for auto-documenting response shapes; defaults to `toolSet.openAPI`. */
  readonly openAPI?: string | Readonly<Record<string, unknown>>;
  /** Optional custom `/ops/<area>/` classifier. */
  readonly areaOf?: OpsProjectionOptions['areaOf'];
  /** Optional non-MCP helper tools exposed through the virtual CLI command. */
  readonly extraTools?: ReadonlyMap<string, VfsExtraApiTool>;
  /** Optional argument normalizer invoked before `toolSet.call` (applied to both `api` CLI and `/data` reads). */
  readonly normalizeArgs?: (name: string, args: Record<string, unknown>) => Record<string, unknown>;
  /** Optional result enricher invoked after `toolSet.call` (applied to both `api` CLI and `/data` reads). */
  readonly enrichResult?: (name: string, normalizedArgs: Record<string, unknown>, result: unknown) => unknown;
  /** Virtual CLI binary name (defaults to `'api'`). */
  readonly commandName?: string;
  /** Virtual ModelTool name exposed to the LLM (defaults to `'bash'`). */
  readonly toolName?: string;
  /** Optional environment variables exposed inside the virtual bash session. */
  readonly env?: Readonly<Record<string, string>>;
  /** Optional workspace heading for `/README.md`. */
  readonly workspaceTitle?: string;
  /** Optional one-line metadata entries included in `/README.md` (e.g. `['Today: 2026-06-01']`). */
  readonly contextLines?: readonly string[];
  /** Optional custom `/README.md` overriding the auto-generated one. */
  readonly readme?: string;
  /** Execution limits for the virtual bash interpreter. */
  readonly executionLimits?: VfsExecutionLimits;
  /** Max combined stdout/stderr characters returned to the model per bash call (defaults to `24_000`). */
  readonly maxOutputChars?: number;
  /** Truncation strategy for oversized stdout/stderr: `'middle'` (head + tail, default) or `'prefix'` (#940). */
  readonly truncationMode?: 'middle' | 'prefix';
  /** Bounded ring size of full-output spill files under `/tmp/_out/<seq>.txt` (default: `8`, `0` disables) (#940). */
  readonly maxSpillFiles?: number;
  /** Max bytes written to any single `/tmp/_out/<seq>.txt` spill file (default: `2 * 1024 * 1024`) (#940). */
  readonly maxSpillBytes?: number;
  /** Enable built-in `/tmp/todo.json` checklist helper command and `_Stop`/`_PostCompact` lifecycle hooks (#941). */
  readonly checklist?: boolean;
  /** Optional `@agents("memory")` mount projecting `/memory/INDEX.tsv`, `/memory/core.md`, and lazy `/memory/<slug>.md` (#942). */
  readonly memory?: VfsMemoryConfig;
}

export interface VfsSystemPromptOptions {
  /** Optional role/persona introduction placed above the virtual workspace guide. */
  readonly intro?: string;
  /** Optional additional rules appended under `[FAST_EXECUTION_RULES]`. */
  readonly extraRules?: readonly string[];
  /** Optional trailing section appended after the workspace rules. */
  readonly outro?: string;
}

export interface VfsSession {
  readonly mode: VfsMode;
  readonly ops: ProjectedOps;
  readonly dataPaths: readonly string[];
  readonly memoryPaths: readonly string[];
  readonly memoryHydration?: CoreMemoryHydrationResult;
  readonly bashTool: ModelTool;
  exec(command: string): Promise<VfsExecResult>;
  /** Invokes hidden lifecycle hooks (`_Stop`, `_PostCompact`) registered by `./vfs` (e.g. checklist) and `toolSet` (#941). */
  callHook(hookName: LifecycleHookName, payload?: Readonly<Record<string, unknown>>): Promise<string>;
  /** Returns a `LifecycleHookProvider` adapter suitable for passing into `@agents` turn-loop dispatchers (#941). */
  lifecycleHookProvider(): LifecycleHookProvider;
  /** Reads the current `/tmp/todo.json` items when `checklist: true` is enabled. */
  readChecklist?(): Promise<VfsTodoItem[]>;
  systemPrompt(options?: VfsSystemPromptOptions): string;
  metrics(): VfsSessionMetrics;
}

const DEFAULT_MAX_OUTPUT_CHARS = 24_000;
const DEFAULT_MAX_SPILL_FILES = 8;
const DEFAULT_MAX_SPILL_BYTES = 2 * 1024 * 1024;

function byteLengthUtf8(text: string): number {
  return textEncoder.encode(text).byteLength;
}

function sliceUtf8Bytes(text: string, maxBytes: number): string {
  if (maxBytes <= 0) return '';
  if (byteLengthUtf8(text) <= maxBytes) return text;
  let lo = 0;
  let hi = text.length;
  while (lo < hi) {
    const mid = Math.ceil((lo + hi) / 2);
    if (byteLengthUtf8(text.slice(0, mid)) <= maxBytes) lo = mid;
    else hi = mid - 1;
  }
  return text.slice(0, lo);
}

export function truncateOutput(
  text: string,
  maxChars: number,
  options?: { readonly mode?: 'middle' | 'prefix'; readonly spillPath?: string }
): { value: string; truncated: boolean } {
  if (text.length <= maxChars) return { value: text, truncated: false };
  const mode = options?.mode ?? 'middle';
  const spillPath = options?.spillPath;
  if (mode === 'prefix') {
    const omitted = text.length - maxChars;
    const notice = spillPath
      ? `\n... [truncated ${omitted} chars; full output saved to ${spillPath} — inspect with jq, grep, head, or tail]`
      : `\n... [truncated ${omitted} chars — narrow output with jq, grep, head, or tail]`;
    return { value: `${text.slice(0, Math.max(0, maxChars - notice.length))}${notice}`, truncated: true };
  }
  const buildMarker = (elided: number): string =>
    spillPath
      ? `\n... [middle-elided ${elided} chars; full output saved to ${spillPath} — inspect with jq, grep, head, or tail] ...\n`
      : `\n... [middle-elided ${elided} chars — narrow output with jq, grep, head, or tail] ...\n`;
  // Compute marker length iteratively so final string stays strictly <= maxChars.
  let marker = buildMarker(Math.max(1, text.length - maxChars));
  let keep = Math.max(0, maxChars - marker.length);
  let elided = Math.max(0, text.length - keep);
  marker = buildMarker(elided);
  keep = Math.max(0, maxChars - marker.length);
  elided = Math.max(0, text.length - keep);
  marker = buildMarker(elided);
  if (marker.length >= maxChars) {
    return { value: marker.slice(0, maxChars), truncated: true };
  }
  const headChars = Math.floor(keep * 0.4);
  const tailChars = keep - headChars;
  const head = headChars > 0 ? text.slice(0, headChars) : '';
  const tail = tailChars > 0 ? text.slice(text.length - tailChars) : '';
  return { value: `${head}${marker}${tail}`, truncated: true };
}

function buildSkillsFiles(skills: readonly VfsSkillDoc[]): Record<string, string> {
  if (skills.length === 0) return {};
  const files: Record<string, string> = {};
  const indexLines = [
    '# Workspace Skills',
    '',
    'Read a skill with `cat /skills/<slug>.md` when working in that area:',
    '',
    ...skills.map(s => `- \`/skills/${s.slug}.md\` — ${s.summary}`),
    '',
  ];
  files['/skills/INDEX.md'] = indexLines.join('\n');
  for (const skill of skills) {
    files[`/skills/${skill.slug}.md`] = skill.content;
  }
  return files;
}

function buildDefaultReadme(options: {
  readonly title: string;
  readonly mode: VfsMode;
  readonly commandName: string;
  readonly opsCount: number;
  readonly contextLines: readonly string[];
  readonly skills: readonly VfsSkillDoc[];
  readonly dataPaths: readonly string[];
}): string {
  const lines: string[] = [`# ${options.title}`, ''];
  for (const line of options.contextLines) {
    lines.push(`- ${line}`);
  }
  lines.push(`- **Available operations:** ${options.opsCount} (scoped to your authorized permissions)`);
  lines.push('', '## Directory Layout');
  if (options.skills.length > 0) {
    lines.push(`- \`/skills/\` — domain guides (${options.skills.map(s => `\`${s.slug}.md\``).join(', ')})`);
  }
  lines.push(
    '- `/ops/` — auto-generated docs for every authorized API operation (`INDEX.tsv` with `params` column, `<area>/<handle>.md`)'
  );
  if (options.mode === 'full' && options.dataPaths.length > 0) {
    lines.push('- `/data/` — lazy, live, permission-scoped JSON/JSONL snapshots (read-only; fetched on first read)');
  }
  lines.push('- `/tmp/` — writable scratchpad for intermediate files during this session');
  lines.push(
    '',
    '## Calling API Operations',
    '```bash',
    `grep -i <keyword> /ops/INDEX.tsv                # find operations and required params (* = required)`,
    `${options.commandName} help <handle>                           # inspect parameters and response shape`,
    `${options.commandName} <handle> --param value | jq .           # call via flags and pipe into jq`,
    `${options.commandName} <handle> '{"param":"value"}' | jq .     # call via JSON argument`,
    '```'
  );
  if (options.mode === 'full' && options.dataPaths.length > 0) {
    lines.push('', '## Available `/data/` Files', ...options.dataPaths.map(p => `- \`${p}\``));
  }
  lines.push('');
  return lines.join('\n');
}

function resolveDataBindings(
  mode: VfsMode,
  dataOpt: CreateVfsSessionOptions['data'],
  tools: readonly McpTool[]
): { readonly mount: boolean; readonly bindings: readonly VfsDataBinding[]; readonly readme?: string } {
  if (mode === 'thin' || dataOpt === false) {
    return { mount: false, bindings: [] };
  }
  if (dataOpt === undefined || dataOpt === 'auto') {
    return { mount: true, bindings: inferDataBindings(tools) };
  }
  const explicit = dataOpt.bindings ?? [];
  const includeAuto = dataOpt.auto ?? explicit.length === 0;
  if (!includeAuto) {
    return { mount: true, bindings: explicit, ...(dataOpt.readme !== undefined ? { readme: dataOpt.readme } : {}) };
  }
  const explicitPaths = new Set<string>();
  for (const b of explicit) {
    if ('path' in b) {
      explicitPaths.add(b.path.startsWith('/') ? b.path : `/${b.path}`);
    }
  }
  const inferred = inferDataBindings(tools, dataOpt.autoOptions).filter(b => {
    if (!('path' in b)) return true;
    const norm = b.path.startsWith('/') ? b.path : `/${b.path}`;
    return !explicitPaths.has(norm);
  });
  return {
    mount: true,
    bindings: [...explicit, ...inferred],
    ...(dataOpt.readme !== undefined ? { readme: dataOpt.readme } : {}),
  };
}

/**
 * Creates a sandboxed per-session Virtual Filesystem + virtual bash environment
 * over any caller-scoped `McpToolSet`.
 *
 * Every read in `/data/` and every `api` CLI call executes through `toolSet.call`,
 * preserving RBAC, row-level `@audience`, `Grant` reach, validation, `@autonomy`
 * gates, and HTTP 428 confirmation flows.
 */
export async function createVfsSession(options: CreateVfsSessionOptions): Promise<VfsSession> {
  const mode: VfsMode = options.mode ?? (options.data === false ? 'thin' : 'full');
  const commandName = options.commandName ?? 'api';
  const toolName = options.toolName ?? 'bash';
  const maxOutputChars = options.maxOutputChars ?? DEFAULT_MAX_OUTPUT_CHARS;
  const truncationMode = options.truncationMode ?? 'middle';
  const maxSpillFiles = Math.max(0, Math.floor(options.maxSpillFiles ?? DEFAULT_MAX_SPILL_FILES));
  const maxSpillBytes = Math.max(0, Math.floor(options.maxSpillBytes ?? DEFAULT_MAX_SPILL_BYTES));
  const rawExtras = options.extraTools ?? new Map<string, VfsExtraApiTool>();
  const extras = new Map<string, VfsExtraApiTool>();
  for (const [k, v] of rawExtras) {
    if (!isHiddenLifecycleHookName(k) && !isHiddenLifecycleHookName(v.tool.name)) {
      extras.set(k, v);
    }
  }
  const listedTools = (options.tools ?? (await options.toolSet.list())).filter(t => !isHiddenLifecycleHookName(t.name));

  const toolsByName = new Map<string, McpTool>();
  for (const t of listedTools) toolsByName.set(t.name, t);

  const allDocumentedTools: McpTool[] = [
    ...listedTools,
    ...[...extras.values()].map(e => e.tool).filter(t => !toolsByName.has(t.name)),
  ];

  const openAPI = options.openAPI ?? options.toolSet.openAPI;
  const ops = projectMcpOps(allDocumentedTools, {
    ...(options.areaOf ? { areaOf: options.areaOf } : {}),
    cliName: commandName,
    ...(openAPI !== undefined ? { openAPI } : {}),
  });

  const bashCalls: VfsBashExecMetrics[] = [];
  const apiCalls: VfsApiCallRecord[] = [];
  const dataReads: VfsDataReadRecord[] = [];

  const apiCmd = createApiCommand({
    toolSet: options.toolSet,
    toolsByName,
    ops,
    extraTools: extras,
    commandName,
    ...(options.normalizeArgs ? { normalizeArgs: options.normalizeArgs } : {}),
    ...(options.enrichResult ? { enrichResult: options.enrichResult } : {}),
    onCall: rec => apiCalls.push(rec),
  });

  const resolvedData = resolveDataBindings(mode, options.data, listedTools);
  const dataMount = resolvedData.mount
    ? createVfsDataFs({
        toolSet: options.toolSet,
        toolsByName,
        bindings: resolvedData.bindings,
        ...(options.normalizeArgs ? { normalizeArgs: options.normalizeArgs } : {}),
        ...(options.enrichResult ? { enrichResult: options.enrichResult } : {}),
        ...(resolvedData.readme !== undefined ? { readme: resolvedData.readme } : {}),
        onDataRead: rec => dataReads.push(rec),
      })
    : null;

  const instructionsText = (options.instructions ?? options.toolSet.instructions ?? '').trim();
  const skillDocs: VfsSkillDoc[] = [
    ...(instructionsText && !(options.skills ?? []).some(s => s.slug === 'instructions')
      ? [
          {
            slug: 'instructions',
            summary: 'Server-provided domain conventions and workflow rules',
            content: `# Domain Instructions\n\n${instructionsText}\n`,
          },
        ]
      : []),
    ...(options.skills ?? []),
  ];

  const dataPaths = dataMount?.advertisedPaths ?? [];
  const baseFiles: InitialFiles = {
    ...buildSkillsFiles(skillDocs),
    ...ops.files,
    '/README.md':
      options.readme ??
      buildDefaultReadme({
        title: options.workspaceTitle ?? 'Virtual API Workspace',
        mode,
        commandName,
        opsCount: allDocumentedTools.length,
        contextLines: options.contextLines ?? [],
        skills: skillDocs,
        dataPaths,
      }),
  };

  const tmpFs = new InMemoryFs();
  const memoryMount = options.memory ? await createVfsMemoryFs(options.memory) : null;
  const memoryPaths = memoryMount?.advertisedPaths ?? [];

  const checklist = options.checklist ? createVfsChecklist(tmpFs) : null;
  const hookProviders: LifecycleHookProvider[] = [];
  if (checklist) hookProviders.push(checklist.hookProvider);
  const mcpHookProvider = lifecycleProviderFromMcp(options.toolSet, 'toolSet');
  if (mcpHookProvider) hookProviders.push(mcpHookProvider);

  const mounts = [
    ...(dataMount ? [{ mountPoint: '/data', filesystem: dataMount.fs }] : []),
    ...(memoryMount ? [{ mountPoint: '/memory', filesystem: memoryMount.fs }] : []),
    { mountPoint: '/tmp', filesystem: tmpFs },
  ];

  const rootFs = new MountableFs({
    base: new ReadOnlyFs(
      new InMemoryFs(baseFiles),
      `workspace docs are read-only; use "${commandName} <handle>" for writes or /tmp for scratch files`
    ),
    mounts,
  });

  const customCommands: CustomCommand[] = [apiCmd, ...(checklist ? [checklist.command] : [])];

  const bash = new Bash({
    fs: rootFs,
    cwd: '/',
    env: {
      HOME: '/tmp',
      ...(options.env ?? {}),
    },
    customCommands,
    executionLimits: {
      maxCommandCount: options.executionLimits?.maxCommandCount ?? 150,
      maxLoopIterations: options.executionLimits?.maxLoopIterations ?? 5_000,
      maxCallDepth: options.executionLimits?.maxCallDepth ?? 25,
      maxExecutionTimeMs: options.executionLimits?.maxExecutionTimeMs ?? 12_000,
      maxInputBytes: options.executionLimits?.maxInputBytes ?? 2 * 1024 * 1024,
    },
  });

  let spillSeq = 0;
  const spillRing: string[] = [];
  const spillToTmpOut = async (content: string): Promise<string | undefined> => {
    if (maxSpillFiles <= 0 || maxSpillBytes <= 0) return undefined;
    spillSeq += 1;
    const relPath = `/_out/${spillSeq}.txt`;
    const fullPath = `/tmp${relPath}`;
    if (!(await tmpFs.exists('/_out'))) {
      await tmpFs.mkdir('/_out', { recursive: true });
    }
    const capped = sliceUtf8Bytes(content, maxSpillBytes);
    await tmpFs.writeFile(relPath, capped);
    spillRing.push(relPath);
    while (spillRing.length > maxSpillFiles) {
      const oldest = spillRing.shift();
      if (oldest) {
        await tmpFs.rm(oldest, { force: true }).catch(() => undefined);
      }
    }
    return fullPath;
  };

  const hasDataFiles = mode === 'full' && dataPaths.length > 0;
  const sampleDataPath = dataPaths.find(p => !p.includes('(') && !p.includes('YYYY')) ?? '/data/README.md';
  const sampleOpHandle = allDocumentedTools[0]?.name ?? 'list_items';

  const bashTool: ModelTool = {
    name: toolName,
    description: [
      'Executes a POSIX bash command inside the read-only virtual API workspace.',
      `Available utilities include \`ls\`, \`cat\`, \`head\`, \`tail\`, \`grep\`, \`rg\`, \`find\`, \`jq\`, \`awk\`, \`sed\`, \`sort\`, \`uniq\`, \`wc\`, \`cut\`, and \`${commandName}\`.`,
      'Workspace layout: ' +
        (skillDocs.length > 0 ? '`/skills/*.md` (guides), ' : '') +
        '`/ops/INDEX.tsv` & `/ops/<area>/<handle>.md` (API docs with required params & response shapes), ' +
        (hasDataFiles ? '`/data/*` (live lazy permission-scoped JSON/JSONL snapshots), ' : '') +
        'and `/tmp` (writable scratchpad).',
      'Chain commands with `&&`, `;`, and pipes `| jq ...` to gather and aggregate everything needed in 1 call.',
    ].join(' '),
    inputSchema: {
      type: 'object',
      required: ['command'],
      properties: {
        command: {
          type: 'string',
          description: hasDataFiles
            ? `Bash command or pipeline to run (e.g. \`cat ${sampleDataPath}\` or \`grep -i keyword /ops/INDEX.tsv\`).`
            : `Bash command or pipeline to run (e.g. \`${commandName} ${sampleOpHandle}\` or \`grep -i keyword /ops/INDEX.tsv\`).`,
        },
      },
    },
  };

  const exec = async (command: string): Promise<VfsExecResult> => {
    const trimmed = String(command ?? '').trim();
    if (!trimmed) {
      return { exitCode: 1, stdout: '', stderr: `${toolName}: command must not be empty`, truncated: false, durationMs: 0 };
    }
    const startedAt = Date.now();
    let res: { stdout?: string; stderr?: string; exitCode: number };
    try {
      res = await bash.exec(trimmed, { cwd: '/' });
    } catch (err) {
      const msg = err instanceof Error ? err.message : String(err);
      res = { stdout: '', stderr: `${msg}\n`, exitCode: 1 };
    }
    const durationMs = Date.now() - startedAt;

    const stdoutRaw = res.stdout ?? '';
    const stderrRaw = res.stderr ?? '';
    const stdoutBytes = byteLengthUtf8(stdoutRaw);
    const stderrBytes = byteLengthUtf8(stderrRaw);

    const outBudget = Math.max(1000, maxOutputChars - Math.min(4000, stderrRaw.length));
    const stdoutSpillPath = stdoutRaw.length > outBudget ? await spillToTmpOut(stdoutRaw) : undefined;
    const stderrSpillPath = stderrRaw.length > 4000 ? await spillToTmpOut(stderrRaw) : undefined;
    const truncOut = truncateOutput(stdoutRaw, outBudget, {
      mode: truncationMode,
      ...(stdoutSpillPath ? { spillPath: stdoutSpillPath } : {}),
    });
    const truncErr = truncateOutput(stderrRaw, 4000, {
      mode: truncationMode,
      ...(stderrSpillPath ? { spillPath: stderrSpillPath } : {}),
    });
    const truncated = truncOut.truncated || truncErr.truncated;

    bashCalls.push({
      command: trimmed,
      exitCode: res.exitCode,
      durationMs,
      stdoutBytes,
      stderrBytes,
      truncated,
    });

    return {
      exitCode: res.exitCode,
      stdout: truncOut.value,
      stderr: truncErr.value,
      truncated,
      durationMs,
    };
  };

  const systemPrompt = (promptOpts: VfsSystemPromptOptions = {}): string => {
    const sections: string[] = [];
    if (promptOpts.intro?.trim()) {
      sections.push(promptOpts.intro.trim(), '');
    }

    const skillLines =
      skillDocs.length > 0
        ? ['- `/skills/` — concise guides (read only what you need):', ...skillDocs.map(s => `  - /skills/${s.slug}.md — ${s.summary}`)]
        : [];

    const dataLines = hasDataFiles
      ? [
          '- `/data/` — live, lazy, permission-scoped snapshots (fetched on first read; JSONL = 1 JSON object/line):',
          ...dataPaths.map(p => `  - ${p}`),
        ]
      : [
          `- Call any authorized operation via \`${commandName} <handle> --param val\` (or JSON arg) and pipe into \`jq\` / \`grep\` / \`sort\`. (Note: \`/data/\` is not mounted in this workspace — use \`${commandName} <handle>\`.)`,
        ];

    const memoryLines =
      memoryMount && memoryMount.hydration.status !== 'failed'
        ? [
            '- `/memory/` — durable agent memory (read-only mount; use `memory_set`/`memory_patch`/`memory_delete` to write):',
            '  - `/memory/INDEX.tsv` — metadata index of all slugs (slug, tier, bytes, updatedAt, source)',
            ...(memoryMount.hydration.status === 'present'
              ? ['  - `/memory/core.md` — hot core memory index (follow `[[mem/<slug>]]` via `cat /memory/<slug>.md`)']
              : []),
            '  - `/memory/<slug>.md` — lazy cold memory notes fetched on demand',
          ]
        : [];

    sections.push(
      '[VIRTUAL_WORKSPACE]',
      `You operate inside a read-only virtual workspace accessed through the \`${toolName}\` tool (with \`jq\`, \`grep\`, \`rg\`, \`awk\`, \`sort\`, \`head\`, \`tail\`, \`cat\`, \`ls\`, \`find\`, and \`${commandName}\`):`,
      ...skillLines,
      `- \`/ops/\` — all ${allDocumentedTools.length} authorized API operations (\`/ops/INDEX.tsv\` includes \`params\` with \`*\` = required; full docs and response shapes in \`/ops/<area>/<handle>.md\` or \`${commandName} help <handle>\`)`,
      ...dataLines,
      ...memoryLines,
      '- `/tmp/` — writable scratchpad (nothing in `/data`, `/ops`, `/memory`, or `/skills` is writable).',
      '',
      '[FAST_EXECUTION_RULES]',
      `- **Minimize turns:** Do NOT spend separate turns running \`ls\` before reading files. You already know the layout above — chain guide reads, data reads, \`${commandName}\` calls, and \`jq\` aggregations into **one compound \`${toolName}\` call** whenever possible.`,
      `- **Use exact flags & inspect before \`jq\` projection:** Check \`/ops/INDEX.tsv\` \`params\` column (\`*\` = required) so you pass exact flag names on the first try. Do NOT filter small JSON responses through guessed \`jq\` field names before seeing them — print them raw or inspect \`keys\`. Note: \`just-bash\` \`jq\` does not support \`--slurpfile\` (run \`jq -s\` per file).`,
      `- **Do exact math in \`jq\`/\`awk\`:** Compute sums, averages, counts, deltas, and rankings with \`jq\` or \`awk\` instead of mental arithmetic.`,
      `- **Never invent records, IDs, or values.** Ground every claim in real output from \`${toolName}\`.`,
      `- **Confirm writes:** If an \`${commandName}\` call returns exit code 2 (HTTP 428 confirmation/approval required), stop and present the proposed action clearly for explicit confirmation before re-calling with \`--confirmation-token\`.`,
      ...(promptOpts.extraRules ?? [])
    );

    if (promptOpts.outro?.trim()) {
      sections.push('', promptOpts.outro.trim());
    }
    return sections.join('\n');
  };

  const callHook = async (hookName: LifecycleHookName, payload: Readonly<Record<string, unknown>> = {}): Promise<string> =>
    callLifecycleHooks(hookProviders, hookName, payload);

  const lifecycleHookProvider = (): LifecycleHookProvider => ({
    name: 'vfs',
    callHook: (hookName, payload) => callHook(hookName, payload),
  });

  return {
    mode,
    ops,
    dataPaths,
    memoryPaths,
    ...(memoryMount ? { memoryHydration: memoryMount.hydration } : {}),
    bashTool,
    exec,
    callHook,
    lifecycleHookProvider,
    ...(checklist ? { readChecklist: checklist.readItems } : {}),
    systemPrompt,
    metrics: () => ({
      mode,
      bashCalls: [...bashCalls],
      apiCalls: [...apiCalls],
      dataReads: [...dataReads],
    }),
  };
}

export { createVfsChecklist, VFS_TODO_PATH, type TodoItemStatus, type VfsChecklistController, type VfsTodoItem } from './checklist.js';
export { createVfsMemoryFs, type BuiltVfsMemoryFs, type VfsMemoryConfig } from './memory-projection.js';

export {
  createApiCommand,
  parseApiCliArgs,
  type ApiCommandOptions,
  type VfsApiCallRecord,
  type VfsExtraApiTool,
} from './api-command.js';
export {
  createVfsDataFs,
  inferDataBindings,
  type BuiltVfsDataFs,
  type CreateVfsDataFsOptions,
  type InferDataBindingsOptions,
  type VfsDataBinding,
  type VfsDataReadRecord,
  type VfsJsonBinding,
  type VfsJsonlBinding,
  type VfsLoaderBinding,
  type VfsPatternBinding,
  type VfsStaticBinding,
} from './data-projection.js';
export {
  defaultToolArea,
  extractOpenApiResponseShapes,
  formatToolManPage,
  projectMcpOps,
  summarizeOutputSchema,
  summarizeToolParams,
  type OpsProjectionOptions,
  type ProjectedOps,
} from './ops-projection.js';
export { DynamicLazyFs, ReadOnlyFs, type DynamicFileRule } from './readonly-fs.js';
