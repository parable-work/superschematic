// Pluggable TypeScript compiler interface and built-in zero-dependency,
// Workers-safe line-preserving TypeScript type-stripper + relative VFS module
// bundler for `@superschematic/http-runtime/vfs` Code Mode.
//
// Zero `node:*` or `bun:*` imports; never calls `eval` or `new Function`.

export interface VfsTypeCheckDiagnostic {
  readonly file: string;
  readonly line: number;
  readonly column: number;
  readonly message: string;
  readonly severity: 'error' | 'warning';
}

export interface VfsTsCompileRequest {
  /** Entry VFS path (e.g. `/tmp/reconcile.ts` or `/scripts/daily.ts`). */
  readonly entryPath: string;
  /** Entry TypeScript/JavaScript source code. */
  readonly source: string;
  /** Reader for resolving relative VFS imports (`./lib.ts`, `/scripts/lib/x.ts`) and `/ops/<area>/types.d.ts`. */
  readonly readVfsFile: (path: string) => Promise<string | undefined>;
  /** When true, perform static typechecking/validation without necessarily emitting code. */
  readonly checkOnly?: boolean;
}

export interface VfsTsCompileResult {
  readonly ok: boolean;
  /** Executable JavaScript body (supports top-level `await` and `return`) when `ok === true`. */
  readonly jsCode?: string;
  readonly diagnostics: readonly VfsTypeCheckDiagnostic[];
  /** Absolute VFS paths of all resolved module dependencies (excluding `entryPath`). */
  readonly dependencies?: readonly string[];
}

export interface VfsTsCompiler {
  readonly name: string;
  readonly supportsTypeCheck: boolean;
  compile(request: VfsTsCompileRequest): Promise<VfsTsCompileResult>;
}

type TokenKind = 'ident' | 'number' | 'string' | 'template' | 'regex' | 'punct' | 'comment' | 'eof';

interface Token {
  readonly kind: TokenKind;
  readonly value: string;
  readonly start: number;
  readonly end: number;
  readonly line: number;
  readonly col: number;
  /** True when at least one newline occurred between the previous non-comment token and this one. */
  readonly newlineBefore: boolean;
}

const REGEX_PREV_KEYWORDS = new Set([
  'return',
  'throw',
  'case',
  'delete',
  'void',
  'typeof',
  'yield',
  'await',
  'in',
  'of',
  'instanceof',
  'new',
  'do',
  'else',
  'export',
  'default',
]);

const REGEX_PREV_PUNCTS = new Set([
  '(',
  '[',
  '{',
  ',',
  ';',
  ':',
  '=',
  '?',
  '!',
  '&',
  '&&',
  '|',
  '||',
  '??',
  '^',
  '~',
  '+',
  '-',
  '*',
  '/',
  '%',
  '**',
  '<',
  '<=',
  '>',
  '>=',
  '==',
  '!=',
  '===',
  '!==',
  '<<',
  '>>',
  '>>>',
  '+=',
  '-=',
  '*=',
  '/=',
  '%=',
  '&=',
  '|=',
  '^=',
  '&&=',
  '||=',
  '??=',
  '=>',
  '...',
]);

const MULTI_CHAR_PUNCTS = [
  '>>>=',
  '>>>',
  '===',
  '!==',
  '...',
  '**=',
  '<<=',
  '>>=',
  '&&=',
  '||=',
  '??=',
  '=>',
  '?.',
  '??',
  '&&',
  '||',
  '++',
  '--',
  '**',
  '<<',
  '>>',
  '<=',
  '>=',
  '==',
  '!=',
  '+=',
  '-=',
  '*=',
  '/=',
  '%=',
  '&=',
  '|=',
  '^=',
] as const;

function isIdentStart(ch: string): boolean {
  const code = ch.charCodeAt(0);
  return (
    (code >= 65 && code <= 90) ||
    (code >= 97 && code <= 122) ||
    code === 95 ||
    code === 36 ||
    code > 127
  );
}

function isIdentPart(ch: string): boolean {
  const code = ch.charCodeAt(0);
  return isIdentStart(ch) || (code >= 48 && code <= 57);
}

function canStartRegex(prev: Token | undefined): boolean {
  if (!prev) return true;
  if (prev.kind === 'ident') return REGEX_PREV_KEYWORDS.has(prev.value);
  if (prev.kind === 'punct') return REGEX_PREV_PUNCTS.has(prev.value);
  return false;
}

