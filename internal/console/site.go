package console

import (
	"embed"
	"io/fs"
	"net/http"
	"path"
)

// The console's pages are a site of its own the binary carries (#700): an
// HTML page, its script and its style, embedded, which read and write
// through the API alone, as any client of it would. The script builds
// every element it shows with the DOM's own calls and writes each value as
// text, so nothing a row holds runs as markup.

//go:embed site
var siteFiles embed.FS

// siteTypes are the content types of the site's files, by extension.
var siteTypes = map[string]string{
	".html": "text/html; charset=utf-8",
	".js":   "text/javascript; charset=utf-8",
	".css":  "text/css; charset=utf-8",
}

// contentSecurityPolicy lets the pages load their own script and style
// and call their own API, and nothing else: no inline script, no other
// origin, no frame.
const contentSecurityPolicy = "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

// site serves the console's pages: / is the page, and each file of the
// site its own path.
func site() http.Handler {
	files, err := fs.Sub(siteFiles, "site")
	if err != nil {
		panic(err)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := path.Clean(r.URL.Path)
		if name == "/" {
			name = "/index.html"
		}
		data, err := fs.ReadFile(files, name[1:])
		typ, known := siteTypes[path.Ext(name)]
		if err != nil || !known {
			writeError(w, http.StatusNotFound, "the console has no page %s", r.URL.Path)
			return
		}
		w.Header().Set("Content-Type", typ)
		w.Header().Set("Content-Security-Policy", contentSecurityPolicy)
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = w.Write(data)
		}
	})
}
