package apigen_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	ir "github.com/parable-work/superschematic/ir"
)

// safeFieldAnswer answers a body SaveNoteInput's decoder refuses with the
// field the decoder names, never the value.
var safeFieldAnswer = apigen.InputDecodeAnswer{
	InputType:   "SaveNoteInput",
	Extension:   "vendor",
	ImportPath:  "example.com/schemas/api/" + rawBodyCheckAPI + "/decodeanswers",
	PackageName: "decodeanswers",
	Func:        "SafeField",
	Comment:     "Name the field, never the value.",
}

func generateDecodeAnswerAPI(t *testing.T, answers map[string]apigen.InputDecodeAnswer) (*apigen.APIOutput, error) {
	t.Helper()
	return apigen.Generate(loadRawBodyCheckAPI(t), apigen.Options{
		Provider:           sessionauth.Provider{},
		SchemaName:         rawBodyCheckAPI,
		ModulePath:         "example.com/schemas/api/" + rawBodyCheckAPI,
		TypesModule:        "example.com/schemas/types/go/" + rawBodyCheckAPI,
		Clock:              goModuleClock,
		InputDecodeAnswers: answers,
	})
}

// TestInputDecodeAnswersRenderOnlyForTheirInputType: routes.go imports the
// answer's package and saveNote's route, whose input is SaveNoteInput,
// answers a decode refusal with the answer's message under its comment;
// attachPhoto's route, whose input is another type, still sends the
// refusal every server sends; and with no answer for an input type of the
// API, routes.go is unchanged.
func TestInputDecodeAnswersRenderOnlyForTheirInputType(t *testing.T) {
	plainOutput, err := generateDecodeAnswerAPI(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	plain := writeRoutes(t, plainOutput)
	other := safeFieldAnswer
	other.InputType = "NoSuchInput"
	otherOutput, err := generateDecodeAnswerAPI(t, map[string]apigen.InputDecodeAnswer{"NoSuchInput": other})
	if err != nil {
		t.Fatal(err)
	}
	if writeRoutes(t, otherOutput) != plain {
		t.Error("an answer for an input type the API does not take changed routes.go")
	}
	output, err := generateDecodeAnswerAPI(t, map[string]apigen.InputDecodeAnswer{"SaveNoteInput": safeFieldAnswer})
	if err != nil {
		t.Fatal(err)
	}
	routes := writeRoutes(t, output)
	for _, want := range []string{
		`decodeanswers "example.com/schemas/api/raw-body-check-api/decodeanswers"`,
		"if err := json.Unmarshal(rawInput, &input); err != nil {\n\t\t\t// Name the field, never the value.\n\t\t\tRespondError(w, r, gohttp.StatusBadRequest, decodeanswers.SafeField(err))\n\t\t\treturn\n\t\t}",
	} {
		if !strings.Contains(routes, want) {
			t.Fatalf("routes.go lacks %q:\n%s", want, routes)
		}
	}
	if got := strings.Count(routes, "decodeanswers.SafeField(err)"); got != 1 {
		t.Errorf("routes.go calls the answer %d times, want once (saveNote's route alone)", got)
	}
	if !strings.Contains(routes, "RespondInputRefusal(w, r, bodyargs.DecodeRefusal(checked, &input, err))") {
		t.Error("attachPhoto's route no longer sends the refusal every server sends")
	}
	// An answer for attachPhoto's input words the refusal of its JSON body
	// or multipart data part.
	photo := safeFieldAnswer
	photo.InputType = "AttachPhotoInput"
	photoOutput, err := generateDecodeAnswerAPI(t, map[string]apigen.InputDecodeAnswer{"AttachPhotoInput": photo})
	if err != nil {
		t.Fatal(err)
	}
	photoRoutes := writeRoutes(t, photoOutput)
	if want := "if err := json.Unmarshal(checked, &input); err != nil {\n\t\t\t\t// Name the field, never the value.\n\t\t\t\tRespondError(w, r, gohttp.StatusBadRequest, decodeanswers.SafeField(err))\n\t\t\t\treturn\n\t\t\t}"; !strings.Contains(photoRoutes, want) {
		t.Fatalf("attachPhoto's route lacks %q:\n%s", want, photoRoutes)
	}
}

// TestGenerateRefusesAnInvalidInputDecodeAnswer: an answer that would not
// compile, and two packages under one name, are refused.
func TestGenerateRefusesAnInvalidInputDecodeAnswer(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*apigen.InputDecodeAnswer)
		want string
	}{
		{"an unexported function", func(a *apigen.InputDecodeAnswer) { a.Func = "safeField" }, "exported"},
		{"a package name routes.go imports", func(a *apigen.InputDecodeAnswer) { a.PackageName = "json" }, "routes.go already imports"},
		{"no import path", func(a *apigen.InputDecodeAnswer) { a.ImportPath = "" }, "import path"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			answer := safeFieldAnswer
			tc.edit(&answer)
			if _, err := generateDecodeAnswerAPI(t, map[string]apigen.InputDecodeAnswer{"SaveNoteInput": answer}); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Generate = %v, want an error containing %q", err, tc.want)
			}
		})
	}
	_, err := apigen.Generate(loadRawBodyCheckAPI(t), apigen.Options{
		Provider:           sessionauth.Provider{},
		SchemaName:         rawBodyCheckAPI,
		Clock:              goModuleClock,
		RawBodyChecks:      rawBodyChecks{"Generic.JSON": {ImportPath: "example.com/checks/decodeanswers", PackageName: "decodeanswers", Func: "DuplicateKeyErrors"}},
		InputDecodeAnswers: map[string]apigen.InputDecodeAnswer{"SaveNoteInput": safeFieldAnswer},
	})
	if err == nil || !strings.Contains(err.Error(), "under one package name, decodeanswers") {
		t.Fatalf("a check and an answer under one package name: %v", err)
	}
}

