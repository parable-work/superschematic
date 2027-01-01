package yamlreader

import "go.yaml.in/yaml/v3"

// A definition in a map is declared at its key. Standalone definitions
// and sequence items are declared at their name property, which may be
// several lines below the start of the mapping.
func recordLocations(mapping *yaml.Node, documentForm bool, locate func(path string, line, col int)) {
	record := func(name string, at, body *yaml.Node) {
		if at == nil || name == "" {
			return
		}
		locate(name, at.Line, at.Column)
		for key, items := range mappingPairs(body) {
			switch key.Value {
			case "fields", "operations", "values":
				for _, item := range items.Content {
					if member, site := nameSite(item); site != nil {
						locate(name+"."+member, site.Line, site.Column)
					}
				}
			}
		}
	}
	if !documentForm {
		name, at := nameSite(mapping)
		record(name, at, mapping)
		return
	}
	for key, value := range mappingPairs(mapping) {
		switch key.Value {
		case "types", "enums", "scalars", "unions":
			for entry := range defMapEntries(value) {
				record(entry.name, entry.key, entry.body)
			}
		case "operationSets", "jobs", "workers", "derivers", "memoryStoreDeclarations", "apps", "classificationPolicies":
			for _, item := range value.Content {
				name, at := nameSite(item)
				record(name, at, item)
			}
		}
	}
}

func nameSite(mapping *yaml.Node) (string, *yaml.Node) {
	for key, value := range mappingPairs(mapping) {
		if key.Value == "name" && value.Kind == yaml.ScalarNode {
			return value.Value, key
		}
	}
	return "", nil
}