function tokenize(source: string): Token[] {
  const tokens: Token[] = [];
  const len = source.length;
  let i = 0;
  let line = 1;
  let col = 1;
  let sawNewline = false;

  const advance = (n = 1): void => {
    for (let k = 0; k < n && i < len; k++) {
      if (source[i] === '\n') {
        line++;
        col = 1;
      } else {
        col++;
      }
      i++;
    }
  };

  while (i < len) {
    const ch = source[i]!;
    if (ch === ' ' || ch === '\t' || ch === '\r' || ch === '\f' || ch === '\v') {
      advance();
      continue;
    }
    if (ch === '\n') {
      sawNewline = true;
      advance();
      continue;
    }

    const start = i;
    const startLine = line;
    const startCol = col;

    // Single-line comment or shebang on line 1
    if ((ch === '/' && source[i + 1] === '/') || (start === 0 && ch === '#' && source[i + 1] === '!')) {
      while (i < len && source[i] !== '\n') advance();
      tokens.push({
        kind: 'comment',
        value: source.slice(start, i),
        start,
        end: i,
        line: startLine,
        col: startCol,
        newlineBefore: sawNewline,
      });
      continue;
    }

    // Block comment
    if (ch === '/' && source[i + 1] === '*') {
      advance(2);
      while (i < len && !(source[i] === '*' && source[i + 1] === '/')) {
        if (source[i] === '\n') sawNewline = true;
        advance();
      }
      if (i < len) advance(2);
      tokens.push({
        kind: 'comment',
        value: source.slice(start, i),
        start,
        end: i,
        line: startLine,
        col: startCol,
        newlineBefore: sawNewline,
      });
      continue;
    }

    // String literal
    if (ch === '\'' || ch === '"') {
      const quote = ch;
      advance();
      while (i < len && source[i] !== quote) {
        if (source[i] === '\\') advance(2);
        else advance();
      }
      if (i < len) advance();
      tokens.push({
        kind: 'string',
        value: source.slice(start, i),
        start,
        end: i,
        line: startLine,
        col: startCol,
        newlineBefore: sawNewline,
      });
      sawNewline = false;
      continue;
    }

    // Template literal (preserve full raw span including nested `${...}` expressions; expressions inside are also scanned if needed)
    if (ch === '`') {
      advance();
      let depth = 0;
      while (i < len) {
        const c = source[i]!;
        if (c === '\\') {
          advance(2);
          continue;
        }
        if (depth === 0) {
          if (c === '`') {
            advance();
            break;
          }
          if (c === '$' && source[i + 1] === '{') {
            advance(2);
            depth = 1;
            continue;
          }
          advance();
        } else {
          if (c === '\'' || c === '"') {
            const q = c;
            advance();
            while (i < len && source[i] !== q) {
              if (source[i] === '\\') advance(2);
              else advance();
            }
            if (i < len) advance();
          } else if (c === '`') {
            // Nested template literal inside `${...}`
            advance();
            let innerDepth = 0;
            while (i < len) {
              if (source[i] === '\\') {
                advance(2);
                continue;
              }
              if (innerDepth === 0 && source[i] === '`') {
                advance();
                break;
              }
              if (source[i] === '$' && source[i + 1] === '{') {
                advance(2);
                innerDepth++;
                continue;
              }
              if (innerDepth > 0 && source[i] === '}') {
                advance();
                innerDepth--;
                continue;
              }
              advance();
            }
          } else if (c === '{') {
            depth++;
            advance();
          } else if (c === '}') {
            depth--;
            advance();
          } else {
            advance();
          }
        }
      }
      tokens.push({
        kind: 'template',
        value: source.slice(start, i),
        start,
        end: i,
        line: startLine,
        col: startCol,
        newlineBefore: sawNewline,
      });
      sawNewline = false;
      continue;
    }

    // Regex literal (context-sensitive)
    const prevNonComment = findPrevNonComment(tokens);
    if (ch === '/' && canStartRegex(prevNonComment)) {
      advance();
      let inClass = false;
      while (i < len && source[i] !== '\n') {
        const c = source[i]!;
        if (c === '\\') {
          advance(2);
          continue;
        }
        if (c === '[') {
          inClass = true;
          advance();
          continue;
        }
        if (c === ']') {
          inClass = false;
          advance();
          continue;
        }
        if (c === '/' && !inClass) {
          advance();
          while (i < len && /[a-z]/iu.test(source[i]!)) advance();
          break;
        }
        advance();
      }
      tokens.push({
        kind: 'regex',
        value: source.slice(start, i),
        start,
        end: i,
        line: startLine,
        col: startCol,
        newlineBefore: sawNewline,
      });
      sawNewline = false;
      continue;
    }

    // Number literal
    if ((ch >= '0' && ch <= '9') || (ch === '.' && i + 1 < len && source[i + 1]! >= '0' && source[i + 1]! <= '9')) {
      while (i < len && /[0-9a-fA-FxXoObBn._]/u.test(source[i]!)) {
        if ((source[i] === 'e' || source[i] === 'E') && (source[i + 1] === '+' || source[i + 1] === '-')) {
          advance(2);
          continue;
        }
        advance();
      }
      tokens.push({
        kind: 'number',
        value: source.slice(start, i),
        start,
        end: i,
        line: startLine,
        col: startCol,
        newlineBefore: sawNewline,
      });
      sawNewline = false;
      continue;
    }

    // Identifier / keyword
    if (isIdentStart(ch)) {
      while (i < len && isIdentPart(source[i]!)) advance();
      tokens.push({
        kind: 'ident',
        value: source.slice(start, i),
        start,
        end: i,
        line: startLine,
        col: startCol,
        newlineBefore: sawNewline,
      });
      sawNewline = false;
      continue;
    }

    // Punctuator
    let matched: string | null = null;
    for (const p of MULTI_CHAR_PUNCTS) {
      if (source.startsWith(p, i)) {
        matched = p;
        break;
      }
    }
    const punct = matched ?? ch;
    advance(punct.length);
    tokens.push({
      kind: 'punct',
      value: punct,
      start,
      end: i,
      line: startLine,
      col: startCol,
      newlineBefore: sawNewline,
    });
    sawNewline = false;
  }

  tokens.push({
    kind: 'eof',
    value: '',
    start: len,
    end: len,
    line,
    col,
    newlineBefore: sawNewline,
  });
  return tokens;
}

function findPrevNonComment(tokens: readonly Token[]): Token | undefined {
  for (let i = tokens.length - 1; i >= 0; i--) {
    if (tokens[i]!.kind !== 'comment') return tokens[i];
  }
  return undefined;
}

function blankSpan(chars: string[], start: number, end: number): void {
  for (let i = start; i < end && i < chars.length; i++) {
    if (chars[i] !== '\n' && chars[i] !== '\r') {
      chars[i] = ' ';
    }
  }
}

function findMatchingCloser(tokens: readonly Token[], openIdx: number, open: string, close: string): number {
  let depth = 0;
  for (let i = openIdx; i < tokens.length; i++) {
    const t = tokens[i]!;
    if (t.kind === 'punct') {
      if (t.value === open) depth++;
      else if (t.value === close) {
        depth--;
        if (depth === 0) return i;
      }
    }
  }
  return -1;
}

/**
 * Finds the end index (exclusive) of a TypeScript type expression starting at `startIdx`,
 * stopping when any token in `stopPuncts` (or `stopKeywords`) is reached at nesting depth 0.
 */
function scanTypeEnd(
  tokens: readonly Token[],
  startIdx: number,
  stopPuncts: ReadonlySet<string>,
  stopKeywords: ReadonlySet<string> = new Set(),
  stopOnTopNewline = false
): number {
  let paren = 0;
  let bracket = 0;
  let brace = 0;
  let angle = 0;
  let i = startIdx;

  while (i < tokens.length) {
    const t = tokens[i]!;
    if (t.kind === 'eof') return i;

    const atTop = paren === 0 && bracket === 0 && brace === 0 && angle === 0;
    if (atTop) {
      // Allow balanced generic type arguments like `Promise<OrderRow>` even when `<` is in stopPuncts (e.g. `as T < y`).
      if (t.kind === 'punct' && t.value === '<' && i > startIdx && findGenericAngleClose(tokens, i, false) > i) {
        angle++;
        i++;
        continue;
      }
      if (t.kind === 'punct' && stopPuncts.has(t.value)) return i;
      if (t.kind === 'ident' && stopKeywords.has(t.value)) return i;
      if (stopOnTopNewline && i > startIdx && t.newlineBefore) {
        // Continue multiline union/intersection/conditional types when line starts or ended with a type connector.
        const prev = tokens[i - 1]!;
        const prevContinues =
          prev.kind === 'punct' && (prev.value === '|' || prev.value === '&' || prev.value === '?' || prev.value === ':' || prev.value === ',');
        const currContinues =
          t.kind === 'punct' && (t.value === '|' || t.value === '&' || t.value === '?' || t.value === ':');
        if (!prevContinues && !currContinues) return i;
      }
    }

    if (t.kind === 'punct') {
      if (t.value === '(') paren++;
      else if (t.value === ')') {
        if (paren === 0) return i;
        paren--;
      } else if (t.value === '[') bracket++;
      else if (t.value === ']') {
        if (bracket === 0) return i;
        bracket--;
      } else if (t.value === '{') brace++;
      else if (t.value === '}') {
        if (brace === 0) return i;
        brace--;
      } else if (t.value === '<') {
        angle++;
      } else if (t.value === '>') {
        if (angle > 0) angle--;
      } else if (t.value === '>>' && angle > 0) {
        angle = Math.max(0, angle - 2);
      } else if (t.value === '>>>' && angle > 0) {
        angle = Math.max(0, angle - 3);
      }
    }
    i++;
  }
  return i;
}

/**
 * Checks whether `<` at `openIdx` begins a balanced TypeScript generic argument/parameter list `<...>`
 * and returns the index of the closing `>` token (or -1 if this looks like a comparison operator).
 */
