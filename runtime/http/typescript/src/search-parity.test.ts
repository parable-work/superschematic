import { describe, expect, test } from 'bun:test';
import { readFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import { MAX_SEARCH_TERMS, foldText, ftsTrigramQuery, likePattern, searchMatches, searchTerms, searchTextFtsTable, unescapeLikePattern } from './index';

/*
The search parity vectors (D62), which the Go runtime writes (`go test
./search -run TestWriteParityVectors -update` in runtime/http/go) and the
Go, TypeScript and Rust runtimes each answer with their search helpers.
*/

const CORPUS = fileURLToPath(new URL('../../testdata/search_parity.json', import.meta.url));

interface ParityFile {
  readonly terms: readonly { readonly name: string; readonly text: string; readonly terms: readonly string[] }[];
  readonly patterns: readonly { readonly name: string; readonly term: string; readonly pattern: string }[];
  readonly folds: readonly { readonly name: string; readonly text: string; readonly fold: string }[];
  readonly matches: readonly { readonly name: string; readonly text: string; readonly query: string; readonly match: boolean }[];
}

const corpus = JSON.parse(readFileSync(CORPUS, 'utf8')) as ParityFile;

describe('search parity vectors', () => {
  test('every section has vectors with distinct names', () => {
    for (const section of [corpus.terms, corpus.patterns, corpus.folds, corpus.matches]) {
      expect(section.length).toBeGreaterThan(0);
      expect(new Set(section.map(vector => vector.name)).size).toBe(section.length);
    }
  });

  for (const vector of corpus.terms) {
    test(`terms: ${vector.name}`, () => {
      expect(searchTerms(vector.text)).toEqual([...vector.terms]);
    });
  }
  for (const vector of corpus.patterns) {
    test(`patterns: ${vector.name}`, () => {
      expect(likePattern(vector.term)).toBe(vector.pattern);
    });
  }
  for (const vector of corpus.folds) {
    test(`folds: ${vector.name}`, () => {
      expect(foldText(vector.text)).toBe(vector.fold);
    });
  }
  for (const vector of corpus.matches) {
    test(`matches: ${vector.name}`, () => {
      expect(searchMatches(vector.text, searchTerms(vector.query))).toBe(vector.match);
    });
  }
});

describe('search rules', () => {
  test('\\s is not the separator', () => {
    expect(searchTerms('red﻿anvil')).toEqual(['red﻿anvil']);
    expect(searchTerms('red\u0085anvil')).toEqual(['red', 'anvil']);
  });

  test('the first eight words count', () => {
    expect(searchTerms('a b c d e f g h i')).toHaveLength(MAX_SEARCH_TERMS);
  });

  test('FTS5 trigram helpers respect Unicode code-point length and reverse likePattern', () => {
    expect(searchTextFtsTable('product')).toBe('product_search_fts');
    for (const vector of corpus.patterns) {
      expect(unescapeLikePattern(vector.pattern)).toBe(vector.term);
    }
    expect(unescapeLikePattern('anvil')).toBeNull();
    expect(unescapeLikePattern('%foo\\%')).toBeNull();
    expect(unescapeLikePattern('%a%b%')).toBeNull();
    expect(unescapeLikePattern('%a_b%')).toBeNull();

    for (const short of ['', 'a', 'go', 'OR', '%x', '\u{1F528}\u{1F528}', '\u{1F44D}\u{1F3FD}', 'a\0bc']) {
      expect(ftsTrigramQuery(short)).toBeNull();
    }
    expect(ftsTrigramQuery('abc')).toBe('"abc"');
    expect(ftsTrigramQuery('AND')).toBe('"AND"');
    expect(ftsTrigramQuery('50%')).toBe('"50%"');
    expect(ftsTrigramQuery('a"b')).toBe('"a""b"');
    expect(ftsTrigramQuery('"""')).toBe('""""""""');
    expect(ftsTrigramQuery('\u{1F528}\u{1F528}\u{1F528}')).toBe('"\u{1F528}\u{1F528}\u{1F528}"');
  });
});
