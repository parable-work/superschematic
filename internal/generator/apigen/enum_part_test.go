package apigen_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/checktest"
	"github.com/parable-work/superschematic/loader"
)

// TestGoRouterHoldsValuesToAPartOfAnEnum serves fixture-enum-part-api's Go
// routes and sends them checktest.PartRequests: a member that a value's in
// leaves out is a 400 with "in" at the value's name.
func TestGoRouterHoldsValuesToAPartOfAnEnum(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	schema, err := loader.LoadService(filepath.Join(fixturesDir, checktest.PartFixture))
	if err != nil {
		t.Fatal(err)
	}
	answers := checktest.SetPartRequests(t)
	apiDir := writeGoAPIModule(t, schema, checktest.PartFixture)
	if err := os.WriteFile(filepath.Join(apiDir, "enum_part_server_test.go"), []byte(enumPartServerTest), 0o644); err != nil {
		t.Fatal(err)
	}
	runGoAPIModule(t, apiDir)
	checktest.CheckPartAnswers(t, answers)
}

// enumPartServerTest runs in the generated API module.
const enumPartServerTest = `package fixtureenumpartapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	api "example.com/schemas/api/fixture-enum-part-api"
	types "example.com/schemas/types/go/fixture-enum-part-api"
)

type notices struct{}

func (notices) AddNotice(_ context.Context, input *types.NoticeInput) (*types.NoticeView, error) {
	return &types.NoticeView{Channel: input.Channel}, nil
}

func (notices) Tell(_ context.Context, channel, _ types.Channel) (*types.NoticeView, error) {
	return &types.NoticeView{Channel: channel}, nil
}

func (notices) ByChannel(_ context.Context, channel, _ types.Channel, _ *types.Channel) (*types.NoticeView, error) {
	return &types.NoticeView{Channel: channel}, nil
}

func (notices) Last(_ context.Context, channel, _ types.Channel) (*types.NoticeView, error) {
	return &types.NoticeView{Channel: channel}, nil
}

func TestAnswers(t *testing.T) {
	raw, err := os.ReadFile(os.Getenv("PART_REQUESTS"))
	if err != nil {
		t.Fatal(err)
	}
	var requests []struct {
		Name, Method, Path string
		Body               json.RawMessage
	}
	if err := json.Unmarshal(raw, &requests); err != nil {
		t.Fatal(err)
	}
	answers := []map[string]any{}
	for _, request := range requests {
		router := chi.NewRouter()
		if err := api.RegisterRoutes(router, api.Config{Logger: zap.NewNop(), Implementations: api.Implementations{Notices: notices{}}}); err != nil {
			t.Fatal(err)
		}
		recorder := httptest.NewRecorder()
		sent := httptest.NewRequest(request.Method, request.Path, bytes.NewReader(request.Body))
		sent.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(recorder, sent)
		answers = append(answers, map[string]any{"name": request.Name, "status": recorder.Code, "body": json.RawMessage(recorder.Body.Bytes())})
	}
	out, err := json.Marshal(answers)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(os.Getenv("PART_ANSWERS"), out, 0o644); err != nil {
		t.Fatal(err)
	}
}
`
