package schemaruntime

import _ "embed"

// RichTextTypeScript defines RichText documents and their checker in TypeScript.
//
//go:embed typescript/src/runtime/richtext/richtext.ts
var RichTextTypeScript string

// RichTextPython defines RichText documents and their checker in Python.
//
//go:embed python/superschematic_schema_runtime/richtext.py
var RichTextPython string
