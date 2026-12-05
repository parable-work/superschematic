package cigen

import (
	"fmt"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/registry"
	"github.com/parable-work/superschematic/internal/stack/local"
)

// The queue workflow (#673, D96 left): a stack whose DB services declare a
// queue gets `<stack>-queue.yml` beside its workflow, which runs `stack
// queue` on a cloud environment's deployed run when someone dispatches it.
// Its design, as the issue settled it:
//
//   - What its log shows. `dead` runs with --redact: each message's ID,
//     attempts and death, and the count, never a message or its last
//     error, which may hold personal data; a workflow's log is read by
//     everyone who reads the repository, for a public repository the
//     world, for 90 days. No input turns it off. An operator reads a
//     message from their own machine, where `stack queue dead` prints it
//     to their terminal alone. retry, drop and backfill print IDs and
//     counts alone.
//   - Who approves it. Every operation, a listing too, runs in the queue
//     job, in the GitHub environment of the environment's name, as the
//     deploy job does: that environment's required reviewers approve each
//     run before it signs in, and the run's name, which the approval page
//     shows, holds the operation, the queue, the environment and the IDs.
//     No operation is committed to the repository first: a dead message's
//     ID is the run's data, not the project's, and a committed operation
//     would wait for a pull request's review and merge to retry a message
//     that failed an hour ago, and then stay in the tree. The job holds
//     the deployer's credentials whatever it runs, so a listing is
//     approved as a retry is.
//   - What a dispatch takes. The environment, a choice of the environments
//     with a queue job; the queue, a choice of the stack's queues; the
//     operation, a choice of dead, retry, drop and backfill; the IDs, a
//     string; and all, a boolean. GitHub refuses a choice outside its
//     options. The prepare job then checks the operation against the
//     stack with `stack queue --check`, with no credentials and before
//     anyone is asked to approve: the queue's database in the
//     environment, each ID a UUID, IDs or all for a retry or a drop and
//     neither for dead or backfill. Every input reaches a command through
//     the step's env, never through the command's text.
//   - Which credentials it reads. The deployer's, which the deploy job
//     signs in with, in the same GitHub environment: on gcp Workload
//     Identity Federation as `<stack>-deployer`, which admits a dispatch
//     of the branch in the environment's GitHub environment (D69), and
//     whose project's migration job the operation runs as the migrator;
//     on Cloudflare the deployer's token and the state's passphrase, which
//     reads the manifest and a D1 database's outputs, and the origin
//     connection strings of the databases on Hyperdrive. Only the step
//     that runs `stack queue` reads them, and the cloud job runs no
//     project code: prepare evaluated the sidecar documents, with no
//     credentials, and the queue job reads them with --prepared. A
//     narrower operator account, which could run the migration job alone,
//     is a bootstrap change of each target, and is left.

// GitHubQueueWorkflow is the file name of stack's queue workflow in its
// install directory (#673).
func GitHubQueueWorkflow(stack string) string { return stack + "-queue.yml" }

// queueOperations are the `stack queue` commands a dispatch chooses among,
// in the order its choice lists them, and what each step is named.
var queueOperations = []struct{ name, title string }{
	{"dead", "List the dead messages of the queue"},
	{"retry", "Retry dead messages of the queue"},
	{"drop", "Drop dead messages of the queue"},
	{"backfill", "Backfill the queue"},
}

// queueInputs are the environment variables a queue step reads the
// dispatch's inputs from, by operation: an input never appears in a
// command's text, which the shell would read.
func queueInputs(operation string, environment bool) [][2]string {
	var env [][2]string
	if environment {
		env = append(env, [2]string{"ENVIRONMENT", "${{ inputs.environment }}"})
	}
	env = append(env, [2]string{"QUEUE", "${{ inputs.queue }}"})
	if operation == "retry" || operation == "drop" {
		env = append(env, [2]string{"IDS", "${{ inputs.ids }}"}, [2]string{"ALL", "${{ inputs.all }}"})
	}
	return env
}

// queueFlags are the flags of operation that read the dispatch's IDs and
// all: a drop of every message is confirmed by the reviewers who approved
// the run, whose name says so.
func queueFlags(operation string) []string {
	switch operation {
	case "dead":
		return []string{"--redact"}
	case "retry":
		return []string{`--ids "$IDS"`, `--all="$ALL"`}
	case "drop":
		return []string{`--ids "$IDS"`, `--all="$ALL"`, `--yes="$ALL"`}
	}
	return nil
}

