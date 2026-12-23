package gosdkgen

import "testing"

// TestRichTypeThroughTheGoSDK runs richTypeServerTest in the generated API
// module of rich-type-api: the SDK sends a document (#1348) and reads back
// the one the implementation received, an unset one is left out, and one
// its field may not hold is refused with its place and code.
func TestRichTypeThroughTheGoSDK(t *testing.T) {
	runAgainstRoutes(t, "rich-type-api", map[string][]byte{"rich_type_test.go": []byte(richTypeServerTest)})
}

const richTypeServerTest = `package richtypeapi_test

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/parable-work/superschematic/ir/richtext"
	"go.uber.org/zap"

	api "example.com/schemas/api/rich-type-api"
	sdk "example.com/schemas/sdk/go/rich-type-api"
	"example.com/schemas/sdk/go/rich-type-api/namespaces"
	types "example.com/schemas/types/go/rich-type-api"
)

type memos struct{ last *types.Memo }

func (m *memos) SaveMemo(_ context.Context, input *types.Memo) (*types.Memo, error) {
	m.last = input
	return input, nil
}

func TestTheSDKSendsADocument(t *testing.T) {
	impl := &memos{}
	router := chi.NewRouter()
	if err := api.RegisterRoutes(router, api.Config{Logger: zap.NewNop(), Implementations: api.Implementations{Memos: impl}}); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(router)
	defer server.Close()
	client, err := sdk.New(sdk.SDKConfig{BaseURL: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	body := richtext.Document(` + "`" + `{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"Hi"}]}]}` + "`" + `)
	saved, err := client.MemosNamespace.SaveMemo(context.Background(), types.Memo{Title: "Plan", Body: body})
	if err != nil {
		t.Fatal(err)
	}
	if saved.Body.PlainText() != "Hi" || impl.last.Summary.IsSet() {
		t.Errorf("saved %+v of %+v", saved, impl.last)
	}
	bad := richtext.Document(` + "`" + `{"type":"doc","content":[{"type":"nope"}]}` + "`" + `)
	_, err = client.MemosNamespace.SaveMemo(context.Background(), types.Memo{Title: "Plan", Body: bad})
	var refused *namespaces.ValidationError
	if !errors.As(err, &refused) || !strings.Contains(fmt.Sprint(refused.Errors["body"]), "/content/0: unknown_type") {
		t.Errorf("an unknown block is %v", err)
	}
}
`
