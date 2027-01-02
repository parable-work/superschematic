package resolvers

import (
	"bytes"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/tasks"
)

// schemaReads adds file-relative Rust includes of schema outputs. A service
// can write a config module or SQL projection that belongs to no Cargo
// package. Only source paths in the compiled closure participate. Sibling
// manifests alone never bring in the sibling's includes.
func (c *cargoResolution) schemaReads() error {
	if c.roots == nil {
		c.roots = []string{}
		for _, entry := range c.tree.Entries() {
			if path.Base(entry.Path) == "superschematic.toml" && (entry.Mode == "100644" || entry.Mode == "100755") {
				c.roots = append(c.roots, path.Join(path.Dir(entry.Path), "dist")+"/")
			}
		}
	}
	if len(c.roots) == 0 {
		return nil
	}
	// Multiple sources can read the same file. Choose the first source
	// deterministically for the diagnostic. Read through the bounded tree
	// reader, never the checkout or a path supplied by an include.
	for _, from := range slices.Sorted(maps.Keys(c.paths)) {
		if !strings.HasSuffix(from, ".rs") {
			continue
		}
		entry, ok := c.tree.Entry(from)
		if !ok || entry.Mode != "100644" && entry.Mode != "100755" {
			continue
		}
		reads, cached := c.includes[from]
		if !cached {
			data, err := c.readSource(from)
			if err != nil {
				return err
			}
			reads = rustIncludes(data)
			c.includes[from] = reads
		}
		for _, read := range reads {
			p, err := joinDir(path.Dir(from), read.rel, from)
			if err != nil || strings.ContainsAny(p, "\x00\r\n") || tasks.HasWildcard(p) {
				continue
			}
			for _, root := range c.roots {
				if strings.HasPrefix(p, root) {
					if !c.add(p) {
						c.recordGenerated(registry.TaskGeneratedPath{Path: p, From: from, Access: read.access})
					}
					break
				}
			}
		}
	}
	return nil
}

type rustInclude struct {
	rel    string
	access registry.TaskGeneratedAccess
}

// rustIncludes recognizes direct, unescaped literals. It does not expand
// macros, evaluate cfg predicates or interpret runtime file access.
func rustIncludes(source []byte) []rustInclude {
	if !bytes.Contains(source, []byte("dist/")) {
		return nil
	}
	src := string(source)
	var prev [4]string
	var out []rustInclude
	for len(src) > 0 {
		tok, lit, rest := rustToken(src)
		src = rest
		if lit {
			attr := prev == [4]string{"#", "[", "path", "="}
			data := prev[1] == "include_str" || prev[1] == "include_bytes"
			include := (prev[1] == "include" || data) &&
				prev[2] == "!" && (prev[3] == "(" || prev[3] == "[" || prev[3] == "{")
			if (attr || include) && strings.Contains(tok, "dist/") {
				read := rustInclude{rel: tok}
				if data {
					read.access = registry.TaskLiteralFile
				}
				out = append(out, read)
			}
			tok = "" // A string containing a keyword is never that keyword.
		}
		prev = [4]string{prev[1], prev[2], prev[3], tok}
	}
	return out
}

// rustToken scans just enough Rust to skip comments, character literals
// and quoted test fixtures. Every step consumes input. No recursion is
// needed even for nested comments.
func rustToken(s string) (token string, literal bool, rest string) {
skip:
	for {
		s = strings.TrimLeft(s, " \t\r\n")
		switch {
		case strings.HasPrefix(s, "//"):
			_, s, _ = strings.Cut(s, "\n")
		case strings.HasPrefix(s, "/*"):
			s = s[2:]
			for depth := 1; depth > 0 && len(s) > 0; {
				switch {
				case strings.HasPrefix(s, "/*"):
					depth++
					s = s[2:]
				case strings.HasPrefix(s, "*/"):
					depth--
					s = s[2:]
				default:
					s = s[1:]
				}
			}
		default:
			break skip
		}
	}
	if s == "" {
		return "", false, ""
	}
	if s[0] == '\'' && len(s) >= 4 && s[1] == '\\' && s[3] == '\'' {
		return "", false, s[4:]
	}
	if s[0] == '\'' && len(s) >= 3 && s[2] == '\'' {
		return "", false, s[3:]
	}
	if s[0] == '"' {
		for i := 1; i < len(s); i++ {
			switch s[i] {
			case '\\':
				i++
			case '"':
				return s[1:i], true, s[i+1:]
			}
		}
		return "", false, ""
	}
	raw := s
	if raw[0] == 'b' || raw[0] == 'c' {
		raw = raw[1:]
	}
	if strings.HasPrefix(raw, "r") {
		i := 1
		// A Rust raw string has at most 255 hashes in its delimiter.
		for i < len(raw) && i <= 255 && raw[i] == '#' {
			i++
		}
		if i < len(raw) && raw[i] == '"' {
			body, tail, ok := strings.Cut(raw[i+1:], "\""+raw[1:i])
			return body, ok, tail
		}
	}
	end := 0
	for end < len(s) {
		b := s[end]
		word := b == '_' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b >= 128
		if !word {
			break
		}
		end++
	}
	if end == 0 {
		end = 1
	}
	return s[:end], false, s[end:]
}