// queueEnvironments are the environments a queue job runs on, in
// declaration order, and a note for each other one, which says why it has
// none.
func (g github) queueEnvironments() ([]registry.CIEnvironment, []string) {
	var envs []registry.CIEnvironment
	var notes []string
	for _, env := range g.req.Environments {
		e := env.Environment
		switch {
		case e.Target == local.Target:
			notes = append(notes, fmt.Sprintf("%s is on the %s target: run %s stack queue on it from your machine, beside stack dev.", e.Environment, local.Target, g.cli))
		case e.IsBinary():
			notes = append(notes, fmt.Sprintf("%s is on the %s target, which builds one binary and deploys no database CI reaches.", e.Environment, e.Target))
		case len(e.Parameters) > 0:
			notes = append(notes, fmt.Sprintf("%s takes parameters (%s): run %s stack queue on a member from your machine, with --param.", e.Environment, strings.Join(e.Parameters, ", "), g.cli))
		case !env.HasSeam:
			notes = append(notes, fmt.Sprintf("%s is on the %s target, which gives a CI job no way to sign in.", e.Environment, e.Target))
		case !env.Queues:
			notes = append(notes, fmt.Sprintf("%s is on the %s target, which runs no queue operation.", e.Environment, e.Target))
		case env.Identity(registry.CIDeployer) == nil:
			notes = append(notes, fmt.Sprintf("%s has no CI identity for deployer yet: run %s stack bootstrap %s --stack %s, which records it, and build again.", e.Environment, g.cli, e.Environment, g.req.Stack.Dir))
		default:
			envs = append(envs, env)
		}
	}
	return envs, notes
}

// renderQueue writes the stack's queue workflow, or nil for a stack with
// no queue or no environment a queue job runs on.
func (g github) renderQueue() ([]byte, error) {
	st := g.req.Stack
	envs, notes := g.queueEnvironments()
	if len(st.Queues) == 0 || len(envs) == 0 {
		return nil, nil
	}
	var names []string
	jobs := []job{}
	for _, env := range envs {
		names = append(names, env.Environment.Environment)
	}
	jobs = append(jobs, g.queuePrepare(names))
	for _, env := range envs {
		j, err := g.queueJob(env)
		if err != nil {
			return nil, err
		}
		jobs = append(jobs, j)
	}
	seen := map[string]string{}
	for _, j := range jobs {
		if other, dup := seen[j.id]; dup {
			return nil, fmt.Errorf("queue jobs %q and %q both take the id %s; rename an environment", other, j.name, j.id)
		}
		seen[j.id] = j.name
	}

	w := &yamlWriter{}
	g.queueHeader(w, notes)
	w.line(0, "name: "+scalar(st.Name+" queue"))
	// The run's name is what the approval page shows the environment's
	// reviewers: the operation, the queue, the environment and the IDs.
	w.line(0, "run-name: "+quoted("${{ inputs.operation }} ${{ inputs.queue }} in ${{ inputs.environment }}${{ inputs.all && ', every dead message' || '' }}${{ inputs.ids != '' && format(', {0}', inputs.ids) || '' }}"))
	w.blank()
	w.line(0, "on:")
	w.line(1, "workflow_dispatch:")
	w.line(2, "inputs:")
	choice := func(name, description string, options []string, def string) {
		w.line(3, name+":")
		w.line(4, "description: "+quoted(description))
		w.line(4, "type: choice")
		w.line(4, "required: true")
		if def != "" {
			w.line(4, "default: "+scalar(def))
		}
		w.line(4, "options:")
		for _, o := range options {
			w.line(5, "- "+scalar(o))
		}
	}
	choice("environment", "The environment whose deployed run the operation runs on: its GitHub environment's reviewers approve the run", names, "")
	choice("queue", "The queue, <db>.<Queue>", st.Queues, "")
	var operations []string
	for _, op := range queueOperations {
		operations = append(operations, op.name)
	}
	choice("operation", "dead lists the dead messages' IDs, attempts and deaths; retry makes them ready again; drop deletes them; backfill enqueues a message for each row the queue's triggers would", operations, "dead")
	w.line(3, "ids:")
	w.line(4, "description: "+quoted("retry and drop: the IDs of the dead messages, as dead lists them, separated by commas or spaces"))
	w.line(4, "type: string")
	w.line(4, "required: false")
	w.line(4, `default: ""`)
	w.line(3, "all:")
	w.line(4, "description: "+quoted("retry and drop: every dead message of the queue, in place of IDs"))
	w.line(4, "type: boolean")
	w.line(4, "required: false")
	w.line(4, "default: false")
	w.blank()
	w.line(0, "permissions:")
	w.line(1, "contents: read")
	w.blank()
	w.line(0, "jobs:")
	for i, j := range jobs {
		if i > 0 {
			w.blank()
		}
		j.write(w)
	}
	return w.bytes(), nil
}

