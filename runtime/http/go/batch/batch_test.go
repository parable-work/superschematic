package batch

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/runtime/http/go/response"
)

// deadlock is the error of a transaction the database ended.
type deadlock struct{}

func (deadlock) Error() string    { return "deadlock detected" }
func (deadlock) SQLState() string { return "40P01" }

// ptServersBusy is a refusal of the behaviors' core for a deadlock
// (rules.Refusal), which does not unwrap to the driver's error.
type ptServersBusy bool

func (ptServersBusy) Error() string            { return "busy" }
func (b ptServersBusy) TransactionEnded() bool { return bool(b) }

type refused struct {
	status  int
	details any
}

func (refused) Error() string { return "refused" }

func respond(w http.ResponseWriter, r *http.Request, err error) {
	var refusal refused
	if errors.As(err, &refusal) {
		response.LoggedErrorWithDetails(w, r, refusal.status, "refused", "no", refusal.details)
		return
	}
	response.LoggedError(w, r, http.StatusInternalServerError, "An unexpected error occurred")
}

// serve runs a batch of ids whose rows answer row, and counts the
// transactions opened and the ones kept.
func serve(t *testing.T, ctx context.Context, ids []int, goOn bool, row func(id int) (string, error)) (answer map[string]any, status, opened, kept int) {
	t.Helper()
	w := httptest.NewRecorder()
	r := httptest.NewRequest("POST", "/batch", nil).WithContext(ctx)
	result, ok := Run(w, r, Batch[int]{Operation: "updateTask", IDs: ids, Continue: goOn, Respond: respond},
		func(ctx context.Context, fn func(tx struct{}) error) error {
			opened++
			if err := fn(struct{}{}); err != nil {
				return err
			}
			kept++
			return nil
		},
		func(_ context.Context, _ struct{}, id int) (string, error) { return row(id) })
	if ok {
		response.JSONEnvelope(w, http.StatusOK, result, nil)
	}
	if err := json.Unmarshal(w.Body.Bytes(), &answer); err != nil {
		t.Fatalf("%v: %s", err, w.Body.String())
	}
	return answer, w.Code, opened, kept
}

