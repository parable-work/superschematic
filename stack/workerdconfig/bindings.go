package workerdconfig

import (
	"encoding/json"
	"fmt"
	"strings"
)

// CapnpProps is a one-member props object of a service designator.
func CapnpProps(name, value string) string {
	encoded, err := json.Marshal(map[string]string{name: value})
	if err != nil {
		// A map of strings always encodes.
		panic(err)
	}
	return "props = (json = " + CapnpQuote(string(encoded)) + ")"
}

// EnvironmentBinding reads the value from the process at startup.
func EnvironmentBinding(binding, variable string) string {
	return fmt.Sprintf("(name = %s, fromEnvironment = %s)", CapnpQuote(binding), CapnpQuote(variable))
}

// TextBinding defines a literal string in a Worker.
func TextBinding(binding, value string) string {
	return fmt.Sprintf("(name = %s, text = %s)", CapnpQuote(binding), CapnpQuote(value))
}

// WriteSecretBinding gives a Worker access to a built-in Secrets Store secret.
func WriteSecretBinding(b *strings.Builder, binding, secret string) {
	fmt.Fprintf(b, "        (name = %s, service = (name = \"secrets\", entrypoint = \"SecretsStoreSecret\", %s)),\n",
		CapnpQuote(binding), CapnpProps("secret_name", secret))
}

// WriteD1Binding wraps the named database with workerd's D1 API.
func WriteD1Binding(b *strings.Builder, binding, database string) {
	fmt.Fprintf(b, "        (name = %s, wrapped = (moduleName = \"cloudflare-internal:d1-api\", innerBindings = [(name = \"fetcher\", service = (name = \"d1\", %s))])),\n",
		CapnpQuote(binding), CapnpProps("database", database))
}

// WriteR2Binding exposes the named bucket through the R2 service.
func WriteR2Binding(b *strings.Builder, binding, bucket string) {
	fmt.Fprintf(b, "        (name = %s, r2Bucket = (name = \"r2\", %s)),\n",
		CapnpQuote(binding), CapnpProps("bucket", bucket))
}

// WriteMemoryStoreBinding exposes the shared MemoryStoreObject namespace.
func WriteMemoryStoreBinding(b *strings.Builder, binding string) {
	fmt.Fprintf(b, "        (name = %s, durableObjectNamespace = (serviceName = \"memorystore\", className = \"MemoryStoreObject\")),\n", CapnpQuote(binding))
}

// WorkflowBindingService is the binding service of a workflow, used by both
// the Workflows engine and the exported API binding.
func WorkflowBindingService(name string) string {
	return "(name = \"workflows\", entrypoint = \"WorkflowBinding\", " + CapnpProps("workflow", name) + ")"
}

// WriteWorkflowBinding exposes the named workflow through the Workflows API.
func WriteWorkflowBinding(b *strings.Builder, binding, name string) {
	fmt.Fprintf(b, "        (name = %s, wrapped = (moduleName = \"cloudflare-internal:workflows-api\", innerBindings = [(name = \"fetcher\", service = %s)])),\n",
		CapnpQuote(binding), WorkflowBindingService(name))
}