function findGenericAngleClose(tokens: readonly Token[], openIdx: number, allowEqualsInDefault: boolean): number {
  if (tokens[openIdx]?.kind !== 'punct' || tokens[openIdx]?.value !== '<') return -1;
  let angle = 0;
  let paren = 0;
  let bracket = 0;
  let brace = 0;

  for (let i = openIdx; i < tokens.length; i++) {
    const t = tokens[i]!;
    if (t.kind === 'eof') return -1;
    if (t.kind === 'punct') {
      if (t.value === ';') {
        if (brace === 0) return -1;
      } else if (
        paren === 0 &&
        bracket === 0 &&
        brace === 0 &&
        (t.value === '&&' || t.value === '||' || t.value === '==' || t.value === '!=' || t.value === '===' || t.value === '!==' || t.value === '<=' || t.value === '>=')
      ) {
        return -1;
      } else if (!allowEqualsInDefault && paren === 0 && bracket === 0 && brace === 0 && t.value === '=') {
        return -1;
      } else if (t.value === '(') paren++;
      else if (t.value === ')') {
        if (paren === 0) return -1;
        paren--;
      } else if (t.value === '[') bracket++;
      else if (t.value === ']') {
        if (bracket === 0) return -1;
        bracket--;
      } else if (t.value === '{') brace++;
      else if (t.value === '}') {
        if (brace === 0) return -1;
        brace--;
      } else if (t.value === '<') {
        angle++;
      } else if (t.value === '>') {
        angle--;
        if (angle === 0) return i;
      } else if (t.value === '>>') {
        angle -= 2;
        if (angle === 0) return i;
        if (angle < 0) return -1;
      } else if (t.value === '>>>') {
        angle -= 3;
        if (angle === 0) return i;
        if (angle < 0) return -1;
      }
    }
  }
  return -1;
}

const STATEMENT_START_PUNCTS = new Set([';', '{', '}', '']);

function isStatementStart(tokens: readonly Token[], idx: number): boolean {
  if (idx === 0) return true;
  const prev = tokens[idx - 1]!;
  if (prev.kind === 'punct' && STATEMENT_START_PUNCTS.has(prev.value)) return true;
  if (tokens[idx]!.newlineBefore && prev.kind !== 'punct') return true;
  if (tokens[idx]!.newlineBefore && prev.kind === 'punct' && (prev.value === ')' || prev.value === ']' || prev.value === '++' || prev.value === '--')) {
    return true;
  }
  if (prev.kind === 'ident' && prev.value === 'export') return true;
  return false;
}

const PARAM_MODIFIERS = new Set(['public', 'private', 'protected', 'readonly']);
const CLASS_MEMBER_MODIFIERS = new Set(['public', 'private', 'protected', 'readonly', 'override', 'abstract']);
const EXPRESSION_END_KEYWORDS = new Set(['this', 'super', 'true', 'false', 'null']);

function stripParameterList(
  tokens: readonly Token[],
  openParenIdx: number,
  closeParenIdx: number,
  chars: string[],
  diagnostics: VfsTypeCheckDiagnostic[],
  file: string,
  isConstructor: boolean
): void {
  let depthParen = 0;
  let depthBrace = 0;
  let depthBracket = 0;
  let atParamStart = true;

  for (let i = openParenIdx + 1; i < closeParenIdx; i++) {
    const t = tokens[i]!;
    if (depthParen === 0 && depthBrace === 0 && depthBracket === 0) {
      if (t.kind === 'punct' && t.value === ',') {
        atParamStart = true;
        continue;
      }
      if (atParamStart && isConstructor && t.kind === 'ident' && PARAM_MODIFIERS.has(t.value)) {
        const next = tokens[i + 1];
        if (next && next.kind === 'ident' && next.value !== ':' && next.value !== ',' && next.value !== ')') {
          diagnostics.push({
            file,
            line: t.line,
            column: t.col,
            severity: 'error',
            message: `TypeScript parameter property "${t.value} ${next.value}" is not supported in type-strip mode; declare the field and assign it in the constructor body instead.`,
          });
          return;
        }
      }
      if (t.kind === 'punct' && t.value === '?' && i + 1 <= closeParenIdx) {
        const next = tokens[i + 1]!;
        if (next.kind === 'punct' && (next.value === ':' || next.value === ',' || next.value === ')' || next.value === '=')) {
          blankSpan(chars, t.start, t.end);
          atParamStart = false;
          continue;
        }
      }
      if (t.kind === 'punct' && t.value === ':') {
        const typeEnd = scanTypeEnd(tokens, i + 1, new Set([',', ')', '=']));
        const endPos = typeEnd > i + 1 ? tokens[typeEnd - 1]!.end : t.end;
        blankSpan(chars, t.start, endPos);
        i = typeEnd - 1;
        atParamStart = false;
        continue;
      }
      // `this: Foo` fake parameter
      if (atParamStart && t.kind === 'ident' && t.value === 'this' && tokens[i + 1]?.kind === 'punct' && tokens[i + 1]?.value === ':') {
        const typeEnd = scanTypeEnd(tokens, i + 2, new Set([',', ')']));
        const trailingComma = tokens[typeEnd]?.kind === 'punct' && tokens[typeEnd]?.value === ',' ? tokens[typeEnd]!.end : tokens[typeEnd - 1]!.end;
        blankSpan(chars, t.start, trailingComma);
        i = tokens[typeEnd]?.value === ',' ? typeEnd : typeEnd - 1;
        atParamStart = true;
        continue;
      }
      if (t.kind === 'punct' && t.value === '=') {
        // Default value expression — skip until top-level `,` or `)`
        atParamStart = false;
        continue;
      }
      atParamStart = false;
    }

    if (t.kind === 'punct') {
      if (t.value === '(') depthParen++;
      else if (t.value === ')') depthParen--;
      else if (t.value === '{') depthBrace++;
      else if (t.value === '}') depthBrace--;
      else if (t.value === '[') depthBracket++;
      else if (t.value === ']') depthBracket--;
    }
  }
}

/**
 * Strips TypeScript type syntax from a single source file while preserving exact line
 * and column positions. Returns diagnostics if unsupported runtime-emitting TS syntax
 * (`enum`, `namespace`, parameter properties) is encountered.
 */