// decodeAnswerPackage is the answer the run test writes into the API
// module: the field of a type error, never its value.
const decodeAnswerPackage = `package decodeanswers

import (
	"encoding/json"
	"errors"
)

func SafeField(err error) string {
	var typeError *json.UnmarshalTypeError
	if errors.As(err, &typeError) && typeError.Field != "" {
		return "Invalid request body at " + typeError.Field
	}
	return "Invalid request body"
}
`

// decodeAnswerRoutesTest runs in the API module: a body saveNote's decoder
// refuses is answered with the answer's message, which names the field
// and not the value, and never reaches the implementation; a body that
// decodes but breaks the type's rules still gets the validation refusal.
const decodeAnswerRoutesTest = `package rawbodycheckapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	api "example.com/schemas/api/raw-body-check-api"
	types "example.com/schemas/types/go/raw-body-check-api"
)

type notes struct{ calls int }

func (n *notes) SaveNote(_ context.Context, input *types.SaveNoteInput) (*string, error) {
	n.calls++
	return &input.Title, nil
}

func post(t *testing.T, url, body string) (int, map[string]any, string) {
	t.Helper()
	resp, err := http.Post(url+"/api/notes", "application/json", bytes.NewBufferString(body))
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
		t.Fatalf("%s: %s", body, raw)
	}
	return resp.StatusCode, decoded, string(raw)
}

func TestTheAnswerWordsTheDecodeRefusal(t *testing.T) {
	impl := &notes{}
	router := chi.NewRouter()
	if err := api.RegisterRoutes(router, api.Config{Logger: zap.NewNop(), Implementations: api.Implementations{Note: impl}}); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(router)
	defer server.Close()

	status, response, raw := post(t, server.URL, ` + "`" + `{"title": 12345, "body": {"a": 1}}` + "`" + `)
	if status != http.StatusBadRequest || response["detail"] != "Invalid request body at title" {
		t.Fatalf("decode refusal answered %d %v", status, response)
	}
	if strings.Contains(raw, "12345") {
		t.Fatalf("the answer repeats the refused value: %s", raw)
	}
	status, response, _ = post(t, server.URL, ` + "`" + `{"title": "t"}` + "`" + `)
	if status != http.StatusBadRequest || response["detail"] == "Invalid request body" {
		t.Fatalf("a body missing a required field answered %d %v, want the validation refusal", status, response)
	}
	if impl.calls != 0 {
		t.Fatalf("a refused request reached the implementation %d times", impl.calls)
	}
	if status, _, _ := post(t, server.URL, ` + "`" + `{"title": "t", "body": {"a": 1}}` + "`" + `); status != http.StatusOK || impl.calls != 1 {
		t.Fatalf("a valid body answered %d after %d calls", status, impl.calls)
	}
}
`

// TestInputDecodeAnswerRoutesAnswerWithTheMessage generates the Go types
// and API modules of raw-body-check-api with safeFieldAnswer registered
// for SaveNoteInput, writes the answer's package and decodeAnswerRoutesTest
// into the module and runs it. attachPhoto is left out, as
// TestRawBodyCheckRoutesRefuseBeforeDecoding leaves it out.
func TestInputDecodeAnswerRoutesAnswerWithTheMessage(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	schema := loadRawBodyCheckAPI(t)
	for _, set := range schema.OperationSets {
		set.Operations = slices.DeleteFunc(set.Operations, func(op *ir.FieldDef) bool { return op.Name == "attachPhoto" })
	}
	delete(schema.Types, "AttachPhotoInput")
	delete(schema.Scalars, "Media.Photo")
	apiDir := writeGoAPIModuleOver(t, schema, rawBodyCheckAPI, nil, nil, func(o *apigen.Options) {
		o.InputDecodeAnswers = map[string]apigen.InputDecodeAnswer{"SaveNoteInput": safeFieldAnswer}
	})
	for target, content := range map[string]string{
		filepath.Join(apiDir, "decodeanswers", "decodeanswers.go"): decodeAnswerPackage,
		filepath.Join(apiDir, "decode_answer_routes_test.go"):      decodeAnswerRoutesTest,
	} {
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runGoAPIModule(t, apiDir)
}
