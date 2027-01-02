package registry

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
)

// Generated from @superschematic/api by running bun run gen-decorator-args
// in packages/schema-config. A single artifact serves both operation and
// operation-set registrations, including the optional argument flag.
//
//go:embed api-decorator-args.json
var apiDecoratorArgsJSON []byte

type apiArgument struct {
	Optional bool            `json:"optional"`
	Args     json.RawMessage `json:"args"`
}

var apiDecoratorArgs = func() map[string]apiArgument {
	var args map[string]apiArgument
	if err := json.Unmarshal(apiDecoratorArgsJSON, &args); err != nil {
		panic(err)
	}
	return args
}()

func attachAPIArgs(specs []DecoratorSpec) {
	for i := range specs {
		spec := &specs[i]
		if arg, ok := apiDecoratorArgs[spec.Name]; ok && spec.DeclaredIn(pkgAPI) {
			spec.Args, spec.optionalArg = arg.Args, arg.Optional
			if spec.Name != "paginated" {
				spec.explainArgs = explainAPIArgs
			}
		}
	}
}

// explainAPIArgs translates a failed schema check into the established
// author-facing diagnostic. Accepted options and required fields still
// come from the generated schema, not the diagnostic text.
func explainAPIArgs(s DecoratorSpec, args []any, cause error) error {
	if len(args) != 1 {
		if s.optionalArg {
			return fmt.Errorf("@%s takes at most one config object", s.Name)
		}
		return fmt.Errorf("@%s takes exactly one config object", s.Name)
	}
	cfg, ok := args[0].(map[string]any)
	if !ok {
		return fmt.Errorf("@%s config must be an object literal", s.Name)
	}
	for _, key := range slices.Sorted(maps.Keys(cfg)) {
		if _, ok := s.compiledArgs.Properties[key]; !ok {
			switch s.Name {
			case "idempotent":
				return fmt.Errorf("@idempotent has no option %q; it takes ttl and required", key)
			case "httpBinaryStream":
				return fmt.Errorf("@httpBinaryStream has no option %q; it takes contentType and responseHeaders", key)
			}
			return cause
		}
	}
	switch s.Name {
	case "idempotent":
		if required, present := cfg["required"]; present {
			if _, ok := required.(bool); !ok {
				return fmt.Errorf("@idempotent required must be true or false")
			}
		}
		return fmt.Errorf("@idempotent ttl must be a duration in a string, such as \"24h\"")
	case "httpBinaryStream":
		if _, present := cfg["contentType"]; !present {
			return fmt.Errorf("@httpBinaryStream requires a contentType, such as \"application/vnd.apache.arrow.stream\"")
		}
		if _, ok := cfg["contentType"].(string); !ok {
			return invalidStreamContentType()
		}
		return invalidStreamHeaders()
	case "rateLimit":
		if key, present := cfg["key"]; present {
			if _, ok := key.(string); !ok {
				return invalidRateLimitKey(key)
			}
		}
	}
	if len(s.compiledArgs.Required) == 1 {
		return fmt.Errorf("@%s requires a literal %s", s.Name, s.compiledArgs.Required[0])
	}
	return cause
}