export function stripTypeScriptTypes(
  source: string,
  file = '<inline>.ts'
): { readonly ok: boolean; readonly code: string; readonly diagnostics: readonly VfsTypeCheckDiagnostic[] } {
  const rawTokens = tokenize(source);
  const tokens = rawTokens.filter(t => t.kind !== 'comment');
  const chars = [...source];
  const diagnostics: VfsTypeCheckDiagnostic[] = [];

  // Track class body brace depths to strip class member modifiers & property type annotations safely.
  const braceKinds: ('class' | 'other')[] = [];

  // First pass: strip template literal `${ ... }` inner TS syntax recursively if any template has interpolations.
  for (const t of tokens) {
    if (t.kind === 'template' && t.value.includes('${')) {
      stripTemplateExpressions(t.value, t.start, chars, diagnostics, file);
    }
  }

  for (let i = 0; i < tokens.length - 1; i++) {
    const t = tokens[i]!;
    const prev = i > 0 ? tokens[i - 1] : undefined;
    const next = tokens[i + 1];

    // Track braces for class bodies
    if (t.kind === 'punct' && t.value === '{') {
      const isClassBody = prev && ((prev.kind === 'ident' && prev.value === 'class') || isClassHeaderBeforeBrace(tokens, i));
      braceKinds.push(isClassBody ? 'class' : 'other');
      continue;
    }
    if (t.kind === 'punct' && t.value === '}') {
      braceKinds.pop();
      continue;
    }

    const inClassBody = braceKinds.length > 0 && braceKinds[braceKinds.length - 1] === 'class';

    // Reject unsupported runtime-emitting TS constructs: `enum` / `const enum` / `namespace`
    if (isStatementStart(tokens, i) && t.kind === 'ident') {
      if (t.value === 'enum' && next?.kind === 'ident') {
        diagnostics.push({
          file,
          line: t.line,
          column: t.col,
          severity: 'error',
          message: `TypeScript "enum ${next.value}" is not supported in type-strip mode; use a plain object with "as const" instead.`,
        });
        continue;
      }
      if (t.value === 'const' && next?.kind === 'ident' && next.value === 'enum' && tokens[i + 2]?.kind === 'ident') {
        diagnostics.push({
          file,
          line: t.line,
          column: t.col,
          severity: 'error',
          message: `TypeScript "const enum ${tokens[i + 2]!.value}" is not supported in type-strip mode; use a plain object with "as const" instead.`,
        });
        continue;
      }
      if (t.value === 'namespace' && next?.kind === 'ident') {
        diagnostics.push({
          file,
          line: t.line,
          column: t.col,
          severity: 'error',
          message: `TypeScript "namespace ${next.value}" is not supported in type-strip mode; use a plain object or ES module exports instead.`,
        });
        continue;
      }
    }

    // 1. `import type ...` and inline `type` specifiers inside `import { type Foo, bar } from '...'`
    if (t.kind === 'ident' && t.value === 'import' && isStatementStart(tokens, i)) {
      if (next?.kind === 'ident' && next.value === 'type') {
        const endIdx = findStatementEnd(tokens, i);
        blankSpan(chars, t.start, tokens[endIdx]!.end);
        i = endIdx;
        continue;
      }
      if (next?.kind === 'punct' && next.value === '{') {
        const closeBrace = findMatchingCloser(tokens, i + 1, '{', '}');
        if (closeBrace > i + 1) {
          stripInlineTypeImportSpecifiers(tokens, i + 1, closeBrace, chars);
        }
      }
      continue;
    }

    // 2. `export type ...` / `export interface ...`
    if (t.kind === 'ident' && t.value === 'export' && isStatementStart(tokens, i)) {
      if (next?.kind === 'ident' && (next.value === 'type' || next.value === 'interface')) {
        if (next.value === 'interface') {
          const braceIdx = findNextPunct(tokens, i + 2, '{');
          if (braceIdx >= 0) {
            const closeIdx = findMatchingCloser(tokens, braceIdx, '{', '}');
            if (closeIdx >= 0) {
              blankSpan(chars, t.start, tokens[closeIdx]!.end);
              i = closeIdx;
              continue;
            }
          }
        } else {
          const endIdx = findTypeAliasOrExportTypeEnd(tokens, i + 2);
          blankSpan(chars, t.start, tokens[endIdx]!.end);
          i = endIdx;
          continue;
        }
      }
      continue;
    }

    // 3. `declare ...` ambient statements
    if (t.kind === 'ident' && t.value === 'declare' && isStatementStart(tokens, i)) {
      const endIdx = findDeclareStatementEnd(tokens, i);
      blankSpan(chars, t.start, tokens[endIdx]!.end);
      i = endIdx;
      continue;
    }

    // 4. `interface Foo<T> extends Bar { ... }`
    if (t.kind === 'ident' && t.value === 'interface' && isStatementStart(tokens, i) && next?.kind === 'ident') {
      const braceIdx = findNextPunct(tokens, i + 2, '{');
      if (braceIdx >= 0) {
        const closeIdx = findMatchingCloser(tokens, braceIdx, '{', '}');
        if (closeIdx >= 0) {
          blankSpan(chars, t.start, tokens[closeIdx]!.end);
          i = closeIdx;
          continue;
        }
      }
    }

    // 5. `type Foo<T> = ...;`
    if (t.kind === 'ident' && t.value === 'type' && isStatementStart(tokens, i) && next?.kind === 'ident') {
      // Ensure `=` follows identifier (optionally after `<...>`)
      let eqProbe = i + 2;
      if (tokens[eqProbe]?.kind === 'punct' && tokens[eqProbe]?.value === '<') {
        const closeAngle = findGenericAngleClose(tokens, eqProbe, true);
        if (closeAngle >= 0) eqProbe = closeAngle + 1;
      }
      if (tokens[eqProbe]?.kind === 'punct' && tokens[eqProbe]?.value === '=') {
        const endIdx = findTypeAliasEnd(tokens, eqProbe + 1);
        blankSpan(chars, t.start, tokens[endIdx]!.end);
        i = endIdx;
        continue;
      }
    }

    // 6. `class Foo<T> extends Bar<U> implements Baz, Qux {`
    if (t.kind === 'ident' && t.value === 'class') {
      let cur = i + 1;
      if (tokens[cur]?.kind === 'ident' && tokens[cur]?.value !== 'extends' && tokens[cur]?.value !== 'implements') {
        cur++;
      }
      if (tokens[cur]?.kind === 'punct' && tokens[cur]?.value === '<') {
        const closeAngle = findGenericAngleClose(tokens, cur, true);
        if (closeAngle >= 0) {
          blankSpan(chars, tokens[cur]!.start, tokens[closeAngle]!.end);
          cur = closeAngle + 1;
        }
      }
      if (tokens[cur]?.kind === 'ident' && tokens[cur]?.value === 'extends') {
        cur++;
        // Skip base class expression until `implements` or `{`, stripping any generic `<...>` on base class
        while (cur < tokens.length && !(tokens[cur]?.kind === 'punct' && tokens[cur]?.value === '{') && !(tokens[cur]?.kind === 'ident' && tokens[cur]?.value === 'implements')) {
          if (tokens[cur]?.kind === 'punct' && tokens[cur]?.value === '<') {
            const closeAngle = findGenericAngleClose(tokens, cur, false);
            if (closeAngle >= 0) {
              blankSpan(chars, tokens[cur]!.start, tokens[closeAngle]!.end);
              cur = closeAngle + 1;
              continue;
            }
          }
          cur++;
        }
      }
      if (tokens[cur]?.kind === 'ident' && tokens[cur]?.value === 'implements') {
        const implStart = tokens[cur]!.start;
        const braceIdx = findNextPunct(tokens, cur + 1, '{');
        if (braceIdx > cur) {
          blankSpan(chars, implStart, tokens[braceIdx - 1]!.end);
        }
      }
      continue;
    }

    // 7. Class member modifiers & field type annotations inside class body
    if (inClassBody && t.kind === 'ident' && CLASS_MEMBER_MODIFIERS.has(t.value) && isStatementStart(tokens, i)) {
      if (next && (next.kind === 'ident' || next.kind === 'punct' && next.value === '[')) {
        blankSpan(chars, t.start, t.end);
        continue;
      }
    }
    if (inClassBody && t.kind === 'ident' && isStatementStart(tokens, i)) {
      // Field: `foo?: string = 'x';` or `foo!: string;` or `foo: string;`
      let probe = i + 1;
      if (tokens[probe]?.kind === 'punct' && (tokens[probe]?.value === '?' || tokens[probe]?.value === '!')) {
        if (tokens[probe + 1]?.kind === 'punct' && (tokens[probe + 1]?.value === ':' || tokens[probe + 1]?.value === ';' || tokens[probe + 1]?.value === '=')) {
          blankSpan(chars, tokens[probe]!.start, tokens[probe]!.end);
          probe++;
        }
      }
      if (tokens[probe]?.kind === 'punct' && tokens[probe]?.value === ':') {
        const typeEnd = scanTypeEnd(tokens, probe + 1, new Set(['=', ';', '}']), new Set(), true);
        if (typeEnd > probe + 1) {
          blankSpan(chars, tokens[probe]!.start, tokens[typeEnd - 1]!.end);
          i = typeEnd - 1;
          continue;
        }
      }
    }

    // 8. `function [name]<T>(params): ReturnType {`
    if (t.kind === 'ident' && t.value === 'function') {
      let cur = i + 1;
      if (tokens[cur]?.kind === 'punct' && tokens[cur]?.value === '*') cur++;
      if (tokens[cur]?.kind === 'ident') cur++;
      if (tokens[cur]?.kind === 'punct' && tokens[cur]?.value === '<') {
        const closeAngle = findGenericAngleClose(tokens, cur, true);
        if (closeAngle >= 0) {
          blankSpan(chars, tokens[cur]!.start, tokens[closeAngle]!.end);
          cur = closeAngle + 1;
        }
      }
      if (tokens[cur]?.kind === 'punct' && tokens[cur]?.value === '(') {
        const closeParen = findMatchingCloser(tokens, cur, '(', ')');
        if (closeParen > cur) {
          stripParameterList(tokens, cur, closeParen, chars, diagnostics, file, false);
          let after = closeParen + 1;
          if (tokens[after]?.kind === 'punct' && tokens[after]?.value === ':') {
            const retEnd = scanTypeEnd(tokens, after + 1, new Set(['{', ';']));
            if (retEnd > after + 1) {
              blankSpan(chars, tokens[after]!.start, tokens[retEnd - 1]!.end);
            }
          }
        }
      }
      continue;
    }

    // 9. Variable declarations: `const/let/var x!: Type = ...` or `const { a, b }: Type = ...` or `const [a, b]: Type = ...`
    if (t.kind === 'ident' && (t.value === 'const' || t.value === 'let' || t.value === 'var')) {
      let cur = i + 1;
      if (tokens[cur]?.kind === 'ident') {
        cur++;
      } else if (tokens[cur]?.kind === 'punct' && (tokens[cur]?.value === '{' || tokens[cur]?.value === '[')) {
        const closer = tokens[cur]!.value === '{' ? '}' : ']';
        const match = findMatchingCloser(tokens, cur, tokens[cur]!.value, closer);
        if (match > cur) cur = match + 1;
      } else {
        continue;
      }
      // Definite assignment `let x!: string;`
      if (tokens[cur]?.kind === 'punct' && tokens[cur]?.value === '!' && tokens[cur + 1]?.kind === 'punct' && tokens[cur + 1]?.value === ':') {
        blankSpan(chars, tokens[cur]!.start, tokens[cur]!.end);
        cur++;
      }
      if (tokens[cur]?.kind === 'punct' && tokens[cur]?.value === ':') {
        const typeEnd = scanTypeEnd(tokens, cur + 1, new Set(['=', ';', ',', ')']), new Set(['of', 'in']), true);
        if (typeEnd > cur + 1) {
          blankSpan(chars, tokens[cur]!.start, tokens[typeEnd - 1]!.end);
          i = typeEnd - 1;
          continue;
        }
      }
      continue;
    }

    // 10. Arrow functions & class/object methods: `[<T>](params)[: ReturnType] =>` or `method<T>(params): ReturnType {`
    if (t.kind === 'punct' && t.value === '(') {
      const closeParen = findMatchingCloser(tokens, i, '(', ')');
      if (closeParen > i) {
        let after = closeParen + 1;
        let retStart = -1;
        let retEnd = -1;
        if (tokens[after]?.kind === 'punct' && tokens[after]?.value === ':') {
          const candidateEnd = scanTypeEnd(tokens, after + 1, new Set(['=>', '{', ';']));
          const stopTok = tokens[candidateEnd];
          if (candidateEnd > after + 1 && stopTok?.kind === 'punct' && (stopTok.value === '=>' || stopTok.value === '{')) {
            retStart = tokens[after]!.start;
            retEnd = tokens[candidateEnd - 1]!.end;
            after = candidateEnd;
          }
        }
        const afterTok = tokens[after];
        const isArrow = afterTok?.kind === 'punct' && afterTok.value === '=>';
        const isMethod =
          afterTok?.kind === 'punct' &&
          afterTok.value === '{' &&
          prev &&
          prev.kind === 'ident' &&
          !['if', 'for', 'while', 'switch', 'catch', 'with'].includes(prev.value);

        if (isArrow || isMethod) {
          // If preceded by a generic `<T>` right before `(`, blank it too.
          if (prev?.kind === 'punct' && prev.value === '>') {
            const genOpen = findMatchingGenericOpenBefore(tokens, i - 1);
            if (genOpen >= 0) {
              const beforeGen = genOpen > 0 ? tokens[genOpen - 1] : undefined;
              if (
                !beforeGen ||
                (beforeGen.kind === 'punct' && ['=', '(', ',', ';', '{', ':', '=>', '?'].includes(beforeGen.value)) ||
                (beforeGen.kind === 'ident' && (beforeGen.value === 'async' || beforeGen.value === 'return' || isMethod))
              ) {
                blankSpan(chars, tokens[genOpen]!.start, prev.end);
              }
            }
          }
          const isCtor = Boolean(isMethod && inClassBody && prev?.value === 'constructor');
          stripParameterList(tokens, i, closeParen, chars, diagnostics, file, isCtor);
          if (retStart >= 0 && retEnd > retStart) {
            blankSpan(chars, retStart, retEnd);
          }
        }
      }
      continue;
    }

    // 11. Type assertions `expr as Type` and `expr satisfies Type`
    if (
      t.kind === 'ident' &&
      (t.value === 'as' || t.value === 'satisfies') &&
      prev &&
      isExpressionEndToken(prev) &&
      !isInsideImportOrExportClause(tokens, i)
    ) {
      const stopPuncts = new Set([',', ';', ')', ']', '}', '&&', '||', '??', '==', '!=', '===', '!==', '<', '<=', '>', '>=', '+', '-', '*', '/', '%', '?', ':', '=']);
      const typeEnd = scanTypeEnd(tokens, i + 1, stopPuncts, new Set(['as', 'satisfies', 'in', 'of', 'instanceof']), true);
      if (typeEnd > i + 1) {
        blankSpan(chars, t.start, tokens[typeEnd - 1]!.end);
        i = typeEnd - 1;
        continue;
      }
    }

    // 12. Generic call/instantiation arguments: `fn<string>(x)`, `new Map<string, number>()`
    if (t.kind === 'punct' && t.value === '<' && prev && (prev.kind === 'ident' || (prev.kind === 'punct' && prev.value === ']'))) {
      const closeAngle = findGenericAngleClose(tokens, i, false);
      if (closeAngle > i) {
        const afterAngle = tokens[closeAngle + 1];
        if (afterAngle && ((afterAngle.kind === 'punct' && afterAngle.value === '(') || afterAngle.kind === 'template')) {
          blankSpan(chars, t.start, tokens[closeAngle]!.end);
          i = closeAngle;
          continue;
        }
      }
    }

    // 13. Non-null assertion operator: `foo!.bar`, `arr[0]!`, `get()!`
    if (
      t.kind === 'punct' &&
      t.value === '!' &&
      !t.newlineBefore &&
      prev &&
      isExpressionEndToken(prev) &&
      next &&
      !(next.kind === 'punct' && next.value === '=') &&
      !(next.kind === 'ident' && !next.newlineBefore) &&
      !(next.kind === 'number' && !next.newlineBefore)
    ) {
      blankSpan(chars, t.start, t.end);
      continue;
    }
  }

  return {
    ok: diagnostics.length === 0,
    code: chars.join(''),
    diagnostics,
  };
}

