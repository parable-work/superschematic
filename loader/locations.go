package loader

import (
	"github.com/parable-work/superschematic/internal/loader/schemafile"
	"github.com/parable-work/superschematic/internal/loader/verify"
)

// JSON, decoded documents and YAML aliases carry no line numbers. Give
// their declarations a file so the verifier can also locate their members
// by the enclosing declaration, keeping any more precise YAML positions.
func recordDocumentLocations(locations map[string]verify.SourceLocation, doc *schemafile.Document, source string) {
	record := func(name string) {
		if _, ok := locations[name]; !ok && name != "" {
			locations[name] = verify.SourceLocation{File: source}
		}
	}
	for name := range doc.Types {
		record(name)
	}
	for name := range doc.Enums {
		record(name)
	}
	for name := range doc.Scalars {
		record(name)
	}
	for name := range doc.Unions {
		record(name)
	}
	for _, set := range doc.OperationSets {
		if set != nil {
			record(set.Name)
		}
	}
	for _, job := range doc.Jobs {
		if job != nil {
			record(job.Name)
		}
	}
	for _, worker := range doc.Workers {
		if worker != nil {
			record(worker.Name)
		}
	}
	for _, deriver := range doc.Derivers {
		if deriver != nil {
			record(deriver.Name)
		}
	}
	for _, store := range doc.MemoryStoreDeclarations {
		if store != nil {
			record(store.Name)
		}
	}
	for _, app := range doc.Apps {
		if app != nil {
			record(app.Name)
		}
	}
	for _, policy := range doc.ClassificationPolicies {
		if policy != nil {
			record(policy.Name)
		}
	}
}
