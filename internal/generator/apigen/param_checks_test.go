package apigen_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/loader"
	ir "github.com/parable-work/superschematic/ir"
)

// TestRouterChecksFloatAndEnumParams generates the Go API module of
// loadParamChecksAPI and serves its routes over httptest with
// paramChecksServerTest: a float path parameter, @query parameter or
// argument of a GET operation that is NaN, an infinity or past the float64
// range is a 400 with a "finite" field error at its name, and an enum path
// or @query parameter the enum lacks is a 400 with an "enum" field error,
// before the implementation runs; a finite value and a declared member
// reach the implementation.
func TestRouterChecksFloatAndEnumParams(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	apiDir := writeGoAPIModule(t, loadParamChecksAPI(t), "fixture-nested-arrays-api")
	if err := os.WriteFile(filepath.Join(apiDir, "param_checks_server_test.go"), []byte(paramChecksServerTest), 0o644); err != nil {
		t.Fatal(err)
	}
	runGoAPIModule(t, apiDir)
}

// loadParamChecksAPI is fixture-nested-arrays-api with two GET operations
// whose parameters the router parses itself: grid.shadeCells, whose path
// takes a Shade enum and a float level and whose @query parameters are a
// required and an optional float and an optional Shade, and grid.weigh,
// whose arguments, a required and an optional float and an optional
// Shade, travel in the query string.
func loadParamChecksAPI(t *testing.T) *ir.Schema {
	t.Helper()
	const service = "fixture-nested-arrays-api"
	schema, err := loader.LoadService(filepath.Join(fixturesDir, service))
	if err != nil {
		t.Fatalf("load %s: %v", service, err)
	}
	id := &ir.ArgumentDef{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true}
	number := ir.TypeRef{Name: "number"}
	for _, set := range schema.OperationSets {
		if set.Name != "GridQueries" {
			continue
		}
		set.Operations = append(set.Operations,
			&ir.FieldDef{
				Name:     "shadeCells",
				Comment:  "The cells of one shade, at a zoom level, scaled.",
				TypeRef:  ir.TypeRef{Name: "string"},
				Required: true,
				Arguments: []*ir.ArgumentDef{
					id,
					{Name: "shade", TypeRef: ir.TypeRef{Name: "Shade"}, Required: true},
					{Name: "level", TypeRef: number, Required: true},
					{Name: "scale", TypeRef: number, Required: true, IsQuery: true},
					{Name: "ratio", TypeRef: number, IsQuery: true},
					{Name: "tone", TypeRef: ir.TypeRef{Name: "Shade"}, IsQuery: true},
				},
				HTTPMethod: "GET",
				RestPath:   "grids/{id}/shades/{shade}/{level}",
			},
			&ir.FieldDef{
				Name:     "weigh",
				Comment:  "A grid's weight under a factor.",
				TypeRef:  ir.TypeRef{Name: "string"},
				Required: true,
				Arguments: []*ir.ArgumentDef{
					id,
					{Name: "factor", TypeRef: number, Required: true},
					{Name: "bias", TypeRef: number},
					{Name: "tint", TypeRef: ir.TypeRef{Name: "Shade"}},
				},
				HTTPMethod: "GET",
				RestPath:   "grids/{id}/weigh",
			},
		)
		return schema
	}
	t.Fatalf("%s has no GridQueries operation set", service)
	return nil
}