function stripTemplateExpressions(
  rawTemplate: string,
  templateStartOffset: number,
  chars: string[],
  diagnostics: VfsTypeCheckDiagnostic[],
  file: string
): void {
  let i = 1; // skip opening backtick
  const len = rawTemplate.length - 1;
  while (i < len) {
    if (rawTemplate[i] === '\\') {
      i += 2;
      continue;
    }
    if (rawTemplate[i] === '$' && rawTemplate[i + 1] === '{') {
      const exprStart = i + 2;
      let depth = 1;
      i = exprStart;
      while (i < len && depth > 0) {
        const c = rawTemplate[i]!;
        if (c === '\\') {
          i += 2;
          continue;
        }
        if (c === '\'' || c === '"') {
          const q = c;
          i++;
          while (i < len && rawTemplate[i] !== q) {
            if (rawTemplate[i] === '\\') i += 2;
            else i++;
          }
          i++;
          continue;
        }
        if (c === '{') depth++;
        else if (c === '}') {
          depth--;
          if (depth === 0) break;
        }
        i++;
      }
      const exprSrc = rawTemplate.slice(exprStart, i);
      if (exprSrc.trim()) {
        const stripped = stripTypeScriptTypes(exprSrc, file);
        for (const d of stripped.diagnostics) diagnostics.push(d);
        for (let k = 0; k < stripped.code.length; k++) {
          chars[templateStartOffset + exprStart + k] = stripped.code[k]!;
        }
      }
      i++;
      continue;
    }
    i++;
  }
}

