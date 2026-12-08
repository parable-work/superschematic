package cloudflare_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/extensions/cloudflare"
	"github.com/parable-work/superschematic/stack/workerdconfig"
)

// TestMemoryStoreObjectUnderWorkerd (#1084) runs the embedded
// memorystore-object.js SQLite Durable Object under workerd via native
// wrangler.jsonc (`exports` with `storage: "sqlite"`), exercising increment,
// count, claim, delete, alarm() TTL cleanup, and SSE pub/sub fan-out.
func TestMemoryStoreObjectUnderWorkerd(t *testing.T) {
	bin := workerdBinary(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, cloudflare.MemoryStoreModule), []byte(cloudflare.MemoryStoreObjectScript()), 0o644); err != nil {
		t.Fatal(err)
	}
	const tester = `export { MemoryStoreObject } from './memorystore-object.js';

function check(cond, msg) {
  if (!cond) throw new Error(msg);
}

async function post(stub, path, body) {
  const res = await stub.fetch('https://memorystore.internal' + path, {
    method: 'POST',
    headers: { 'content-type': 'application/json' },
    body: JSON.stringify(body),
  });
  return { status: res.status, json: res.status === 204 ? null : await res.json() };
}

export default {
  async test(_ctrl, env) {
    const stub = env.MEMORY_STORE.get(env.MEMORY_STORE.idFromName('shop-cache:k1'));

    let r = await post(stub, '/increment', { key: 'k1', ttlMs: 60000 });
    check(r.status === 200 && r.json.value === 1, 'increment 1: ' + JSON.stringify(r));
    r = await post(stub, '/increment', { key: 'k1', ttlMs: 60000 });
    check(r.status === 200 && r.json.value === 2, 'increment 2: ' + JSON.stringify(r));
    r = await post(stub, '/count', { key: 'k1' });
    check(r.status === 200 && r.json.value === 2, 'count: ' + JSON.stringify(r));
    r = await post(stub, '/delete', { key: 'k1' });
    check(r.status === 204, 'delete: ' + JSON.stringify(r));
    r = await post(stub, '/count', { key: 'k1' });
    check(r.status === 200 && r.json.value === 0, 'count after delete: ' + JSON.stringify(r));

    r = await post(stub, '/claim', { key: 'lock1', ttlMs: 60000 });
    check(r.status === 200 && r.json.claimed === true, 'claim 1: ' + JSON.stringify(r));
    r = await post(stub, '/claim', { key: 'lock1', ttlMs: 60000 });
    check(r.status === 200 && r.json.claimed === false, 'claim 2: ' + JSON.stringify(r));

    // Short-lived counter expires and resets.
    r = await post(stub, '/increment', { key: 'ephemeral', ttlMs: 50 });
    check(r.status === 200 && r.json.value === 1, 'ephemeral inc: ' + JSON.stringify(r));
    await new Promise(resolve => setTimeout(resolve, 90));
    r = await post(stub, '/count', { key: 'ephemeral' });
    check(r.status === 200 && r.json.value === 0, 'ephemeral expired: ' + JSON.stringify(r));

    // SSE publish -> subscribe fan-out on the same Durable Object shard.
    const chStub = env.MEMORY_STORE.get(env.MEMORY_STORE.idFromName('shop-cache:ch1'));
    const subRes = await chStub.fetch('https://memorystore.internal/subscribe?channel=ch1');
    check(subRes.status === 200 && subRes.body !== null, 'subscribe status: ' + subRes.status);
    const reader = subRes.body.getReader();
    const decoder = new TextDecoder();
    const firstChunk = await reader.read();
    check(!firstChunk.done && decoder.decode(firstChunk.value).includes(': ok'), 'expected SSE ok comment');

    const payload = btoa('hello-memorystore');
    const pub = await post(chStub, '/publish', { channel: 'ch1', dataBase64: payload });
    check(pub.status === 200 && pub.json.delivered === 1, 'publish: ' + JSON.stringify(pub));

    const msgChunk = await reader.read();
    check(!msgChunk.done && decoder.decode(msgChunk.value).includes('data: ' + payload), 'expected published SSE frame');
    await reader.cancel();
  },
};
`
	if err := os.WriteFile(filepath.Join(dir, "tester.js"), []byte(tester), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := workerdconfig.Config{
		Name:               "memorystore-native-do",
		Main:               "tester.js",
		CompatibilityDate:  cloudflare.CompatibilityDate,
		CompatibilityFlags: []string{"nodejs_als"},
		NoBundle:           true,
		Exports: map[string]workerdconfig.Export{
			cloudflare.MemoryStoreClassName: {Type: "durable-object", Storage: "sqlite"},
		},
		DurableObjects: &workerdconfig.DurableObjects{
			Bindings: []workerdconfig.DurableObjectBinding{
				{Name: cloudflare.MemoryStoreSelfBinding, ClassName: cloudflare.MemoryStoreClassName},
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
		t.Fatalf("workerd test (memorystore DO): %v\n%s", err, out)
	}
}
