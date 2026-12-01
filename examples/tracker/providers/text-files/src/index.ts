// A file processor that reads the text of plain text and Markdown files,
// so the search across tables finds an issue by what its files say. It
// makes no previews. It imports nothing; the shapes are the runtime's
// FileProcessor's, which the server's providers.ts checks it against when
// it starts.

interface FileInput {
  readonly mediaType: string;
  readonly bytes: Uint8Array;
}

const TEXT = ['text/plain', 'text/markdown'];

const textFiles = Object.freeze({
  name: 'text-files',
  implements: 'files' as const,
  create() {
    return {
      mediaTypes: TEXT,
      async extractText(file: FileInput) {
        if (!TEXT.includes(file.mediaType.split(';')[0]!.trim())) return null;
        return { text: new TextDecoder().decode(file.bytes).slice(0, 100_000) };
      },
      async preview() {
        return null;
      },
    };
  },
});

export default textFiles;