function isExpressionEndToken(tok: Token): boolean {
  if (tok.kind === 'ident') {
    return (
      EXPRESSION_END_KEYWORDS.has(tok.value) ||
      !['return', 'throw', 'case', 'delete', 'void', 'typeof', 'yield', 'await', 'in', 'of', 'instanceof', 'new', 'const', 'let', 'var', 'function', 'class', 'if', 'else', 'for', 'while', 'do', 'switch', 'try', 'catch', 'finally', 'import', 'export', 'from'].includes(tok.value)
    );
  }
  if (tok.kind === 'number' || tok.kind === 'string' || tok.kind === 'template' || tok.kind === 'regex') return true;
  if (tok.kind === 'punct' && (tok.value === ')' || tok.value === ']' || tok.value === '}' || tok.value === '++' || tok.value === '--')) {
    return true;
  }
  return false;
}

function isInsideImportOrExportClause(tokens: readonly Token[], asIdx: number): boolean {
  let depth = 0;
  for (let i = asIdx - 1; i >= 0; i--) {
    const t = tokens[i]!;
    if (t.kind === 'punct') {
      if (t.value === '}') depth++;
      else if (t.value === '{') {
        if (depth === 0) {
          // Check token before `{`
          const before = i > 0 ? tokens[i - 1] : undefined;
          return before?.kind === 'ident' && (before.value === 'import' || before.value === 'export' || before.value === 'type');
        }
        depth--;
      } else if (t.value === ';') {
        return false;
      }
    } else if (depth === 0 && t.kind === 'ident' && (t.value === 'import' || t.value === 'export')) {
      return true;
    }
  }
  return false;
}

function isClassHeaderBeforeBrace(tokens: readonly Token[], braceIdx: number): boolean {
  for (let i = braceIdx - 1; i >= Math.max(0, braceIdx - 25); i--) {
    const t = tokens[i]!;
    if (t.kind === 'ident' && t.value === 'class') return true;
    if (t.kind === 'punct' && (t.value === ';' || t.value === '{' || t.value === '}')) return false;
  }
  return false;
}

function findMatchingGenericOpenBefore(tokens: readonly Token[], closeIdx: number): number {
  let angle = 0;
  for (let i = closeIdx; i >= 0; i--) {
    const t = tokens[i]!;
    if (t.kind === 'punct') {
      if (t.value === '>') angle++;
      else if (t.value === '>>') angle += 2;
      else if (t.value === '<') {
        angle--;
        if (angle === 0) return i;
      } else if (t.value === ';' || t.value === '{' || t.value === '}') {
        return -1;
      }
    }
  }
  return -1;
}

function findNextPunct(tokens: readonly Token[], startIdx: number, punct: string): number {
  for (let i = startIdx; i < tokens.length; i++) {
    if (tokens[i]!.kind === 'punct' && tokens[i]!.value === punct) return i;
  }
  return -1;
}

function findStatementEnd(tokens: readonly Token[], startIdx: number): number {
  let depth = 0;
  for (let i = startIdx; i < tokens.length - 1; i++) {
    const t = tokens[i]!;
    if (t.kind === 'punct') {
      if (t.value === '{' || t.value === '(' || t.value === '[') depth++;
      else if (t.value === '}' || t.value === ')' || t.value === ']') depth = Math.max(0, depth - 1);
      else if (depth === 0 && t.value === ';') return i;
    }
    if (depth === 0 && i > startIdx && tokens[i + 1]?.newlineBefore && t.kind === 'string') {
      return i;
    }
  }
  return Math.max(startIdx, tokens.length - 2);
}

function findTypeAliasEnd(tokens: readonly Token[], valueStartIdx: number): number {
  const endIdx = scanTypeEnd(tokens, valueStartIdx, new Set([';']), new Set(), true);
  if (tokens[endIdx]?.kind === 'punct' && tokens[endIdx]?.value === ';') return endIdx;
  return Math.max(valueStartIdx, endIdx - 1);
}

function findTypeAliasOrExportTypeEnd(tokens: readonly Token[], afterTypeIdx: number): number {
  const tok = tokens[afterTypeIdx];
  if (tok?.kind === 'punct' && tok.value === '{') {
    const closeBrace = findMatchingCloser(tokens, afterTypeIdx, '{', '}');
    if (closeBrace >= 0) {
      return findStatementEnd(tokens, closeBrace);
    }
  }
  let eqProbe = afterTypeIdx + 1;
  if (tokens[eqProbe]?.kind === 'punct' && tokens[eqProbe]?.value === '<') {
    const closeAngle = findGenericAngleClose(tokens, eqProbe, true);
    if (closeAngle >= 0) eqProbe = closeAngle + 1;
  }
  if (tokens[eqProbe]?.kind === 'punct' && tokens[eqProbe]?.value === '=') {
    return findTypeAliasEnd(tokens, eqProbe + 1);
  }
  return findStatementEnd(tokens, afterTypeIdx);
}

function findDeclareStatementEnd(tokens: readonly Token[], startIdx: number): number {
  const next = tokens[startIdx + 1];
  if (next?.kind === 'ident' && (next.value === 'global' || next.value === 'interface' || next.value === 'namespace' || next.value === 'module' || next.value === 'class')) {
    const braceIdx = findNextPunct(tokens, startIdx + 2, '{');
    if (braceIdx >= 0) {
      const closeIdx = findMatchingCloser(tokens, braceIdx, '{', '}');
      if (closeIdx >= 0) return closeIdx;
    }
  }
  if (next?.kind === 'ident' && next.value === 'type') {
    return findTypeAliasOrExportTypeEnd(tokens, startIdx + 2);
  }
  return findStatementEnd(tokens, startIdx);
}

function stripInlineTypeImportSpecifiers(tokens: readonly Token[], openBrace: number, closeBrace: number, chars: string[]): void {
  for (let i = openBrace + 1; i < closeBrace; i++) {
    const t = tokens[i]!;
    if (t.kind === 'ident' && t.value === 'type') {
      const next = tokens[i + 1];
      // Distinguish `import { type Foo }` from `import { type, other }` or `import { type as t }`
      if (next?.kind === 'ident' && next.value !== 'as') {
        let endIdx = i + 1;
        if (tokens[endIdx + 1]?.kind === 'ident' && tokens[endIdx + 1]?.value === 'as' && tokens[endIdx + 2]?.kind === 'ident') {
          endIdx += 2;
        }
        const trailingComma = tokens[endIdx + 1]?.kind === 'punct' && tokens[endIdx + 1]?.value === ',' ? endIdx + 1 : endIdx;
        blankSpan(chars, t.start, tokens[trailingComma]!.end);
        i = trailingComma;
      }
    }
  }
}

