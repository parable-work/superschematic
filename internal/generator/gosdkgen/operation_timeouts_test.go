package gosdkgen

import (
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/loader"
)

const timeoutsService = "fixture-timeouts-api"

// TestTheSDKWaitsAsLongAsTheOperationWorks runs operationTimeoutsSDKTest in
// the generated Go SDK of fixture-timeouts-api, whose operations have a
// @timeout of 10 seconds to ten minutes. An attempt of a call takes at most
// SDKConfig.Timeout, else five seconds more than the @timeout when that is
// more than 30, else 30 seconds. It holds until the last byte of the answer,
// and for a stream until its headers.
func TestTheSDKWaitsAsLongAsTheOperationWorks(t *testing.T) {
	schema, err := loader.LoadService(filepath.Join("..", "..", "loader", "tsreader", "testdata", "services", timeoutsService))
	if err != nil {
		t.Fatalf("load %s: %v", timeoutsService, err)
	}
	apiOutput, err := apigen.Generate(schema, apigen.Options{
		Provider:    sessionauth.Provider{},
		SchemaName:  timeoutsService,
		ModulePath:  "example.com/schemas/api/" + timeoutsService,
		TypesModule: "example.com/schemas/types/go/" + timeoutsService,
		Clock:       nestedArraysClock,
	})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	runInSDK(t, schema, apiOutput, timeoutsService, "operation_timeouts_test.go", operationTimeoutsSDKTest)
}