func encoded(t *testing.T, value any) string {
	t.Helper()
	out, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func TestBatchOpContinues(t *testing.T) {
	answer, status, _, kept := serve(t, context.Background(), []int{3, 1, 2}, true, func(id int) (string, error) {
		if id == 1 {
			return "", refused{409, map[string]any{"held": true}}
		}
		return "row", nil
	})
	want := `{"results":[{"id":3,"ok":true,"value":"row"},{"id":1,"ok":false,"problem":{"code":"no","detail":"refused","details":{"held":true},"status":409,"title":"Conflict"}},{"id":2,"ok":true,"value":"row"}]}`
	if got := encoded(t, answer["data"]); status != 200 || kept != 1 || got != want {
		t.Errorf("%d, %d kept: %s\nwant %s", status, kept, got, want)
	}
}

func TestBatchOpAbortsAtTheRowRefused(t *testing.T) {
	for name, c := range map[string]struct {
		details any
		want    string
	}{
		"an object": {map[string]any{"held": true}, `{"batch":{"id":1,"index":1},"held":true}`},
		"a list":    {[]int{7}, `{"batch":{"id":1,"index":1},"details":[7]}`},
	} {
		ran := 0
		answer, status, _, kept := serve(t, context.Background(), []int{3, 1, 2}, false, func(id int) (string, error) {
			ran++
			if id == 1 {
				return "", refused{409, c.details}
			}
			return "row", nil
		})
		if got := encoded(t, answer["details"]); status != 409 || kept != 0 || ran != 2 || answer["code"] != "no" || got != c.want {
			t.Errorf("%s: %d, %d kept, %d ran, %v: %s, want %s", name, status, kept, ran, answer["code"], got, c.want)
		}
	}
}

// What a server could not do is no answer about a row: it ends a batch that
// continues too, and names none.
func TestBatchOpFailsWhole(t *testing.T) {
	answer, status, _, kept := serve(t, context.Background(), []int{1, 2}, true, func(id int) (string, error) { return "", errors.New("the disk is full") })
	if status != 500 || kept != 0 || answer["details"] != nil || strings.Contains(encoded(t, answer), "disk") {
		t.Errorf("%d, %d kept: %v", status, kept, answer)
	}
}

func TestBatchOpRunsAgainAfterADeadlock(t *testing.T) {
	ran := 0
	_, status, opened, kept := serve(t, context.Background(), []int{1, 2}, true, func(id int) (string, error) {
		if ran++; ran == 2 {
			return "", deadlock{}
		}
		return "row", nil
	})
	if status != 200 || opened != 2 || kept != 1 || ran != 4 {
		t.Errorf("%d, %d opened, %d kept, %d ran", status, opened, kept, ran)
	}
	answer, status, opened, kept := serve(t, context.Background(), []int{1}, true, func(int) (string, error) { return "", deadlock{} })
	if status != 503 || answer["code"] != "busy" || opened != attempts || kept != 0 {
		t.Errorf("%d %v, %d opened, %d kept", status, answer, opened, kept)
	}
	// The TypeScript and Rust runtimes' tests hold the same words.
	if want := "updateTask: other writes held the batch's rows each of the 5 times it ran, and nothing was written; it may be tried again"; answer["detail"] != want {
		t.Errorf("%v, want %s", answer["detail"], want)
	}
	// Out of time while it waits to run again, it has not run five times.
	ctx, end := context.WithCancel(context.Background())
	answer, status, opened, _ = serve(t, ctx, []int{1}, true, func(int) (string, error) {
		end()
		return "", deadlock{}
	})
	if status != 500 || opened != 1 || answer["code"] == "busy" {
		t.Errorf("%d %v, %d opened", status, answer, opened)
	}
}

// A behavior's command a deadlock ended runs its batch again, and one that
// is busy for another reason does not (#1360).
func TestPtServersBatchRunsAgainAfterABusyCommand(t *testing.T) {
	for ended, want := range map[bool]int{true: 2, false: 1} {
		ran := 0
		_, _, opened, _ := serve(t, context.Background(), []int{1}, true, func(int) (string, error) {
			if ran++; ran == 1 {
				return "", ptServersBusy(ended)
			}
			return "row", nil
		})
		if opened != want {
			t.Errorf("ended %t: %d opened, want %d", ended, opened, want)
		}
	}
}

// Only the database's end of the transaction runs a batch again.
func TestBatchOpAnswersAHandlersOwn503(t *testing.T) {
	answer, status, opened, _ := serve(t, context.Background(), []int{1}, true, func(int) (string, error) { return "", refused{503, nil} })
	if status != 503 || opened != 1 || answer["code"] != "no" {
		t.Errorf("%d %v, %d opened", status, answer, opened)
	}
}

func TestBatchOpStopsWhenTheCallerIsGone(t *testing.T) {
	ctx, leave := context.WithCancel(context.Background())
	ran := 0
	_, status, _, kept := serve(t, ctx, []int{1, 2, 3}, true, func(int) (string, error) {
		ran++
		leave()
		return "row", nil
	})
	if status != 500 || ran != 1 || kept != 0 {
		t.Errorf("%d, %d ran, %d kept", status, ran, kept)
	}
}

func TestBatchOpRefusesARowTwice(t *testing.T) {
	answer, status, opened, _ := serve(t, context.Background(), []int{4, 5, 4, 5}, true, func(int) (string, error) { return "row", nil })
	want := `{"ids[2]":[{"message":"names the row ids[0] names","validator":"unique"}],"ids[3]":[{"message":"names the row ids[1] names","validator":"unique"}]}`
	if got := encoded(t, answer["errors"]); status != 400 || opened != 0 || got != want {
		t.Errorf("%d, %d opened: %s", status, opened, got)
	}
}

func TestBatchOpInput(t *testing.T) {
	if input, refusal := Input(json.RawMessage(`{"ids":[1],"input":{"title":null}}`)); refusal != nil || string(input) != `{"title":null}` {
		t.Errorf("%s, %v", input, refusal)
	}
	for _, body := range []string{`{"ids":[1]}`, `{"ids":[1],"input":null}`} {
		if _, refusal := Input(json.RawMessage(body)); refusal == nil {
			t.Errorf("%s is not refused", body)
		}
	}
}