// ---------------------------------------------------------------------------
// Relative VFS Module Resolution & Bundling
// ---------------------------------------------------------------------------

const ALLOWED_IMPORT_ROOTS = ['/tmp/', '/scripts/'] as const;

function normalizeVfsModulePath(fromPath: string, specifier: string): string | null {
  const trimmed = specifier.trim();
  if (!trimmed || trimmed.includes('\0') || trimmed.includes('\\')) return null;

  let rawPath: string;
  if (trimmed.startsWith('/')) {
    rawPath = trimmed;
  } else if (trimmed.startsWith('./') || trimmed.startsWith('../')) {
    const lastSlash = fromPath.lastIndexOf('/');
    const baseDir = lastSlash >= 0 ? fromPath.slice(0, lastSlash) : '';
    rawPath = `${baseDir}/${trimmed}`;
  } else {
    return null;
  }

  const parts = rawPath.split('/');
  const resolved: string[] = [];
  for (const part of parts) {
    if (!part || part === '.') continue;
    if (part === '..') {
      if (resolved.length === 0) return null;
      resolved.pop();
    } else {
      resolved.push(part);
    }
  }
  const normalized = `/${resolved.join('/')}`;
  if (!ALLOWED_IMPORT_ROOTS.some(prefix => normalized.startsWith(prefix))) {
    return null;
  }
  return normalized;
}

interface ParsedImport {
  readonly start: number;
  readonly end: number;
  readonly line: number;
  readonly col: number;
  readonly specifier: string;
  readonly defaultBinding?: string;
  readonly namespaceBinding?: string;
  readonly namedBindings: readonly { readonly imported: string; readonly local: string }[];
  readonly isTypeOnly: boolean;
}

function parseStaticImports(source: string): ParsedImport[] {
  const rawTokens = tokenize(source);
  const tokens = rawTokens.filter(t => t.kind !== 'comment');
  const out: ParsedImport[] = [];

  for (let i = 0; i < tokens.length - 1; i++) {
    const t = tokens[i]!;
    if (t.kind !== 'ident' || t.value !== 'import' || !isStatementStart(tokens, i)) continue;
    const next = tokens[i + 1];
    if (!next) continue;
    // Skip dynamic `import(...)` or `import.meta`
    if (next.kind === 'punct' && (next.value === '(' || next.value === '.')) continue;

    let cur = i + 1;
    let isTypeOnly = false;
    if (tokens[cur]?.kind === 'ident' && tokens[cur]?.value === 'type') {
      isTypeOnly = true;
      cur++;
    }

    let defaultBinding: string | undefined;
    let namespaceBinding: string | undefined;
    const namedBindings: { imported: string; local: string }[] = [];

    // Side-effect import: `import './foo.ts';`
    if (tokens[cur]?.kind === 'string') {
      const spec = unquoteString(tokens[cur]!.value);
      const endTok = tokens[cur + 1]?.kind === 'punct' && tokens[cur + 1]?.value === ';' ? tokens[cur + 1]! : tokens[cur]!;
      out.push({
        start: t.start,
        end: endTok.end,
        line: t.line,
        col: t.col,
        specifier: spec,
        namedBindings,
        isTypeOnly,
      });
      i = endTok === tokens[cur + 1] ? cur + 1 : cur;
      continue;
    }

    // Default binding
    if (tokens[cur]?.kind === 'ident' && tokens[cur]?.value !== 'from') {
      defaultBinding = tokens[cur]!.value;
      cur++;
      if (tokens[cur]?.kind === 'punct' && tokens[cur]?.value === ',') cur++;
    }

    // Namespace binding `* as ns`
    if (tokens[cur]?.kind === 'punct' && tokens[cur]?.value === '*' && tokens[cur + 1]?.kind === 'ident' && tokens[cur + 1]?.value === 'as' && tokens[cur + 2]?.kind === 'ident') {
      namespaceBinding = tokens[cur + 2]!.value;
      cur += 3;
    } else if (tokens[cur]?.kind === 'punct' && tokens[cur]?.value === '{') {
      const closeBrace = findMatchingCloser(tokens, cur, '{', '}');
      if (closeBrace < 0) continue;
      let j = cur + 1;
      while (j < closeBrace) {
        let itemTypeOnly = false;
        if (tokens[j]?.kind === 'ident' && tokens[j]?.value === 'type' && tokens[j + 1]?.kind === 'ident' && tokens[j + 1]?.value !== 'as') {
          itemTypeOnly = true;
          j++;
        }
        if (tokens[j]?.kind === 'ident') {
          const imported = tokens[j]!.value;
          let local = imported;
          j++;
          if (tokens[j]?.kind === 'ident' && tokens[j]?.value === 'as' && tokens[j + 1]?.kind === 'ident') {
            local = tokens[j + 1]!.value;
            j += 2;
          }
          if (!itemTypeOnly && !isTypeOnly) {
            namedBindings.push({ imported, local });
          }
        } else {
          j++;
        }
        if (tokens[j]?.kind === 'punct' && tokens[j]?.value === ',') j++;
      }
      cur = closeBrace + 1;
    }

    if (tokens[cur]?.kind === 'ident' && tokens[cur]?.value === 'from' && tokens[cur + 1]?.kind === 'string') {
      const spec = unquoteString(tokens[cur + 1]!.value);
      const endIdx = tokens[cur + 2]?.kind === 'punct' && tokens[cur + 2]?.value === ';' ? cur + 2 : cur + 1;
      out.push({
        start: t.start,
        end: tokens[endIdx]!.end,
        line: t.line,
        col: t.col,
        specifier: spec,
        ...(defaultBinding ? { defaultBinding } : {}),
        ...(namespaceBinding ? { namespaceBinding } : {}),
        namedBindings,
        isTypeOnly,
      });
      i = endIdx;
    }
  }
  return out;
}

function unquoteString(raw: string): string {
  if ((raw.startsWith('"') && raw.endsWith('"')) || (raw.startsWith('\'') && raw.endsWith('\''))) {
    return raw.slice(1, -1);
  }
  return raw;
}

