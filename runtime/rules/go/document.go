package rules

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
)

// DocumentJSON is rules_document: a RichText field's document (#1348) read
// from its text form, {"markdown", "spec"?} to {"document"}, or written in
// it, {"document", "spec"?, "ids"?} to {"markdown"}.
func DocumentJSON(input []byte) ([]byte, error) {
	return call(opDocument, input)
}

// DocumentFromMarkdown reads a RichText field's document (#1348) from
// Markdown and the tags of its text form, with the converter Collaborative's
// readDocument and editDocument use. schema is the field's JSON Schema, which
// a generated types package's variable gives (types.PageBodyRichText.Schema());
// nil is a field of the standard blocks alone. The document is JSON, and
// assigns to a types.RichText.
//
// Every text reads as a document: what is no Markdown and no tag is the text
// it is. A field may still refuse what was read, as any write says: a text
// nested past 32 blocks or of more than 20000 nodes, a tag of a project's
// block that lacks an attribute the block must have, or one id given to two
// blocks. So the error is a schema that is no JSON, or a fault of the core.
func DocumentFromMarkdown(markdown string, schema []byte) ([]byte, error) {
	in, err := documentInput(struct {
		Markdown string          `json:"markdown"`
		Spec     json.RawMessage `json:"spec,omitempty"`
	}{markdown, schema})
	if err != nil {
		return nil, err
	}
	out, err := DocumentJSON(in)
	if err != nil {
		return nil, err
	}
	var answer struct {
		Document json.RawMessage `json:"document"`
	}
	if err := json.Unmarshal(out, &answer); err != nil {
		return nil, fmt.Errorf("rules: decode the core's document: %w", err)
	}
	return answer.Document, nil
}

// DocumentMarkdownOptions is how DocumentToMarkdown writes a document.
type DocumentMarkdownOptions struct {
	// IDs writes each block's id in a comment before it, which
	// DocumentFromMarkdown reads back.
	IDs bool
}

// DocumentToMarkdown writes a RichText field's document (#1348) as Markdown
// and the tags of its text form, which DocumentFromMarkdown reads back as the
// same document. schema is as DocumentFromMarkdown takes it. A value that is
// no document of the field is an *Error of code invalid_input that names each
// problem as the generated validators do, and so is null, or no bytes, which
// an optional field holds in place of a document.
func DocumentToMarkdown(document, schema []byte, options DocumentMarkdownOptions) (string, error) {
	if len(document) == 0 {
		document = []byte("null")
	}
	in, err := documentInput(struct {
		Document json.RawMessage `json:"document"`
		Spec     json.RawMessage `json:"spec,omitempty"`
		IDs      bool            `json:"ids,omitempty"`
	}{document, schema, options.IDs})
	if err != nil {
		return "", err
	}
	out, err := DocumentJSON(in)
	if err != nil {
		return "", err
	}
	var answer struct {
		Markdown string `json:"markdown"`
	}
	if err := json.Unmarshal(out, &answer); err != nil {
		return "", fmt.Errorf("rules: decode the core's Markdown: %w", err)
	}
	return answer.Markdown, nil
}

// documentInput encodes an input of the document operation as it is, with no
// character of HTML's escaped, which only makes a document longer. Bytes that
// are no JSON are an *Error, as the core's own reading of them is.
func documentInput(input any) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(input); err != nil {
		var refused *json.MarshalerError
		if errors.As(err, &refused) {
			err = refused.Unwrap()
		}
		return nil, &Error{Code: "invalid_json", Message: "document: " + err.Error()}
	}
	return buffer.Bytes(), nil
}
