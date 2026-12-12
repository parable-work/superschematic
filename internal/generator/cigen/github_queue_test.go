package cigen_test

import (
	"bytes"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"

	"github.com/parable-work/superschematic/internal/generator/cigen"
	"github.com/parable-work/superschematic/internal/goldentest"
	ir "github.com/parable-work/superschematic/ir"
	publicregistry "github.com/parable-work/superschematic/registry"
)

// queueGolden is the queue workflow the fixture renders (#673), and
// queueWorkflow where the generator writes it under the output root.
const (
	queueGolden   = "testdata/golden/shop-stack-queue.yml"
	queueWorkflow = "ci/shop-stack/github/shop-stack-queue.yml"
)

// dispatchInput is a workflow_dispatch input as yaml.v3 reads it.
type dispatchInput struct {
	Type     string   `yaml:"type"`
	Required bool     `yaml:"required"`
	Default  any      `yaml:"default"`
	Options  []string `yaml:"options"`
}

// parseDispatch reads a workflow's triggers, its run's name and its
// dispatch's inputs, in order.
func parseDispatch(t *testing.T, data []byte) (on map[string]any, runName string, order []string, inputs map[string]dispatchInput) {
	t.Helper()
	var doc struct {
		RunName string         `yaml:"run-name"`
		On      map[string]any `yaml:"on"`
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	var nodes struct {
		On struct {
			WorkflowDispatch struct {
				Inputs yaml.Node `yaml:"inputs"`
			} `yaml:"workflow_dispatch"`
		} `yaml:"on"`
	}
	if err := yaml.Unmarshal(data, &nodes); err != nil {
		t.Fatal(err)
	}
	inputs = map[string]dispatchInput{}
	content := nodes.On.WorkflowDispatch.Inputs.Content
	for i := 0; i+1 < len(content); i += 2 {
		var in dispatchInput
		if err := content[i+1].Decode(&in); err != nil {
			t.Fatal(err)
		}
		order = append(order, content[i].Value)
		inputs[content[i].Value] = in
	}
	return doc.On, doc.RunName, order, inputs
}

// TestQueueWorkflow renders the fixture's queue workflow (#673) and checks
// it against the golden file, which -update rewrites, and its structure:
// a dispatch alone, whose choices are the environments with a queue job
// and the stack's queues; a prepare job that checks the operation with
// `stack queue --check` and prepares the documents with no credentials;
// and a queue job per cloud environment without parameters, in the GitHub
// environment of its name, as deployer, whose stack commands read every
// input through their env, list with --redact and read --prepared.
func TestQueueWorkflow(t *testing.T) {
	r := newRepo(t, withGit, withWorkflows)
	r.mustBuild(t)
	got := readFile(t, filepath.Join(r.out, filepath.FromSlash(queueWorkflow)))
	if goldentest.Updating() {
		if err := os.WriteFile(queueGolden, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if want := readFile(t, queueGolden); !bytes.Equal(got, want) {
		t.Errorf("%s differs from %s; run with -update and review the diff", queueWorkflow, queueGolden)
	}
	if installed := filepath.Join(r.root, ".github", "workflows", "shop-stack-queue.yml"); !bytes.Equal(readFile(t, installed), got) {
		t.Errorf("%s is not the queue workflow the build wrote", installed)
	}

	on, runName, order, inputs := parseDispatch(t, got)
	if _, ok := on["workflow_dispatch"]; !ok || len(on) != 1 {
		t.Errorf("on = %v, want workflow_dispatch alone", on)
	}
	for _, want := range []string{"inputs.operation", "inputs.queue", "inputs.environment", "inputs.all", "inputs.ids"} {
		if !strings.Contains(runName, want) {
			t.Errorf("run-name %q, which the reviewers read, does not name %s", runName, want)
		}
	}
	if want := []string{"environment", "queue", "operation", "ids", "all"}; !slices.Equal(order, want) {
		t.Errorf("inputs = %v, want %v", order, want)
	}
	for name, want := range map[string]dispatchInput{
		"environment": {Type: "choice", Required: true, Options: []string{"Beta", "Live"}},
		"queue":       {Type: "choice", Required: true, Options: []string{"shop-db.OrderPlaced"}},
		"operation":   {Type: "choice", Required: true, Default: "dead", Options: []string{"dead", "retry", "drop", "backfill"}},
		"ids":         {Type: "string", Default: ""},
		"all":         {Type: "boolean", Default: false},
	} {
		in := inputs[name]
		if in.Type != want.Type || in.Required != want.Required || in.Default != want.Default || !slices.Equal(in.Options, want.Options) {
			t.Errorf("input %s = %+v, want %+v", name, in, want)
		}
	}

	w := parseWorkflow(t, got)
	if w.name != "shop-stack queue" {
		t.Errorf("name = %q", w.name)
	}
	if want := []string{"prepare", "queue-beta", "queue-live"}; !slices.Equal(w.order, want) {
		t.Fatalf("jobs = %v, want %v", w.order, want)
	}
	prep := w.jobs["prepare"]
	if prep.If != "github.ref == 'refs/heads/main'" || prep.Permissions != nil || prep.Environment != "" {
		t.Errorf("prepare: if %q, permissions %v, environment %q", prep.If, prep.Permissions, prep.Environment)
	}
	if s := prep.step("Refuse IDs for dead or backfill"); s == nil || s.If != "(inputs.operation == 'dead' || inputs.operation == 'backfill') && (inputs.ids != '' || inputs.all)" || !strings.HasSuffix(s.Run, "exit 1") {
		t.Errorf("prepare refuses IDs for dead and backfill with %+v", s)
	}
	for op, want := range map[string]string{
		"dead":     `superschematic stack queue dead "$ENVIRONMENT" "$QUEUE" --stack schemas/services/shop-stack --redact --check`,
		"retry":    `superschematic stack queue retry "$ENVIRONMENT" "$QUEUE" --stack schemas/services/shop-stack --ids "$IDS" --all="$ALL" --check`,
		"drop":     `superschematic stack queue drop "$ENVIRONMENT" "$QUEUE" --stack schemas/services/shop-stack --ids "$IDS" --all="$ALL" --yes="$ALL" --check`,
		"backfill": `superschematic stack queue backfill "$ENVIRONMENT" "$QUEUE" --stack schemas/services/shop-stack --check`,
	} {
		s := prep.step("Check " + op + " on the queue")
		if s == nil || s.Run != want || s.If != "inputs.operation == '"+op+"'" {
			t.Errorf("prepare checks %s with %+v, want %s", op, s, want)
			continue
		}
		if s.Env["ENVIRONMENT"] != "${{ inputs.environment }}" || s.Env["QUEUE"] != "${{ inputs.queue }}" {
			t.Errorf("prepare's check of %s reads env %v", op, s.Env)
		}
	}
	if s := prep.step("Prepare the documents of Beta, Live"); s == nil || s.Run != `superschematic stack prepare Beta Live --stack schemas/services/shop-stack --dir "$RUNNER_TEMP/prepared" --no-build` {
		t.Errorf("prepare's step = %+v", s)
	}
	if prep.step("Build the services") != nil {
		t.Error("the queue workflow's prepare builds the services, which a queue operation does not read")
	}

	for _, tc := range []struct{ id, environment, account string }{
		{"queue-beta", "Beta", "shop-stack-deployer@acme-beta.fake.test"},
		{"queue-live", "Live", "shop-stack-deployer@acme-live.fake.test"},
	} {
		j := w.jobs[tc.id]
		if string(j.Needs) != "prepare" || j.Environment != tc.environment ||
			j.If != "inputs.environment == '"+tc.environment+"' && github.ref == 'refs/heads/main'" {
			t.Errorf("%s: needs %q, environment %q, if %q", tc.id, j.Needs, j.Environment, j.If)
		}
		if j.Concurrency.Group != "shop-stack-"+tc.environment+"-queue" || j.Concurrency.CancelInProgress {
			t.Errorf("%s: concurrency %+v, want a group of its own apart from the deploy's", tc.id, j.Concurrency)
		}
		signIn := j.step("Sign in to Google Cloud as deployer")
		if signIn == nil || signIn.With["service_account"] != tc.account || j.Permissions["id-token"] != "write" {
			t.Errorf("%s signs in with %+v, permissions %v", tc.id, signIn, j.Permissions)
		}
		at := j.index("Sign in to Google Cloud as deployer")
		for i, op := range []struct{ name, title, flags string }{
			{"dead", "List the dead messages of the queue", " --redact"},
			{"retry", "Retry dead messages of the queue", ` --ids "$IDS" --all="$ALL"`},
			{"drop", "Drop dead messages of the queue", ` --ids "$IDS" --all="$ALL" --yes="$ALL"`},
			{"backfill", "Backfill the queue", ""},
		} {
			name := op.title + " in " + tc.environment
			s := j.step(name)
			want := `superschematic stack queue ` + op.name + ` ` + tc.environment + ` "$QUEUE" --stack schemas/services/shop-stack --prepared "$RUNNER_TEMP/prepared"` + op.flags
			if s == nil || s.Run != want || s.If != "inputs.operation == '"+op.name+"'" || j.index(name) != at+1+i {
				t.Errorf("%s: %q = %+v at step %d, want %s at %d", tc.id, name, s, j.index(name), want, at+1+i)
				continue
			}
			if strings.Contains(s.Run, "${{") || s.Env["QUEUE"] != "${{ inputs.queue }}" {
				t.Errorf("%s: %s reads the dispatch's inputs other than through its env: %+v", tc.id, name, s)
			}
			if _, ok := s.Env["IDS"]; ok != (op.name == "retry" || op.name == "drop") {
				t.Errorf("%s: %s reads IDS: %v", tc.id, name, s.Env)
			}
		}
	}
	for _, want := range []string{
		"# - Dev is on the local target: run superschematic stack queue on it from",
		"# - Review takes parameters (pr): run superschematic stack queue on a member",
		"--redact",
	} {
		if !bytes.Contains(got, []byte(want)) {
			t.Errorf("the queue workflow's header lacks %q", want)
		}
	}
	lint(t, queueGolden)
}

// TestNoQueueWorkflowWithoutAQueue: a stack whose DB services declare no
// queue, or with no environment a queue job runs on, gets no queue
// workflow, and its check job checks none.
func TestNoQueueWorkflowWithoutAQueue(t *testing.T) {
	envs := []publicregistry.CIEnvironment{{
		Environment: &ir.ResolvedEnvironment{Stack: "edge-stack", Environment: "Staging", Target: "edge", Provisioner: "pulumi"},
		HasSeam:     true, Queues: true,
		Planner:  &publicregistry.CIIdentity{Kind: "cloudflare-api-token", Fields: map[string]string{"token": "PLANNER", "passphrase": "PASSPHRASE"}},
		Deployer: &publicregistry.CIIdentity{Kind: "cloudflare-api-token", Fields: map[string]string{"token": "DEPLOYER", "passphrase": "PASSPHRASE"}},
	}}
	request := func(queues []string, envs []publicregistry.CIEnvironment) publicregistry.CIRequest {
		return publicregistry.CIRequest{
			Stack: publicregistry.CIStack{
				Name: "edge-stack", Dir: "schemas/services/edge-stack", ServicesRoot: "schemas/services",
				SchemasRoot: "schemas", OutputRoot: "schemas/dist", Queues: queues,
			},
			Environments: envs,
			Options:      publicregistry.CIOptions{Branch: "main"},
			Version:      version,
		}
	}
	noRunner := slices.Clone(envs)
	noRunner[0].Queues = false
	for name, req := range map[string]publicregistry.CIRequest{
		"no queue":        request(nil, envs),
		"no queue runner": request([]string{"edge-db.Sync"}, noRunner),
	} {
		files, err := cigen.GitHub().Render(req)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(files) != 1 || files[0].Path != "edge-stack.yml" {
			t.Errorf("%s: files %v, want the stack's workflow alone", name, files)
		}
		if bytes.Contains(files[0].Data, []byte("edge-stack-queue.yml")) {
			t.Errorf("%s: check checks a queue workflow the build does not write", name)
		}
	}
	files, err := cigen.GitHub().Render(request([]string{"edge-db.Sync"}, envs))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 2 || files[1].Path != cigen.GitHubQueueWorkflow("edge-stack") {
		t.Fatalf("files = %v", files)
	}
	w := parseWorkflow(t, files[1].Data)
	j := w.jobs["queue-staging"]
	if j.Permissions != nil {
		t.Errorf("the token's queue job asks for permissions %v", j.Permissions)
	}
	s := j.step("Retry dead messages of the queue in Staging")
	if s == nil || s.Env["CLOUDFLARE_API_TOKEN"] != "${{ secrets.DEPLOYER }}" || s.Env["PULUMI_CONFIG_PASSPHRASE"] != "${{ secrets.PASSPHRASE }}" || s.Env["IDS"] != "${{ inputs.ids }}" {
		t.Errorf("the token's retry reads %+v, want the deployer's secrets and the inputs", s)
	}
	for _, step := range j.Steps {
		if strings.Contains(strings.Join(slices.Collect(maps.Values(step.Env)), " "), "PLANNER") {
			t.Errorf("%s reads the planner's token", step.Name)
		}
	}
}