function transformModuleExports(jsCode: string, isEntry: boolean): string {
  const rawTokens = tokenize(jsCode);
  const tokens = rawTokens.filter(t => t.kind !== 'comment');
  const replacements: { start: number; end: number; text: string }[] = [];
  const exportedNames: { local: string; exported: string }[] = [];

  for (let i = 0; i < tokens.length - 1; i++) {
    const t = tokens[i]!;
    if (t.kind !== 'ident' || t.value !== 'export' || !isStatementStart(tokens, i)) continue;
    const next = tokens[i + 1];
    if (!next) continue;

    // `export default ...`
    if (next.kind === 'ident' && next.value === 'default') {
      if (isEntry) {
        replacements.push({ start: t.start, end: next.end, text: 'return ' });
      } else {
        replacements.push({ start: t.start, end: next.end, text: '__exports.default = ' });
      }
      i++;
      continue;
    }

    // `export { a, b as c };`
    if (next.kind === 'punct' && next.value === '{') {
      const closeBrace = findMatchingCloser(tokens, i + 1, '{', '}');
      if (closeBrace > i + 1) {
        const endIdx = tokens[closeBrace + 1]?.kind === 'punct' && tokens[closeBrace + 1]?.value === ';' ? closeBrace + 1 : closeBrace;
        if (!isEntry) {
          let j = i + 2;
          while (j < closeBrace) {
            if (tokens[j]?.kind === 'ident') {
              const local = tokens[j]!.value;
              let exported = local;
              j++;
              if (tokens[j]?.kind === 'ident' && tokens[j]?.value === 'as' && tokens[j + 1]?.kind === 'ident') {
                exported = tokens[j + 1]!.value;
                j += 2;
              }
              exportedNames.push({ local, exported });
            } else {
              j++;
            }
            if (tokens[j]?.kind === 'punct' && tokens[j]?.value === ',') j++;
          }
        }
        replacements.push({ start: t.start, end: tokens[endIdx]!.end, text: '' });
        i = endIdx;
        continue;
      }
    }

    // `export [async] function name` / `export class name` / `export const/let/var name`
    if (next.kind === 'ident' && ['const', 'let', 'var', 'function', 'async', 'class'].includes(next.value)) {
      replacements.push({ start: t.start, end: t.end, text: '' });
      if (!isEntry) {
        let nameIdx = i + 2;
        if (next.value === 'async' && tokens[nameIdx]?.kind === 'ident' && tokens[nameIdx]?.value === 'function') {
          nameIdx++;
        }
        if (tokens[nameIdx]?.kind === 'punct' && tokens[nameIdx]?.value === '*') {
          nameIdx++;
        }
        if (tokens[nameIdx]?.kind === 'ident') {
          const name = tokens[nameIdx]!.value;
          exportedNames.push({ local: name, exported: name });
        }
      }
    }
  }

  let out = jsCode;
  for (let k = replacements.length - 1; k >= 0; k--) {
    const r = replacements[k]!;
    out = `${out.slice(0, r.start)}${r.text}${out.slice(r.end)}`;
  }

  if (!isEntry && exportedNames.length > 0) {
    const assigns = exportedNames.map(e => `__exports[${JSON.stringify(e.exported)}] = ${e.local};`).join(' ');
    out = `${out}\n${assigns}`;
  }
  return out;
}

async function resolveModuleFile(
  normalizedBase: string,
  readVfsFile: (path: string) => Promise<string | undefined>
): Promise<{ readonly path: string; readonly source: string } | null> {
  const candidates = [normalizedBase];
  if (!/\.(?:[cm]?ts|[cm]?js)$/u.test(normalizedBase)) {
    candidates.push(`${normalizedBase}.ts`, `${normalizedBase}.js`);
  } else if (normalizedBase.endsWith('.js')) {
    candidates.push(`${normalizedBase.slice(0, -3)}.ts`);
  }
  for (const candidate of candidates) {
    const content = await readVfsFile(candidate);
    if (content !== undefined) {
      return { path: candidate, source: content };
    }
  }
  return null;
}

/**
 * Built-in zero-dependency, Workers-safe TypeScript compiler for VFS Code Mode:
 * resolves relative `/tmp/` & `/scripts/` ES module imports and strips TypeScript
 * syntax while preserving exact line numbers.
 */
export function createPortableTsCompiler(): VfsTsCompiler {
  return {
    name: 'portable-ts-stripper',
    supportsTypeCheck: false,
    async compile(request: VfsTsCompileRequest): Promise<VfsTsCompileResult> {
      const diagnostics: VfsTypeCheckDiagnostic[] = [];
      const moduleIds = new Map<string, string>();
      const modulePreamble: string[] = [];
      const dependencies: string[] = [];
      const visiting = new Set<string>();
      let nextModId = 1;

      const compileModule = async (modPath: string, modSource: string, isEntry: boolean): Promise<string> => {
        const imports = parseStaticImports(modSource);
        const rewrites: { start: number; end: number; text: string }[] = [];

        for (const imp of imports) {
          if (imp.isTypeOnly) {
            rewrites.push({ start: imp.start, end: imp.end, text: '' });
            continue;
          }
          const resolvedBase = normalizeVfsModulePath(modPath, imp.specifier);
          if (!resolvedBase) {
            diagnostics.push({
              file: modPath,
              line: imp.line,
              column: imp.col,
              severity: 'error',
              message: `Unsupported import "${imp.specifier}": VFS TypeScript scripts may only import relative or /tmp/ and /scripts/ modules (no bare npm/node specifiers).`,
            });
            continue;
          }
          const found = await resolveModuleFile(resolvedBase, request.readVfsFile);
          if (!found) {
            diagnostics.push({
              file: modPath,
              line: imp.line,
              column: imp.col,
              severity: 'error',
              message: `Cannot find module "${imp.specifier}" (resolved to ${resolvedBase}).`,
            });
            continue;
          }
          if (visiting.has(found.path)) {
            diagnostics.push({
              file: modPath,
              line: imp.line,
              column: imp.col,
              severity: 'error',
              message: `Circular import detected involving ${found.path}.`,
            });
            continue;
          }

          let modVar = moduleIds.get(found.path);
          if (!modVar) {
            modVar = `__vfs_mod_${nextModId++}`;
            moduleIds.set(found.path, modVar);
            dependencies.push(found.path);
            visiting.add(found.path);
            const depBody = await compileModule(found.path, found.source, false);
            visiting.delete(found.path);
            modulePreamble.push(
              `const ${modVar} = await (async () => {\nconst __exports = Object.create(null);\n${depBody}\nreturn __exports;\n})();`
            );
          }

          const bindings: string[] = [];
          if (imp.defaultBinding) {
            bindings.push(`const ${imp.defaultBinding} = ${modVar}.default;`);
          }
          if (imp.namespaceBinding) {
            bindings.push(`const ${imp.namespaceBinding} = ${modVar};`);
          }
          if (imp.namedBindings.length > 0) {
            const parts = imp.namedBindings.map(b =>
              b.imported === b.local ? b.local : `${b.imported}: ${b.local}`
            );
            bindings.push(`const { ${parts.join(', ')} } = ${modVar};`);
          }
          rewrites.push({ start: imp.start, end: imp.end, text: bindings.join(' ') });
        }

        // Apply import rewrites while preserving newline count for entry line-number fidelity.
        let rewritten = modSource;
        for (let k = rewrites.length - 1; k >= 0; k--) {
          const r = rewrites[k]!;
          const originalNewlines = (modSource.slice(r.start, r.end).match(/\n/gu) ?? []).length;
          const pad = originalNewlines > 0 ? '\n'.repeat(originalNewlines) : '';
          rewritten = `${rewritten.slice(0, r.start)}${r.text}${pad}${rewritten.slice(r.end)}`;
        }

        const stripped = stripTypeScriptTypes(rewritten, modPath);
        for (const d of stripped.diagnostics) diagnostics.push(d);
        return transformModuleExports(stripped.code, isEntry);
      };

      visiting.add(request.entryPath);
      const entryJs = await compileModule(request.entryPath, request.source, true);
      visiting.delete(request.entryPath);

      if (diagnostics.some(d => d.severity === 'error')) {
        return { ok: false, diagnostics, dependencies };
      }

      const fullJs = modulePreamble.length > 0 ? `${modulePreamble.join('\n')}\n${entryJs}` : entryJs;
      return {
        ok: true,
        jsCode: fullJs,
        diagnostics,
        dependencies,
      };
    },
  };
}
