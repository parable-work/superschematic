package tsuigen

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/testpaths"
)

// TestRichTypeRecordsShowText writes fixture-rich-type-api's SDK and models
// as a build does, runs tsc --noEmit on them, and shows a record's documents
// (#1348) in bun: each as its plain text.
func TestRichTypeRecordsShowText(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the TypeScript check in -short mode")
	}
	bunPath, err := exec.LookPath("bun")
	if err != nil {
		testpaths.RequireOrSkipTS(t, fmt.Sprintf("bun not available: %v", err))
	}
	f := fixture{service: "fixture-rich-type-api", database: "fixture-rich-type-db"}.load(t)
	uiDir, run := f.workspace(t, bunPath, false)
	run(uiDir, "x", "tsc", "--noEmit", "--pretty", "false", "-p", ".")
	if err := os.WriteFile(filepath.Join(uiDir, "rich-type.test.ts"), []byte(richTypeRecordTest), 0o644); err != nil {
		t.Fatal(err)
	}
	run(uiDir, "test", "./rich-type.test.ts")
}

const richTypeRecordTest = `import { expect, test } from 'bun:test';
import { MemoViewRecord } from './models';
import { recordField, showValue } from './runtime';

test('a document shows as its plain text', () => {
  const field = recordField(MemoViewRecord, 'body');
  expect(field?.shape).toEqual({ kind: 'richText' });
  const body = {
    type: 'doc',
    content: [
      { type: 'heading', content: [{ type: 'text', text: 'One' }, { type: 'hardBreak' }, { type: 'text', text: 'two' }] },
      { type: 'InvoiceCard', attrs: { invoice: 'i1' } },
      { type: 'Panel', attrs: { tone: 'info' }, content: [{ type: 'paragraph' }, { type: 'image', attrs: { src: '/a', alt: 'A cat' } }] },
      {
        type: 'table',
        content: [
          { type: 'tableColumn' },
          { type: 'tableColumn' },
          { type: 'tableRow', content: [{ type: 'tableCell', content: [{ type: 'text', text: 'Green ' }, { type: 'text', text: 'tea' }] }, { type: 'tableCell' }] },
        ],
      },
    ],
  };
  expect(showValue(field!.shape, body)).toBe('One\ntwo\nA cat\nGreen tea');
  expect(showValue(field!.shape, null)).toBe('');
});
`
