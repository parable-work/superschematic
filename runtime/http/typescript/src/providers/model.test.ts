import { describe, expect, test } from 'bun:test';
import { modelContentText, stripBinaryContentBlocks, type ModelContentBlock } from './model.js';

describe('multimodal ModelContentBlock helpers', () => {
  test('stripBinaryContentBlocks replaces inline base64 payloads with document_ref placeholders', () => {
    const blocks: ModelContentBlock[] = [
      { type: 'text', text: 'Inspect attachment' },
      { type: 'document', mediaType: 'application/pdf', dataBase64: 'JVBERi0xLjUK', title: 'doc-1.pdf' },
      { type: 'image', mediaType: 'image/png', dataBase64: 'iVBORw0K' },
    ];
    const stripped = stripBinaryContentBlocks(blocks);
    expect(stripped).toEqual([
      { type: 'text', text: 'Inspect attachment' },
      { type: 'document_ref', mediaType: 'application/pdf', name: 'doc-1.pdf', bytes: 9 },
      { type: 'document_ref', mediaType: 'image/png', name: 'image', bytes: 6 },
    ]);
    expect(modelContentText(stripped)).toContain('Inspect attachment');
    expect(modelContentText(stripped)).toContain('[application/pdf: doc-1.pdf (9 bytes)]');
    expect(modelContentText(stripped)).toContain('[image/png: image (6 bytes)]');
  });
});
