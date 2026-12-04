// Optional built-in `./vfs` session checklist + hidden `_Stop` / `_PostCompact`
// lifecycle hooks backed by `/tmp/todo.json` (#941).
import { defineCommand, type CustomCommand, type InMemoryFs } from 'just-bash/browser';
import type { LifecycleHookName, LifecycleHookProvider } from '../agents-lifecycle.js';

export type TodoItemStatus = 'pending' | 'in_progress' | 'done' | 'cancelled';

export interface VfsTodoItem {
  readonly id: string;
  readonly title: string;
  readonly status: TodoItemStatus;
}

export const VFS_TODO_PATH = '/todo.json';
const VALID_STATUSES = new Set<TodoItemStatus>(['pending', 'in_progress', 'done', 'cancelled']);

function sanitizeControlChars(text: string): string {
  // Strip ASCII control characters except tab/newline so model-provided titles stay clean.
  let out = '';
  for (let i = 0; i < text.length; i++) {
    const code = text.charCodeAt(i);
    if ((code >= 0 && code <= 0x08) || code === 0x0b || code === 0x0c || (code >= 0x0e && code <= 0x1f) || code === 0x7f) {
      continue;
    }
    out += text[i];
  }
  return out.trim();
}

function normalizeItems(raw: unknown): VfsTodoItem[] {
  if (!Array.isArray(raw)) return [];
  const out: VfsTodoItem[] = [];
  for (let i = 0; i < raw.length; i++) {
    const entry = raw[i];
    if (!entry || typeof entry !== 'object') continue;
    const rec = entry as Record<string, unknown>;
    const title = sanitizeControlChars(String(rec.title ?? rec.content ?? rec.text ?? ''));
    if (!title) continue;
    const id = sanitizeControlChars(String(rec.id ?? `item-${i + 1}`)) || `item-${i + 1}`;
    const rawStatus = String(rec.status ?? 'pending').trim().toLowerCase() as TodoItemStatus;
    const status: TodoItemStatus = VALID_STATUSES.has(rawStatus) ? rawStatus : 'pending';
    out.push({ id, title, status });
  }
  return out;
}

export interface VfsChecklistController {
  readonly command: CustomCommand;
  readonly hookProvider: LifecycleHookProvider;
  readItems(): Promise<VfsTodoItem[]>;
}

