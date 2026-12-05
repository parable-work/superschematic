package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"time"

	"cloud.google.com/go/auth/credentials"

	migrate "github.com/parable-work/superschematic/runtime/migrate/go"
	"github.com/parable-work/superschematic/runtime/migrate/go/cloudsql"
	"github.com/parable-work/superschematic/runtime/migrate/go/postgres"
)

// scale runs one decision of the worker scaler (runtime/migrate/README.md,
// "Scaling"; D53, amended) for the Cloud Run worker pool --worker-pool
// names: it reads the pool's scale document from its annotation, the
// queues' depth on the database the document names, through the Cloud SQL
// Go connector as the document's user, and sets the pool's instance count
// when the decision changes it. A Cloud Scheduler job runs it every minute
// as an execution of the stack's migration job, so a run is bounded well
// under that (scaleTimeout).
func scale(ctx context.Context, args []string, o options) error {
	fs := flag.NewFlagSet(programName+" scale", flag.ContinueOnError)
	fs.SetOutput(o.stderr)
	pool := fs.String("worker-pool", "", "the Cloud Run worker `pool`: projects/<project>/locations/<region>/workerPools/<name>")
	if err := parse(fs, args); err != nil {
		return err
	}
	if !workerPoolPattern.MatchString(*pool) {
		return usageErrorf("scale needs --worker-pool projects/<project>/locations/<region>/workerPools/<name>; got %q", *pool)
	}
	ctx, cancel := context.WithTimeout(ctx, scaleTimeout)
	defer cancel()
	api := o.runAPI()
	p, err := api.workerPool(ctx, *pool)
	if err != nil {
		return err
	}
	doc, ok := p.Annotations[migrate.ScaleAnnotation]
	if !ok {
		return fmt.Errorf("worker pool %s has no %s annotation, so it is not scaled; a deploy that gives its worker a range writes it", *pool, migrate.ScaleAnnotation)
	}
	c, err := migrate.ReadScaleConfig([]byte(doc))
	if err != nil {
		return fmt.Errorf("worker pool %s: %w", *pool, err)
	}
	dial := o.cloudSQL
	if dial == nil {
		dial = newCloudSQLDialer
	}
	dialer, err := dial(ctx, c.CloudSQL.Instance)
	if err != nil {
		return err
	}
	defer func() { _ = dialer.Close() }()
	driver, err := postgres.Open(ctx, cloudsql.URL(c.CloudSQL.User, c.Database), postgres.Options{Dial: dialer.Dial})
	if err != nil {
		return err
	}
	defer func() { _ = driver.Close(context.WithoutCancel(ctx)) }()
	now := time.Now
	if o.now != nil {
		now = o.now
	}
	d, err := migrate.RunScale(ctx, driver, *pool, c, runPool{api: api, name: *pool}, now())
	if err != nil {
		return fmt.Errorf("scale worker %s: %w", c.Worker, err)
	}
	verb := "keeps"
	if d.Next != d.Current {
		verb = "set " + strconv.Itoa(d.Current) + " to"
	}
	_, err = fmt.Fprintf(o.stdout, "worker %s: %s %d instance(s): %s\n", c.Worker, verb, d.Next, d.Reason)
	return err
}

// scaleTimeout bounds one run, which Cloud Scheduler starts every minute.
const scaleTimeout = 50 * time.Second

// workerPoolPattern is a worker pool's resource name.
var workerPoolPattern = regexp.MustCompile(`^projects/[a-z][a-z0-9-]{4,28}[a-z0-9]/locations/[a-z0-9-]+/workerPools/[a-z]([a-z0-9-]{0,61}[a-z0-9])?$`)

// cloudPlatformScope is the scope the Cloud Run Admin API takes.
const cloudPlatformScope = "https://www.googleapis.com/auth/cloud-platform"

// runAPI reaches the Cloud Run Admin API's v2 worker pools.
type runAPI struct {
	// base is the API's root, https://run.googleapis.com unless a test
	// points it at a fake.
	base   string
	client *http.Client
	// token returns an access token; nil sends none.
	token func(ctx context.Context) (string, error)
}

// runAPI returns the options' Cloud Run Admin API, or the real one with
// application default credentials.
func (o options) runAPI() runAPI {
	if o.run != nil {
		return *o.run
	}
	return runAPI{
		base:   "https://run.googleapis.com",
		client: http.DefaultClient,
		token: func(ctx context.Context) (string, error) {
			creds, err := credentials.DetectDefault(&credentials.DetectOptions{Scopes: []string{cloudPlatformScope}})
			if err != nil {
				return "", fmt.Errorf("application default credentials: %w", err)
			}
			t, err := creds.Token(ctx)
			if err != nil {
				return "", fmt.Errorf("a token: %w", err)
			}
			return t.Value, nil
		},
	}
}

// workerPool is what the scaler reads of a worker pool.
type workerPool struct {
	Annotations map[string]string `json:"annotations"`
	Scaling     struct {
		// ManualInstanceCount is absent when it is zero.
		ManualInstanceCount int `json:"manualInstanceCount"`
	} `json:"scaling"`
}

func (a runAPI) workerPool(ctx context.Context, name string) (*workerPool, error) {
	body, err := a.do(ctx, http.MethodGet, "/v2/"+name, nil)
	if err != nil {
		return nil, fmt.Errorf("read worker pool %s: %w", name, err)
	}
	var p workerPool
	if err := json.Unmarshal(body, &p); err != nil {
		return nil, fmt.Errorf("read worker pool %s: %w", name, err)
	}
	return &p, nil
}

// setInstances sets the pool's manual instance count, and nothing else of
// it: the update mask names the count alone, which changes no revision.
func (a runAPI) setInstances(ctx context.Context, name string, n int) error {
	body, _ := json.Marshal(map[string]any{"scaling": map[string]any{"manualInstanceCount": n}})
	if _, err := a.do(ctx, http.MethodPatch, "/v2/"+name+"?updateMask=scaling.manualInstanceCount", body); err != nil {
		return fmt.Errorf("set worker pool %s to %d instance(s): %w", name, n, err)
	}
	return nil
}

func (a runAPI) do(ctx context.Context, method, path string, body []byte) ([]byte, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, a.base+path, reader)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if a.token != nil {
		t, err := a.token(ctx)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+t)
	}
	client := a.client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("%s: %s", resp.Status, bytes.TrimSpace(data))
	}
	return data, nil
}

// runPool is a worker pool the Cloud Run Admin API reads and sets.
type runPool struct {
	api  runAPI
	name string
}

func (p runPool) Instances(ctx context.Context) (int, error) {
	pool, err := p.api.workerPool(ctx, p.name)
	if err != nil {
		return 0, err
	}
	return pool.Scaling.ManualInstanceCount, nil
}

func (p runPool) SetInstances(ctx context.Context, n int) error {
	return p.api.setInstances(ctx, p.name, n)
}
