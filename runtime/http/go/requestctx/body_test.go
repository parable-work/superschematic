package requestctx

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestReadBodyRefusesABodyOverItsLimitRatherThanCuttingIt(t *testing.T) {
	read := func(body string, limit int64, unknownLength bool) ([]byte, error) {
		r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		if unknownLength {
			r.ContentLength = -1
		}
		return ReadBody(r, limit)
	}
	for _, unknownLength := range []bool{false, true} {
		if data, err := read("12345", 5, unknownLength); err != nil || string(data) != "12345" {
			t.Fatalf("at the limit (unknown length %v): %q, %v", unknownLength, data, err)
		}
		if data, err := read("123456", 5, unknownLength); !errors.Is(err, ErrBodyTooLarge) {
			t.Fatalf("over the limit (unknown length %v): %q, %v; want ErrBodyTooLarge", unknownLength, data, err)
		}
	}

	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("123456"))
	r.ContentLength = -1
	r.Body = http.MaxBytesReader(w, r.Body, 3)
	if _, err := ReadBody(r, 5); !errors.Is(err, ErrBodyTooLarge) {
		t.Fatalf("cut off by MaxBytesReader: %v; want ErrBodyTooLarge", err)
	}

	r = httptest.NewRequest(http.MethodGet, "/", nil)
	r.Body = nil
	if data, err := ReadBody(r, 5); err != nil || len(data) != 0 {
		t.Fatalf("no body: %q, %v", data, err)
	}
}
