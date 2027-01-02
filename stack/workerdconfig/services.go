package workerdconfig

import (
	"encoding/json"
	"fmt"
	"maps"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// ServicesHeader opens the services of a standalone workerd configuration.
const ServicesHeader = `using Workerd = import "/workerd/workerd.capnp";

const config :Workerd.Config = (
  services = [
`

// WriteDisk adds a writable disk. Callers supply slashed paths, relative to
// a deployed bundle or absolute for a local process or managed host.
func WriteDisk(b *strings.Builder, name, dir string) {
	fmt.Fprintf(b, "    (name = %s, disk = (path = %s, writable = true)),\n", CapnpQuote(name), CapnpQuote(dir))
}

// Module is a file embedded in a Worker, in entrypoint and import order.
type Module struct {
	Name string
	Path string
	Wasm bool
}

// BundleModules names the entrypoint and the WebAssembly files bundle.ts
// placed beside it. Local runners can instead supply their own module list.
func BundleModules(main string, wasm []string) []Module {
	modules := []Module{{Name: "main.js", Path: main}}
	for _, name := range wasm {
		modules = append(modules, Module{Name: name, Path: path.Join(path.Dir(main), name), Wasm: true})
	}
	return modules
}

// WriteModules writes a bundle's module list.
func WriteModules(b *strings.Builder, main string, wasm []string) {
	writeModules(b, BundleModules(main, wasm))
}

func writeModules(b *strings.Builder, modules []Module) {
	b.WriteString("      modules = [\n")
	for _, m := range modules {
		kind := "esModule"
		if m.Wasm {
			kind = "wasm"
		}
		fmt.Fprintf(b, "        (name = %s, %s = embed %s),\n", CapnpQuote(m.Name), kind, CapnpQuote(filepath.ToSlash(m.Path)))
	}
	b.WriteString("      ],\n")
}

// WriteWorkerStart opens an application Worker. The caller appends the
// target-specific bindings and storage and closes the service.
func WriteWorkerStart(b *strings.Builder, name string, modules []Module, date string, flags []string) {
	fmt.Fprintf(b, "    (name = %s, worker = (\n", CapnpQuote(name))
	writeModules(b, modules)
	fmt.Fprintf(b, "      compatibilityDate = %s,\n", CapnpQuote(date))
	if len(flags) > 0 {
		quoted := make([]string, len(flags))
		for i, flag := range flags {
			quoted[i] = CapnpQuote(flag)
		}
		fmt.Fprintf(b, "      compatibilityFlags = [%s],\n", strings.Join(quoted, ", "))
	}
}

// WriteD1Service adds the SQLite-backed D1 service and its disk.
func WriteD1Service(b *strings.Builder, dir string) {
	WriteDisk(b, "d1-storage", dir)
	b.WriteString("    (name = \"d1\", worker = (\n")
	b.WriteString("      modules = [(name = \"d1.js\", bundled = \"/workerd/d1.js\")],\n")
	fmt.Fprintf(b, "      compatibilityDate = %s,\n", CapnpQuote(InternalCompatibilityDate))
	b.WriteString("      durableObjectNamespaces = [(className = \"D1Database\", uniqueKey = \"D1Database\", enableSql = true)],\n")
	b.WriteString("      durableObjectStorage = (localDisk = \"d1-storage\"),\n")
	b.WriteString("      bindings = [(name = \"DATABASE\", durableObjectNamespace = \"D1Database\")],\n")
	b.WriteString("    )),\n")
}

// WriteR2Service adds R2 and its backing store. The bucket creates its
// own r2 subdirectory under dir.
func WriteR2Service(b *strings.Builder, dir string) {
	WriteDisk(b, "r2-storage", dir)
	b.WriteString("    (name = \"r2-blobs\", bucket = (path = \"r2\", localDisk = \"r2-storage\")),\n")
	b.WriteString("    (name = \"r2\", worker = (\n")
	b.WriteString("      modules = [(name = \"r2.js\", bundled = \"/workerd/r2.js\")],\n")
	fmt.Fprintf(b, "      compatibilityDate = %s,\n", CapnpQuote(InternalCompatibilityDate))
	b.WriteString("      bindings = [(name = \"BLOBS\", service = \"r2-blobs\")],\n")
	b.WriteString("    )),\n")
}

// WriteMemoryStoreService adds the shared MemoryStoreObject isolate.
// A composed bundle embeds the class in its application Worker instead.
func WriteMemoryStoreService(b *strings.Builder, dir string) {
	WriteDisk(b, "do-storage", dir)
	b.WriteString("    (name = \"memorystore\", worker = (\n")
	b.WriteString("      modules = [(name = \"memorystore-object.js\", esModule = embed \"memorystore-object.js\")],\n")
	fmt.Fprintf(b, "      compatibilityDate = %s,\n", CapnpQuote(InternalCompatibilityDate))
	b.WriteString("      durableObjectNamespaces = [(className = \"MemoryStoreObject\", uniqueKey = \"MemoryStoreObject\", enableSql = true)],\n")
	b.WriteString("      durableObjectStorage = (localDisk = \"do-storage\"),\n")
	b.WriteString("    )),\n")
}

// WriteSecretsService adds workerd's built-in Secrets Store. The map
// associates each secret ID with the name of its environment variable.
func WriteSecretsService(b *strings.Builder, variables map[string]string) {
	b.WriteString("    (name = \"secrets\", worker = (\n")
	b.WriteString("      modules = [(name = \"secrets-store.js\", bundled = \"/workerd/secrets-store.js\")],\n")
	fmt.Fprintf(b, "      compatibilityDate = %s,\n", CapnpQuote(InternalCompatibilityDate))
	b.WriteString("      bindings = [\n")
	for _, id := range slices.Sorted(maps.Keys(variables)) {
		fmt.Fprintf(b, "        %s,\n", EnvironmentBinding("env:"+id, variables[id]))
	}
	b.WriteString("      ],\n")
	b.WriteString("    )),\n")
}

// WorkflowOwner names a workflow and the service that exports its class.
type WorkflowOwner struct {
	Name, Service string
}

// WriteWorkflowsService adds workerd's workflow engine. Worker order is
// preserved for bindings, while encoding/json sorts the settings by name.
func WriteWorkflowsService(b *strings.Builder, dir string, owners []WorkflowOwner) error {
	workflows := map[string]struct{}{}
	for _, owner := range owners {
		workflows[owner.Name] = struct{}{}
	}
	settings, err := json.Marshal(workflows)
	if err != nil {
		return err
	}
	WriteDisk(b, "workflows-storage", dir)
	b.WriteString("    (name = \"workflows\", worker = (\n")
	b.WriteString("      modules = [(name = \"workflows.js\", bundled = \"/workerd/workflows.js\")],\n")
	fmt.Fprintf(b, "      compatibilityDate = %s,\n", CapnpQuote(InternalCompatibilityDate))
	b.WriteString("      compatibilityFlags = [\"workflows_preserve_non_retryable_error_message\"],\n")
	b.WriteString("      durableObjectStorage = (localDisk = \"workflows-storage\"),\n")
	b.WriteString("      bindings = [\n")
	for _, owner := range owners {
		fmt.Fprintf(b, "        (name = %s, durableObjectNamespace = (className = %s, serviceName = %s)),\n",
			CapnpQuote("workflow:"+owner.Name),
			CapnpQuote("miniflare-workflows-"+owner.Name),
			CapnpQuote(owner.Service))
	}
	fmt.Fprintf(b, "        (name = \"WORKFLOWS\", json = %s),\n", CapnpQuote(string(settings)))
	b.WriteString("      ],\n")
	b.WriteString("    )),\n")
	return nil
}

// CronTarget identifies the service that handles a cron binding's schedules.
// A local Worker has its own service name. A composed bundle binds its
// configured name to the single service named "app".
type CronTarget struct {
	Service string
	Crons   []string
}

// WriteCronService adds workerd's scheduler and its bindings in name order.
func WriteCronService(b *strings.Builder, dir string, targets map[string]CronTarget) error {
	schedules := map[string][]string{}
	for name, target := range targets {
		schedules[name] = target.Crons
	}
	cronsJSON, err := json.Marshal(schedules)
	if err != nil {
		return err
	}
	WriteDisk(b, "cron-storage", dir)
	b.WriteString("    (name = \"cron\", worker = (\n")
	b.WriteString("      modules = [(name = \"cron.js\", bundled = \"/workerd/cron.js\")],\n")
	fmt.Fprintf(b, "      compatibilityDate = %s,\n", CapnpQuote(InternalCompatibilityDate))
	b.WriteString("      compatibilityFlags = [\"service_binding_extra_handlers\"],\n")
	b.WriteString("      durableObjectNamespaces = [(className = \"Schedule\", uniqueKey = \"Schedule\", enableSql = true)],\n")
	b.WriteString("      durableObjectStorage = (localDisk = \"cron-storage\"),\n")
	b.WriteString("      bindings = [\n")
	b.WriteString("        (name = \"SCHEDULE\", durableObjectNamespace = \"Schedule\"),\n")
	fmt.Fprintf(b, "        (name = \"CRONS\", json = %s),\n", CapnpQuote(string(cronsJSON)))
	for _, svc := range slices.Sorted(maps.Keys(targets)) {
		fmt.Fprintf(b, "        (name = %s, service = %s),\n", CapnpQuote(svc), CapnpQuote(targets[svc].Service))
	}
	b.WriteString("      ],\n")
	b.WriteString("    )),\n")
	return nil
}
