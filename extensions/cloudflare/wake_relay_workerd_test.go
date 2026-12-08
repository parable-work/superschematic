package cloudflare_test

import (
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/extensions/cloudflare"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/stack/workerdconfig"
)

// TestWakeRelayUnderWorkerd (#600) runs a drainer's wakes of the other
// drainers under the runtime's pinned workerd: the behavior ledger's
// embedding worker's QUEUE_WAKES and its WAKE_ service bindings, as its
// version holds them, each bound to the script every wake relay runs, the
// bytes the extension embeds, whose WORKFLOW is a stand-in that records
// each instance. testdata/workerd/wake-relay's waker installs the
// runtime's queue waker from those bindings, as drain.ts does, wakes each
// queue, and checks the instance, a wake the run covers sending none, the
// relay passing on the Workflow's refusal of an id it holds, and its
// refusal of a wake with no run id. The waker is bundled from the
// runtime's source with bun.
func TestWakeRelayUnderWorkerd(t *testing.T) {
	bin := workerdBinary(t)
	bun, err := exec.LookPath("bun")
	if err != nil {
		if os.Getenv("SUPERSCHEMATIC_REQUIRE_TS_CHECKS") != "" {
			t.Fatal("bun is not on PATH")
		}
		t.Skip("bun is not on PATH")
	}
	env, errs := resolveOver(t, assemble(t), ledgerStack(), behaviorLedger(), "Staging")
	if errs != nil {
		t.Fatal(errs)
	}
	bindings := versionBindings(t, node(t, env, "finances-api-embed-line-items.version"))
	wakes, _ := bindings[ir.QueueWakesVariable]["text"].(string)
	if wakes == "" {
		t.Fatal("the embedding worker holds no QUEUE_WAKES")
	}
	var wakeBindings []string
	for _, name := range slices.Sorted(maps.Keys(bindings)) {
		if b := bindings[name]; strings.HasPrefix(name, "WAKE_") {
			if b["type"] != "service" {
				t.Fatalf("the embedding worker binds %s as %v, want a service binding of a relay", name, b)
			}
			wakeBindings = append(wakeBindings, `(name = "`+name+`", service = "relay"),`)
		}
	}
	if len(wakeBindings) < 2 {
		t.Fatalf("the embedding worker binds the relays %v, want the other two drainers'", wakeBindings)
	}
	dir := t.TempDir()
	for _, file := range []string{"relay.capnp", "workflow.js"} {
		data, err := os.ReadFile(filepath.Join("testdata", "workerd", "wake-relay", file))
		if err != nil {
			t.Fatal(err)
		}
		data = []byte(strings.NewReplacer("$QUEUE_WAKES", capnpText(wakes), "$WAKE_BINDINGS", strings.Join(wakeBindings, "\n    ")).Replace(string(data)))
		if err := os.WriteFile(filepath.Join(dir, file), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, cloudflare.WakeRelayModule), []byte(cloudflare.WakeRelayScript()), 0o644); err != nil {
		t.Fatal(err)
	}
	waker, err := filepath.Abs(filepath.Join("testdata", "workerd", "wake-relay", "waker.ts"))
	if err != nil {
		t.Fatal(err)
	}
	build := exec.Command(bun, "build", "--target=browser", "--external=cloudflare:*", "--external=node:*", "--outfile", filepath.Join(dir, "drainer.js"), waker)
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("bun build the waker: %v\n%s", err, out)
	}
	cmd := exec.Command(bin, "test", "relay.capnp")
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("workerd test: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "a drainer's wakes through the relay: 4 queues, one instance, a duplicate refused") {
		t.Errorf("the waker did not report its checks:\n%s", out)
	}
}

// TestWakeRelayWithNativeWorkerdWorkflow (#1084) runs the embedded
// wake-relay.js against workerd's built-in Workflows runtime (`workflows` in
// wrangler.jsonc) with a real QueueWake WorkflowEntrypoint instead of a JS
// stand-in.
func TestWakeRelayWithNativeWorkerdWorkflow(t *testing.T) {
	bin := workerdBinary(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, cloudflare.WakeRelayModule), []byte(cloudflare.WakeRelayScript()), 0o644); err != nil {
		t.Fatal(err)
	}
	const tester = `import { WorkflowEntrypoint } from 'cloudflare:workers';
import WakeRelay from './wake-relay.js';

export class QueueWake extends WorkflowEntrypoint {
  async run(event, step) {
    return await step.do('record wake', async () => ({
      dueAt: event.payload?.dueAt,
    }));
  }
}

function check(cond, msg) {
  if (!cond) throw new Error(msg);
}

export default {
  async test(_ctrl, env, ctx) {
    const relay = new WakeRelay(ctx, env);
    const dueAt = Date.now();
    await relay.create({ id: 'due-native-1', params: { dueAt } });

    const inst = await env.WORKFLOW.get('due-native-1');
    const deadline = Date.now() + 10000;
    let status;
    while (Date.now() < deadline) {
      status = await inst.status();
      if (status.status === 'complete' || status.status === 'errored') break;
      await new Promise(resolve => setTimeout(resolve, 25));
    }
    check(status && status.status === 'complete', 'expected workflow complete, got ' + JSON.stringify(status));
    check(status.output && status.output.dueAt === dueAt, 'unexpected workflow output: ' + JSON.stringify(status));

    let rejected = false;
    try {
      await relay.create({ params: {} });
    } catch (err) {
      rejected = String(err.message).includes('a wake names a run id');
    }
    check(rejected, 'expected relay to reject missing run id');

    const res = await relay.fetch(new Request('https://relay.internal/'));
    check(res.status === 404, 'expected 404 from relay fetch, got ' + res.status);
  },
};
`
	if err := os.WriteFile(filepath.Join(dir, "tester.js"), []byte(tester), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := workerdconfig.Config{
		Name:               "wake-relay-native-workflow",
		Main:               "tester.js",
		CompatibilityDate:  cloudflare.CompatibilityDate,
		CompatibilityFlags: []string{"nodejs_als"},
		NoBundle:           true,
		Workflows: []workerdconfig.Workflow{
			{
				Name:      "queue-wake",
				Binding:   cloudflare.WakeRelayWorkflowBinding,
				ClassName: ir.QueueWakeClass,
			},
		},
	}
	cfgPath := filepath.Join(dir, workerdconfig.DefaultFilename)
	if err := cfg.WriteFile(cfgPath); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, "test", "--experimental", "--data-dir", filepath.Join(dir, ".state"), cfgPath)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("workerd test (native workflow): %v\n%s", err, out)
	}
}
