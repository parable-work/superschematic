package paging

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/runtime/http/go/response"
)

func batchOpRespond(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, errBatchOpRefused) {
		response.LoggedError(w, r, http.StatusForbidden, "no", "forbidden")
		return
	}
	response.LoggedError(w, r, http.StatusInternalServerError, "An unexpected error occurred")
}

var errBatchOpRefused = errors.New("refused")

// batchOpPages serves a list of n rows, failing with err at the page that
// begins at the row at.
func batchOpPages(n, at int, err error) func(context.Context, Request) (Page[int], error) {
	return func(_ context.Context, page Request) (Page[int], error) {
		from, _ := strconv.Atoi(page.Cursor)
		if err != nil && from == at {
			return Page[int]{}, err
		}
		out := Page[int]{}
		for row := from; row < n && len(out.Items) < page.Limit; row++ {
			out.Items = append(out.Items, row)
		}
		if next := strconv.Itoa(from + len(out.Items)); from+len(out.Items) < n {
			out.Next = &next
		}
		return out, nil
	}
}

func batchOpExport(options ExportOptions, read func(context.Context, Request) (Page[int], error)) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	Export(w, httptest.NewRequest("GET", "/export", nil), options, read, batchOpRespond)
	return w
}

func TestExport(t *testing.T) {
	options := ExportOptions{Spec: Spec{DefaultLimit: 1, MaxLimit: 2}}
	for name, c := range map[string]struct {
		read func(context.Context, Request) (Page[int], error)
		want string
	}{
		"every row":       {batchOpPages(5, 0, nil), "0\n1\n2\n3\n4\n" + `{"$end":{"rows":5}}`},
		"no row":          {batchOpPages(0, 0, nil), `{"$end":{"rows":0}}`},
		"a page refused":  {batchOpPages(5, 2, errBatchOpRefused), "0\n1\n" + `{"$error":{"type":"about:blank","title":"Forbidden","status":403,"detail":"no","code":"forbidden"}}`},
		"a page that ran": {batchOpPages(5, 4, errors.New("secret")), "0\n1\n2\n3\n" + `{"$error":{"type":"about:blank","title":"Internal Server Error","status":500,"detail":"An unexpected error occurred"}}`},
	} {
		w := batchOpExport(options, c.read)
		if w.Code != 200 || w.Header().Get("Content-Type") != ExportContentType || w.Body.String() != c.want+"\n" {
			t.Errorf("%s: %d %v\n%s", name, w.Code, w.Header(), w.Body.String())
		}
	}
	if w := batchOpExport(options, batchOpPages(5, 0, errBatchOpRefused)); w.Code != 403 || !strings.Contains(w.Header().Get("Content-Type"), "problem+json") {
		t.Errorf("a refusal of the first page: %d %v", w.Code, w.Header())
	}
}

type batchOpCaller struct{}

func TestExportChecksItsCallerBeforeEachPageAfterTheFirst(t *testing.T) {
	checks, read := 0, batchOpPages(6, 0, nil)
	var callers []any
	options := ExportOptions{Spec: Spec{DefaultLimit: 1, MaxLimit: 2}, Recheck: func(r *http.Request) (*http.Request, []byte) {
		if checks++; r.Context().Value(batchOpCaller{}) != nil {
			t.Error("a check is of the request the check before it made")
		}
		if checks == 2 {
			return nil, []byte(`{"status":403}` + "\n")
		}
		return r.WithContext(context.WithValue(r.Context(), batchOpCaller{}, checks)), nil
	}}
	w := batchOpExport(options, func(ctx context.Context, page Request) (Page[int], error) {
		callers = append(callers, ctx.Value(batchOpCaller{}))
		return read(ctx, page)
	})
	if want := "0\n1\n2\n3\n" + `{"$error":{"status":403}}` + "\n"; w.Body.String() != want {
		t.Errorf("%s\nwant %s", w.Body.String(), want)
	}
	if len(callers) != 2 || callers[0] != nil || callers[1] != 1 {
		t.Errorf("the pages' callers are %v", callers)
	}
}

func TestExportHoldsTheFirstPageToItsTimeout(t *testing.T) {
	first := true
	options := ExportOptions{Spec: Spec{DefaultLimit: 1, MaxLimit: 1}, Timeout: 20 * time.Millisecond}
	read := batchOpPages(2, 0, nil)
	w := batchOpExport(options, func(ctx context.Context, page Request) (Page[int], error) {
		if !first {
			// A later page takes as long as it takes.
			if _, bounded := ctx.Deadline(); bounded {
				t.Error("a page after the first has a deadline")
			}
		}
		first = false
		return read(ctx, page)
	})
	if w.Code != 200 {
		t.Errorf("%d %s", w.Code, w.Body.String())
	}
	w = batchOpExport(options, func(ctx context.Context, _ Request) (Page[int], error) {
		<-ctx.Done()
		return Page[int]{}, errors.New("canceling statement due to user request")
	})
	if w.Code != 504 || !strings.Contains(w.Body.String(), "gateway_timeout") {
		t.Errorf("%d %s", w.Code, w.Body.String())
	}
}

// batchOpGone is a client that leaves after the first write.
type batchOpGone struct {
	*httptest.ResponseRecorder
	writes int
}

func (g *batchOpGone) Write(p []byte) (int, error) {
	if g.writes++; g.writes > 1 {
		return 0, errors.New("broken pipe")
	}
	return g.ResponseRecorder.Write(p)
}

func TestExportStopsWhenTheClientIsGone(t *testing.T) {
	read, pages := batchOpPages(100, 0, nil), 0
	Export(&batchOpGone{ResponseRecorder: httptest.NewRecorder()}, httptest.NewRequest("GET", "/export", nil), ExportOptions{Spec: Spec{DefaultLimit: 1, MaxLimit: 2}},
		func(ctx context.Context, page Request) (Page[int], error) {
			pages++
			return read(ctx, page)
		}, batchOpRespond)
	if pages != 2 {
		t.Errorf("%d pages were read for a client that took one", pages)
	}
}