// queueHeader writes the comment that opens the queue workflow.
func (g github) queueHeader(w *yamlWriter, notes []string) {
	st := g.req.Stack
	by := "superschematic " + g.req.Version
	if g.req.Version == "" {
		by = "superschematic (a checkout build, no release)"
	}
	w.line(0, fmt.Sprintf("# Code generated by %s from stack %s. DO NOT EDIT.", by, st.Name))
	w.line(0, "#")
	w.comment(0, fmt.Sprintf("The stack's service is %s. Change it and build it again with %s build, which writes this file beside %s.", st.Dir, g.cli, GitHubWorkflow(st.Name)))
	w.line(0, "#")
	if g.why != "" {
		w.comment(0, g.why)
		w.line(0, "#")
	}
	w.comment(0, fmt.Sprintf("Run it from the branch %s, from the Actions tab or with gh workflow run %s -f environment=<environment> -f queue=<db>.<Queue> -f operation=dead, to run %s stack queue on a cloud environment's deployed run: dead lists a queue's dead messages, retry makes the ones it names, or all, ready again, drop deletes them, and backfill enqueues a message for each row the queue's triggers would.", g.branch, GitHubQueueWorkflow(st.Name), g.cli))
	w.line(0, "#")
	w.comment(0, "prepare checks the operation against the stack with stack queue --check and prepares the sidecar documents, with no credentials. The queue job of the chosen environment then runs in the GitHub environment of its name, whose required reviewers approve every run, named for its operation, queue, environment and IDs, before it signs in as the deployer the deploy job signs in as. Give each environment required reviewers.")
	w.line(0, "#")
	w.comment(0, "The log holds the dead messages' IDs, attempts and deaths and the counts, never a message or its last error, which may hold personal data (--redact): read those from your own machine with stack queue dead.")
	if len(notes) > 0 {
		w.line(0, "#")
		w.line(0, "# Environments with no queue job:")
		for _, note := range notes {
			w.item(0, note)
		}
	}
	w.blank()
}

// queuePrepare is the job that checks a dispatch's operation against the
// stack and prepares the documents of the environments, with no
// credentials, as the stack workflow's prepare job does (D47, amended): it
// builds nothing, since a queue operation reads the schemas and the
// deployed run alone.
func (g github) queuePrepare(environments []string) job {
	st := g.req.Stack
	steps := []step{g.checkout(), g.install()}
	steps = append(steps, g.packages()...)
	steps = append(steps, step{
		name: "Refuse IDs for dead or backfill",
		cond: "(inputs.operation == 'dead' || inputs.operation == 'backfill') && (inputs.ids != '' || inputs.all)",
		run:  `echo "::error::dead and backfill take no message IDs and no all; name them for retry or drop" && exit 1`,
	})
	for _, op := range queueOperations {
		args := []string{g.cli, "stack", "queue", op.name, `"$ENVIRONMENT"`, `"$QUEUE"`, "--stack", st.Dir}
		args = append(args, queueFlags(op.name)...)
		args = append(args, "--check")
		steps = append(steps, step{
			name: "Check " + op.name + " on the queue",
			cond: "inputs.operation == '" + op.name + "'",
			env:  queueInputs(op.name, true),
			run:  strings.Join(args, " "),
		})
	}
	args := append([]string{g.cli, "stack", "prepare"}, environments...)
	args = append(args, "--stack", st.Dir, "--dir", `"$RUNNER_TEMP/prepared"`, "--no-build")
	steps = append(steps,
		step{name: "Prepare the documents of " + strings.Join(environments, ", "), run: strings.Join(args, " ")},
		step{
			name: "Upload what prepare made",
			uses: &actionUpload,
			with: [][2]string{{"name", preparedArtifact}, {"path", preparedDir}, {"if-no-files-found", "error"}, {"retention-days", "1"}},
		},
	)
	return job{id: "prepare", name: "prepare", cond: fmt.Sprintf("github.ref == 'refs/heads/%s'", g.branch), steps: steps}
}

// queueJob is the job that runs the dispatched operation on env, as
// deployer, in the GitHub environment of its name, once its reviewers
// approve: one step per operation, each run on its own choice.
func (g github) queueJob(env registry.CIEnvironment) (job, error) {
	e := env.Environment
	steps, in, err := g.cloudSetup(env, registry.CIDeployer)
	if err != nil {
		return job{}, err
	}
	for _, op := range queueOperations {
		args := []string{g.cli, "stack", "queue", op.name, e.Environment, `"$QUEUE"`, "--stack", g.req.Stack.Dir, preparedFlag}
		args = append(args, queueFlags(op.name)...)
		steps = append(steps, step{
			name: op.title + " in " + e.Environment,
			cond: "inputs.operation == '" + op.name + "'",
			env:  slices.Concat(in.env, queueInputs(op.name, false)),
			run:  strings.Join(args, " "),
		})
	}
	return job{
		id:          "queue-" + jobID(e.Environment),
		name:        "queue " + e.Environment,
		needs:       "prepare",
		cond:        fmt.Sprintf("inputs.environment == '%s' && github.ref == 'refs/heads/%s'", e.Environment, g.branch),
		environment: e.Environment,
		cloud:       in.idToken,
		// One operation at a time per environment, in a group of its own:
		// GitHub cancels a pending job its group's next one replaces, so
		// sharing the deploy's group could cancel a pending deploy.
		concurrency: g.req.Stack.Name + "-" + e.Environment + "-queue",
		steps:       steps,
	}, nil
}