export function createVfsChecklist(tmpFs: InMemoryFs): VfsChecklistController {
  let seq = 0;

  const readItems = async (): Promise<VfsTodoItem[]> => {
    try {
      if (!(await tmpFs.exists(VFS_TODO_PATH))) return [];
      const raw = await tmpFs.readFile(VFS_TODO_PATH);
      return normalizeItems(JSON.parse(raw));
    } catch {
      return [];
    }
  };

  const writeItems = async (items: readonly VfsTodoItem[]): Promise<void> => {
    await tmpFs.writeFile(VFS_TODO_PATH, `${JSON.stringify(items, null, 2)}\n`);
  };

  const formatChecklist = (items: readonly VfsTodoItem[]): string => {
    if (items.length === 0) return '(empty checklist)';
    return items
      .map(it => {
        const mark = it.status === 'done' ? 'x' : it.status === 'in_progress' ? '~' : it.status === 'cancelled' ? '-' : ' ';
        return `- [${mark}] (${it.id}) ${it.title} [${it.status}]`;
      })
      .join('\n');
  };

  const command = defineCommand('todo', async (args, ctx) => {
    const sub = (args[0] ?? 'list').trim().toLowerCase();
    if (sub === 'list' || sub === 'ls') {
      const items = await readItems();
      return { stdout: `${formatChecklist(items)}\n`, stderr: '', exitCode: 0 };
    }
    if (sub === 'add') {
      const title = sanitizeControlChars(args.slice(1).join(' '));
      if (!title) return { stdout: '', stderr: 'usage: todo add <title>\n', exitCode: 1 };
      const items = await readItems();
      const id = `todo-${++seq}`;
      const next = [...items, { id, title, status: 'pending' as const }];
      await writeItems(next);
      return { stdout: `${JSON.stringify({ id, title, status: 'pending' })}\n`, stderr: '', exitCode: 0 };
    }
    if (sub === 'done' || sub === 'complete' || sub === 'start' || sub === 'cancel') {
      const targetId = sanitizeControlChars(args[1] ?? '');
      if (!targetId) return { stdout: '', stderr: `usage: todo ${sub} <id>\n`, exitCode: 1 };
      const items = await readItems();
      const nextStatus: TodoItemStatus = sub === 'start' ? 'in_progress' : sub === 'cancel' ? 'cancelled' : 'done';
      let found = false;
      const next = items.map(it => {
        if (it.id === targetId) {
          found = true;
          return { ...it, status: nextStatus };
        }
        return it;
      });
      if (!found) return { stdout: '', stderr: `todo: unknown item id "${targetId}"\n`, exitCode: 1 };
      await writeItems(next);
      return { stdout: `${formatChecklist(next)}\n`, stderr: '', exitCode: 0 };
    }
    if (sub === 'set' || sub === 'replace') {
      const stdinStr =
        typeof ctx.stdin === 'string'
          ? ctx.stdin
          : ctx.stdin
            ? String(ctx.stdin)
            : '';
      const rawJson = args.slice(1).join(' ').trim() || stdinStr.trim();
      if (!rawJson) return { stdout: '', stderr: 'usage: todo set <json-array>\n', exitCode: 1 };
      let parsed: unknown;
      try {
        parsed = JSON.parse(rawJson);
      } catch (err) {
        return { stdout: '', stderr: `todo set: invalid JSON: ${err instanceof Error ? err.message : String(err)}\n`, exitCode: 1 };
      }
      if (!Array.isArray(parsed)) {
        return { stdout: '', stderr: 'todo set: expected a JSON array of checklist items\n', exitCode: 1 };
      }
      const prev = await readItems();
      const next = normalizeItems(parsed);
      const nextIds = new Set(next.map(it => it.id));
      const droppedOpen = prev.filter(
        it => (it.status === 'pending' || it.status === 'in_progress') && !nextIds.has(it.id)
      );
      await writeItems(next);
      const warn =
        droppedOpen.length > 0
          ? `warning: silently removed ${droppedOpen.length} unfinished item(s) without marking them done: ${droppedOpen.map(d => `${d.id} (${d.title})`).join(', ')}\n`
          : '';
      return { stdout: `${formatChecklist(next)}\n`, stderr: warn, exitCode: 0 };
    }
    if (sub === 'clear') {
      const prev = await readItems();
      const open = prev.filter(it => it.status === 'pending' || it.status === 'in_progress');
      await writeItems([]);
      const warn =
        open.length > 0
          ? `warning: cleared ${open.length} unfinished item(s) without marking them done\n`
          : '';
      return { stdout: 'cleared\n', stderr: warn, exitCode: 0 };
    }
    return {
      stdout: '',
      stderr: 'usage: todo <list|add|start|done|cancel|set|clear>\n',
      exitCode: 1,
    };
  });

  const hookProvider: LifecycleHookProvider = {
    name: 'vfs-checklist',
    callHook: async (hookName: LifecycleHookName) => {
      const items = await readItems();
      if (items.length === 0) return '';
      const open = items.filter(it => it.status === 'pending' || it.status === 'in_progress');
      if (hookName === '_Stop') {
        if (open.length === 0) return '';
        return (
          `Checklist still has ${open.length} open item(s) in /tmp/todo.json:\n` +
          `${formatChecklist(open)}\n` +
          `Complete or explicitly cancel remaining items before finishing.`
        );
      }
      if (hookName === '_PostCompact') {
        return `Active session checklist (/tmp/todo.json):\n${formatChecklist(items)}`;
      }
      return '';
    },
  };

  return { command, hookProvider, readItems };
}