// operationTimeoutsSDKTest runs in the generated SDK module, in the SDK's
// own package. The time of a synctest bubble passes at once while every
// goroutine of it waits, so a test measures each timeout to the second.
const operationTimeoutsSDKTest = `package sdk

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"example.com/schemas/sdk/go/fixture-timeouts-api/namespaces"
	"example.com/schemas/sdk/go/fixture-timeouts-api/runtime"
	types "example.com/schemas/types/go/fixture-timeouts-api"
)

const scene = "{\"data\":{\"id\":\"s-1\",\"name\":\"harbour\",\"frames\":3},\"meta\":{\"requestId\":\"req-1\"}}"

// transport answers a request without a server.
type transport func(req *http.Request) (*http.Response, error)

func (t transport) RoundTrip(req *http.Request) (*http.Response, error) { return t(req) }

// silent never answers, so an attempt lasts until the client ends it.
func silent(req *http.Request) (*http.Response, error) {
	<-req.Context().Done()
	return nil, req.Context().Err()
}

// slowBody sends a byte of rest every five seconds while its request lasts.
type slowBody struct {
	ctx  context.Context
	rest []byte
}

func (b *slowBody) Read(p []byte) (int, error) {
	if len(b.rest) == 0 {
		return 0, io.EOF
	}
	select {
	case <-time.After(5 * time.Second):
	case <-b.ctx.Done():
		return 0, b.ctx.Err()
	}
	p[0], b.rest = b.rest[0], b.rest[1:]
	return 1, nil
}

func (b *slowBody) Close() error { return nil }

func answer(status int, contentType string, body io.ReadCloser) *http.Response {
	return &http.Response{StatusCode: status, ProtoMajor: 1, Header: http.Header{"Content-Type": {contentType}}, Body: body}
}

func client(t *testing.T, config SDKConfig) *FixtureTimeoutsApiSDK {
	t.Helper()
	config.BaseURL = "http://api.invalid"
	sdk, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	return sdk
}

type call struct {
	name string
	// seconds is how long an attempt of the call may take.
	seconds int
	run     func(ctx context.Context, sdk *FixtureTimeoutsApiSDK) error
}

var (
	getScene = call{"getScene, no @timeout", 30, func(ctx context.Context, sdk *FixtureTimeoutsApiSDK) error {
		_, err := sdk.ScenesNamespace.GetScene(ctx, "s-1")
		return err
	}}
	renderScene = call{"renderScene, 120 seconds", 125, func(ctx context.Context, sdk *FixtureTimeoutsApiSDK) error {
		_, err := sdk.ScenesNamespace.RenderScene(ctx, types.SceneInput{Name: "harbour", Frames: 3})
		return err
	}}
	uploadTextures = call{"uploadTextures, 600 seconds", 605, func(ctx context.Context, sdk *FixtureTimeoutsApiSDK) error {
		_, err := sdk.ScenesNamespace.UploadTextures(ctx, "s-1", types.TexturesInput{}, namespaces.ScenesUploadTexturesFiles{
			Textures: runtime.UploadFile{Filename: "textures.zip", ContentType: "application/zip", Reader: []byte("PK")},
		})
		return err
	}}
	downloadFilm = call{"downloadFilm, 120 seconds", 125, func(ctx context.Context, sdk *FixtureTimeoutsApiSDK) error {
		_, err := sdk.ScenesNamespace.DownloadFilm(ctx, "s-1")
		return err
	}}
	streamFrames = call{"streamFrames, 120 seconds", 125, func(ctx context.Context, sdk *FixtureTimeoutsApiSDK) error {
		stream, err := sdk.ScenesNamespace.StreamFrames(ctx, "s-1")
		if err != nil {
			return err
		}
		defer stream.Close()
		frames, err := io.ReadAll(stream.Body)
		if err == nil && string(frames) != scene {
			err = errors.New("read " + string(frames))
		}
		return err
	}}
	calls = []call{
		getScene, renderScene, uploadTextures, downloadFilm, streamFrames,
		{"estimateScene, 25 seconds", 30, func(ctx context.Context, sdk *FixtureTimeoutsApiSDK) error {
			_, err := sdk.ScenesNamespace.EstimateScene(ctx, "s-1")
			return err
		}},
		{"previewScene, 28 seconds", 33, func(ctx context.Context, sdk *FixtureTimeoutsApiSDK) error {
			_, err := sdk.ScenesNamespace.PreviewScene(ctx, "s-1")
			return err
		}},
		{"listMachines, the 60 seconds of its class", 65, func(ctx context.Context, sdk *FixtureTimeoutsApiSDK) error {
			_, err := sdk.FarmNamespace.ListMachines(ctx, runtime.PageRequest{})
			return err
		}},
		{"restartMachine, 10 seconds in place of its class's", 30, func(ctx context.Context, sdk *FixtureTimeoutsApiSDK) error {
			_, err := sdk.FarmNamespace.RestartMachine(ctx, "m-1")
			return err
		}},
	}
)

// lasts runs the call in a bubble and holds it to take seconds.
func lasts(t *testing.T, config SDKConfig, c call, seconds int, check func(t *testing.T, err error)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		err := c.run(t.Context(), client(t, config))
		if got, want := time.Since(start), time.Duration(seconds)*time.Second; got != want {
			t.Errorf("the call took %s, want %s (%v)", got, want, err)
		}
		check(t, err)
	})
}

func isNetworkError(t *testing.T, err error) {
	t.Helper()
	var network *NetworkError
	if !errors.As(err, &network) {
		t.Errorf("err = %#v, want a NetworkError", err)
	}
	isTimeout(t, err)
}

func isTimeout(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want context.DeadlineExceeded", err)
	}
}

func succeeds(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Error(err)
	}
}

func TestAnAttemptTakesTheTimeOfItsOperation(t *testing.T) {
	for _, c := range calls {
		t.Run(c.name, func(t *testing.T) {
			lasts(t, SDKConfig{Transport: transport(silent)}, c, c.seconds, isNetworkError)
		})
	}
}

func TestSDKConfigTimeoutComesFirst(t *testing.T) {
	for _, c := range calls {
		t.Run(c.name, func(t *testing.T) {
			lasts(t, SDKConfig{Transport: transport(silent), Timeout: 2000}, c, 2, isNetworkError)
			lasts(t, SDKConfig{Transport: transport(silent), Timeout: 900_000}, c, 900, isNetworkError)
		})
	}
}

// The answer comes at once and its body takes more than six minutes.
func TestTheTimeoutHoldsUntilTheLastByte(t *testing.T) {
	takes := 5 * len(scene)
	slowly := func(status int, contentType, body string) SDKConfig {
		return SDKConfig{Transport: transport(func(req *http.Request) (*http.Response, error) {
			return answer(status, contentType, &slowBody{ctx: req.Context(), rest: []byte(body)}), nil
		})}
	}
	t.Run("a call", func(t *testing.T) { lasts(t, slowly(200, "application/json", scene), renderScene, 125, isTimeout) })
	t.Run("an upload", func(t *testing.T) { lasts(t, slowly(200, "application/json", scene), uploadTextures, takes, succeeds) })
	t.Run("a download", func(t *testing.T) { lasts(t, slowly(200, "video/mp4", scene), downloadFilm, 125, isTimeout) })
	t.Run("not that of a stream", func(t *testing.T) {
		lasts(t, slowly(200, "application/octet-stream", scene), streamFrames, takes, succeeds)
	})
	t.Run("a refused stream", func(t *testing.T) {
		lasts(t, slowly(422, "application/problem+json", "{\"status\":422,\"detail\":\"the scene has no frames yet\"}"), streamFrames, 125, isTimeout)
	})
}

// The refusal that asks for another attempt comes with the last byte of its
// body after the timeout.
func TestACallThatRanOutOfTimeIsNotSentAgain(t *testing.T) {
	for _, c := range []call{renderScene, streamFrames} {
		t.Run(c.name, func(t *testing.T) {
			attempts := 0
			lasts(t, SDKConfig{Transport: transport(func(req *http.Request) (*http.Response, error) {
				attempts++
				return answer(429, "application/problem+json", &slowBody{ctx: req.Context(), rest: []byte(scene)}), nil
			})}, c, 125, isTimeout)
			if attempts != 1 {
				t.Errorf("%d attempts, want 1", attempts)
			}
		})
	}
}

// Each attempt takes 100 of its 125 seconds, and the server asks for a
// minute between them.
func TestEachAttemptHasTheWholeTimeout(t *testing.T) {
	attempts := 0
	config := SDKConfig{Transport: transport(func(req *http.Request) (*http.Response, error) {
		attempts++
		select {
		case <-time.After(100 * time.Second):
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
		if attempts == 1 {
			refused := answer(429, "application/problem+json", io.NopCloser(strings.NewReader("{}")))
			refused.Header.Set("Retry-After", "60")
			return refused, nil
		}
		return answer(200, "application/json", io.NopCloser(strings.NewReader(scene))), nil
	})}
	lasts(t, config, renderScene, 260, succeeds)
	if attempts != 2 {
		t.Errorf("%d attempts, want 2", attempts)
	}
}

func TestACallersContextEndsAnAttemptEarlier(t *testing.T) {
	for _, c := range []call{renderScene, streamFrames} {
		t.Run(c.name, func(t *testing.T) {
			run := c.run
			c.run = func(ctx context.Context, sdk *FixtureTimeoutsApiSDK) error {
				ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
				defer cancel()
				return run(ctx, sdk)
			}
			lasts(t, SDKConfig{Transport: transport(silent)}, c, 10, isNetworkError)
		})
	}
	t.Run("a stream's body", func(t *testing.T) {
		c := streamFrames
		c.run = func(ctx context.Context, sdk *FixtureTimeoutsApiSDK) error {
			ctx, cancel := context.WithTimeout(ctx, 200*time.Second)
			defer cancel()
			return streamFrames.run(ctx, sdk)
		}
		lasts(t, SDKConfig{Transport: transport(func(req *http.Request) (*http.Response, error) {
			return answer(200, "application/octet-stream", &slowBody{ctx: req.Context(), rest: bytes.Repeat([]byte("f"), 100)}), nil
		})}, c, 200, isTimeout)
	})
}

// A call that a token source makes with the context of the call it serves
// has the timeout of its own operation.
func TestACallInsideACallHasItsOwnTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		inner := client(t, SDKConfig{Transport: transport(silent)})
		var took time.Duration
		outer := client(t, SDKConfig{Transport: transport(silent), Auth: &AuthConfig{GetToken: func(ctx context.Context) (string, error) {
			start := time.Now()
			err := getScene.run(ctx, inner)
			took = time.Since(start)
			return "", err
		}}})
		if err := renderScene.run(t.Context(), outer); err == nil {
			t.Error("the call succeeded without a token")
		}
		if took != 30*time.Second {
			t.Errorf("the call inside took %s, want 30s", took)
		}
	})
}

// The connection to a server ends with the attempt.
func TestTheServerSeesTheEndOfAnAttempt(t *testing.T) {
	ended := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		for r.Context().Err() == nil {
			_, _ = io.WriteString(w, " ")
			w.(http.Flusher).Flush()
			time.Sleep(10 * time.Millisecond)
		}
		close(ended)
	}))
	defer server.Close()
	sdk, err := New(SDKConfig{BaseURL: server.URL, Timeout: 200})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	isTimeout(t, renderScene.run(t.Context(), sdk))
	if took := time.Since(start); took < 200*time.Millisecond || took > 5*time.Second {
		t.Errorf("the call took %s, want 200ms", took)
	}
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Error("the server still answers")
	}
}
`