// paramChecksServerTest runs in the generated API module. Its
// implementation records each call that reaches it.
const paramChecksServerTest = `package fixturenestedarraysapi_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	api "example.com/schemas/api/fixture-nested-arrays-api"
	types "example.com/schemas/types/go/fixture-nested-arrays-api"
)

const gridPath = "/api/grids/0b9a4e1c-6f2d-4c1a-9b7e-2d5f8a3c1e40"

var errUnused = errors.New("not used by this test")

// grids records the arguments of the last call that reached it.
type grids struct {
	calls int
	shade types.Shade
	level float64
	scale float64
	ratio *float64
	tone  *types.Shade
	bias  float64
	tint  types.Shade
}

func (g *grids) SaveGrid(context.Context, *types.SaveGridInput) (*types.GridView, error) {
	return nil, errUnused
}

func (g *grids) GetGrid(context.Context, types.IdentityUUID) (*types.GridView, error) {
	return nil, errUnused
}

func (g *grids) GridLabels(_ context.Context, _ types.IdentityUUID, _ *float64) ([][]string, error) {
	g.calls++
	return [][]string{}, nil
}

func (g *grids) ReplaceLabels(context.Context, types.IdentityUUID, [][]string) (*types.GridView, error) {
	return nil, errUnused
}

func (g *grids) ShadeCells(_ context.Context, _ types.IdentityUUID, shade types.Shade, level, scale float64, ratio *float64, tone *types.Shade) (*string, error) {
	g.calls++
	g.shade, g.level, g.scale, g.ratio, g.tone = shade, level, scale, ratio, tone
	out := "ok"
	return &out, nil
}

func (g *grids) Weigh(_ context.Context, _ types.IdentityUUID, factor, bias float64, tint types.Shade) (*string, error) {
	g.calls++
	g.scale, g.bias, g.tint = factor, bias, tint
	out := "ok"
	return &out, nil
}

func serve(t *testing.T) (*httptest.Server, *grids) {
	t.Helper()
	impl := &grids{}
	router := chi.NewRouter()
	if err := api.RegisterRoutes(router, api.Config{
		Logger:          zap.NewNop(),
		Implementations: api.Implementations{Grid: impl},
	}); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	return server, impl
}

func get(t *testing.T, server *httptest.Server, path string) (int, map[string]any) {
	t.Helper()
	resp, err := http.Get(server.URL + path)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("GET %s: response is not a JSON object: %s", path, raw)
	}
	return resp.StatusCode, decoded
}

// fieldError returns the validator and message of the one error at name in
// a 400 validation response.
func fieldError(t *testing.T, path string, status int, body map[string]any, name string) (string, string) {
	t.Helper()
	if status != http.StatusBadRequest {
		t.Fatalf("GET %s: status = %d, want 400; body %v", path, status, body)
	}
	errs, _ := body["errors"].(map[string]any)
	list, _ := errs[name].([]any)
	if len(errs) != 1 || len(list) != 1 {
		t.Fatalf("GET %s: errors = %v, want one at %s", path, body["errors"], name)
	}
	entry, _ := list[0].(map[string]any)
	validator, _ := entry["validator"].(string)
	message, _ := entry["message"].(string)
	return validator, message
}

func TestFloatParamsMustBeFinite(t *testing.T) {
	server, impl := serve(t)
	for _, tc := range []struct{ path, name string }{
		{gridPath + "/shades/light/NaN?scale=1", "level"},
		{gridPath + "/shades/light/Inf?scale=1", "level"},
		{gridPath + "/shades/light/-Infinity?scale=1", "level"},
		{gridPath + "/shades/light/1e400?scale=1", "level"},
		{gridPath + "/shades/light/2?scale=NaN", "scale"},
		{gridPath + "/shades/light/2?scale=-inf", "scale"},
		{gridPath + "/shades/light/2?scale=1&ratio=NaN", "ratio"},
		{gridPath + "/shades/light/2?scale=1&ratio=1e400", "ratio"},
		{gridPath + "/weigh?factor=NaN", "factor"},
		{gridPath + "/weigh?factor=%2BInf", "factor"},
		{gridPath + "/weigh?factor=1&bias=nan", "bias"},
		{gridPath + "/labels?limit=Infinity", "limit"},
	} {
		status, body := get(t, server, tc.path)
		validator, message := fieldError(t, tc.path, status, body, tc.name)
		if validator != "finite" || message != "must be a finite number" {
			t.Errorf("GET %s: %s error = %q %q, want finite and must be a finite number", tc.path, tc.name, validator, message)
		}
	}
	if impl.calls != 0 {
		t.Fatalf("a value that is not finite reached the implementation %d times", impl.calls)
	}

	path := gridPath + "/shades/light/2.5?scale=-1.5&ratio=0.25"
	if status, body := get(t, server, path); status != http.StatusOK {
		t.Fatalf("GET %s: status = %d, body %v", path, status, body)
	}
	if impl.calls != 1 || impl.level != 2.5 || impl.scale != -1.5 || impl.ratio == nil || *impl.ratio != 0.25 {
		t.Fatalf("GET %s reached the implementation as %+v", path, impl)
	}
	path = gridPath + "/weigh?factor=3&bias=1e-3"
	if status, body := get(t, server, path); status != http.StatusOK {
		t.Fatalf("GET %s: status = %d, body %v", path, status, body)
	}
	if impl.calls != 2 || impl.scale != 3 || impl.bias != 1e-3 {
		t.Fatalf("GET %s reached the implementation as %+v", path, impl)
	}
	path = gridPath + "/labels?limit=4"
	if status, body := get(t, server, path); status != http.StatusOK || impl.calls != 3 {
		t.Fatalf("GET %s: status = %d, body %v", path, status, body)
	}
}

func TestEnumParamsMustBeDeclared(t *testing.T) {
	server, impl := serve(t)
	for _, tc := range []struct{ path, name string }{
		{gridPath + "/shades/purple/2?scale=1", "shade"},
		{gridPath + "/shades/LIGHT/2?scale=1", "shade"},
		{gridPath + "/shades/light/2?scale=1&tone=purple", "tone"},
		{gridPath + "/weigh?factor=1&tint=purple", "tint"},
	} {
		status, body := get(t, server, tc.path)
		validator, message := fieldError(t, tc.path, status, body, tc.name)
		if validator != "enum" || message != "invalid enum value" {
			t.Errorf("GET %s: %s error = %q %q, want enum and invalid enum value", tc.path, tc.name, validator, message)
		}
	}
	if impl.calls != 0 {
		t.Fatalf("an undeclared enum value reached the implementation %d times", impl.calls)
	}

	path := gridPath + "/shades/dark/2?scale=1&tone=light"
	if status, body := get(t, server, path); status != http.StatusOK {
		t.Fatalf("GET %s: status = %d, body %v", path, status, body)
	}
	if impl.calls != 1 || impl.shade != types.Shade_Dark || impl.tone == nil || *impl.tone != types.Shade_Light {
		t.Fatalf("GET %s reached the implementation as %+v", path, impl)
	}
	path = gridPath + "/weigh?factor=1&tint=dark"
	if status, body := get(t, server, path); status != http.StatusOK || impl.calls != 2 || impl.tint != types.Shade_Dark {
		t.Fatalf("GET %s: status = %d, body %v, implementation %+v", path, status, body, impl)
	}
}
`
