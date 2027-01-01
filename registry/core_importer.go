package registry

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
)

// importsDecorator registers @imports("<part>") from @superschematic/db
// (#820), on the three classes a database's importers keep.
func importsDecorator() DecoratorSpec {
	return DecoratorSpec{
		Name: "imports", Packages: []string{pkgDB}, Target: TargetType, externalSource: true,
		Kinds: []string{string(ir.SchemaKindDB)},
		Apply: func(n Node, args []any, _ Site) error {
			if n.Type.Imports != nil {
				return fmt.Errorf("a class takes one @imports")
			}
			shape := fmt.Sprintf("@imports(part), part one of %s", strings.Join(ir.ImportsParts, ", "))
			if len(args) != 1 {
				return fmt.Errorf("@imports on %s takes one argument: %s", n.Type.Name, shape)
			}
			part, ok := args[0].(string)
			if !ok || !ir.IsImportsPart(part) {
				return ArgErrorf(0, "@imports on %s: %v is no part of an import: %s", n.Type.Name, args[0], shape)
			}
			n.Type.Imports = &ir.ImportsDef{Part: part}
			return nil
		},
	}
}

// importerDecorator registers @importer<Table>({ ... }) from
// @superschematic/api (#820): on a class with no members, which the walker
// reads as an operation set.
func importerDecorator() DecoratorSpec {
	return DecoratorSpec{
		Name: "importer", Packages: []string{pkgAPI}, Target: TargetOperationSet,
		typeArgs: 1,
		Apply:    func(n Node, args []any, _ Site) error { return applyImporter(args, n.OperationSet) },
	}
}

const importerShape = `@importer<Contact>({ key: "handle", fields: ["handle", "name"] })`

// importerPath matches an importer's path: kebab-case segments.
var importerPath = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*(/[a-z0-9]+(-[a-z0-9]+)*)*$`)

// applyImporter reads the options of @importer. args[0] is the table's class
// name, which the frontend resolved from the type argument. Whether the names
// are the table's is the verification pass's to say, for every form.
func applyImporter(args []any, set *ir.OperationSet) error {
	if set.Importer != nil {
		return fmt.Errorf("@importer appears twice on the class")
	}
	if other := importerContradicts(set); other != "" {
		return fmt.Errorf("@importer contradicts @%s on the same class: a class takes one of them", other)
	}
	if len(args) != 2 {
		return fmt.Errorf("@importer takes its options as one object: %s", importerShape)
	}
	table, _ := args[0].(string)
	options, ok := args[1].(map[string]any)
	if !ok {
		return ArgErrorf(1, "@importer takes its options as one object: %s", importerShape)
	}
	cfg := &ir.ImporterConfig{Type: table}
	whole := func(key string, value any, most int64) (int64, error) {
		n, ok := wholeNumber(value)
		if !ok || n < 1 || int64(n) > most {
			return 0, ArgErrorf(1, "@importer: %s is a whole number from 1 to %d", key, most)
		}
		return int64(n), nil
	}
	for _, key := range slices.Sorted(maps.Keys(options)) {
		value := options[key]
		switch key {
		case "key":
			if name, ok := value.(string); ok && name != "" {
				cfg.Key = []string{name}
				continue
			}
			names, err := importerMembers("key", value)
			if err != nil {
				return err
			}
			cfg.Key = names
		case "fields":
			names, err := importerMembers("fields", value)
			if err != nil {
				return err
			}
			cfg.Fields = names
		case "by":
			names, err := importerMembers("by", value)
			if err != nil {
				return err
			}
			cfg.By = names
		case "path", "bucket", "readPermission", "overridePermission":
			text, ok := value.(string)
			if !ok || strings.TrimSpace(text) == "" {
				return ArgErrorf(1, "@importer: %s must be a non-empty string", key)
			}
			switch key {
			case "path":
				if !importerPath.MatchString(text) {
					return ArgErrorf(1, "@importer: path is the routes' place below /api, in kebab case and with no parameter, such as \"contact-imports\"")
				}
				cfg.Path = text
			case "bucket":
				cfg.Bucket = text
			case "readPermission":
				cfg.ReadPermission = text
			case "overridePermission":
				cfg.OverridePermission = text
			}
		case "maxBytes":
			n, err := whole(key, value, ir.MaxImportMaxBytes)
			if err != nil {
				return err
			}
			cfg.MaxBytes = n
		case "maxLines":
			n, err := whole(key, value, ir.MaxImportMaxLines)
			if err != nil {
				return err
			}
			cfg.MaxLines = int(n)
		case "maxLineBytes":
			n, err := whole(key, value, ir.MaxImportMaxLineBytes)
			if err != nil {
				return err
			}
			cfg.MaxLineBytes = int(n)
		case "retention":
			seconds, ok := parsePositiveDurationSeconds(value)
			if !ok {
				return ArgErrorf(1, "@importer: retention is a duration of whole seconds, such as \"720h\"")
			}
			cfg.RetentionSeconds = seconds
		default:
			return ArgErrorf(1, "@importer has no option %s; it takes key, fields, path, bucket, maxBytes, maxLines, maxLineBytes, retention, readPermission, by and overridePermission", key)
		}
	}
	if len(cfg.Key) == 0 {
		return ArgErrorf(1, "@importer names the key a line's row is found by: %s", importerShape)
	}
	if len(cfg.Fields) == 0 {
		return ArgErrorf(1, "@importer names the fields a file may set: %s", importerShape)
	}
	set.Importer = cfg
	return nil
}

// importerMembers reads a list of members of the table, each once.
func importerMembers(key string, value any) ([]string, error) {
	names, err := nonEmptyStrings(value)
	if err != nil {
		return nil, ArgErrorf(1, "@importer: %s %s", key, err)
	}
	for i, name := range names {
		if slices.Contains(names[:i], name) {
			return nil, ArgErrorf(1, "@importer: %s names %s twice", key, name)
		}
	}
	return names, nil
}

// importerContradicts is the other decorator that already says what the
// class's operations are, or empty.
func importerContradicts(set *ir.OperationSet) string {
	switch {
	case set.BehaviorOperations != nil:
		return "behaviorOperations"
	case set.GraphOperations != nil:
		return "graphOperations"
	case set.RowFeatureOperations != nil:
		return "rowFeatureOperations"
	case set.TriageOperations != nil:
		return "triageOperations"
	case set.AccessGrantsOperations != nil:
		return "accessGrantsOperations"
	case set.ShareLinkOperations != nil:
		return "shareLinkOperations"
	case set.InvitationOperations != nil:
		return "invitationOperations"
	case set.ErasureOperations != nil:
		return "erasureOperations"
	case set.ModerationOperations != nil:
		return "moderationOperations"
	case set.WebhookEndpointOperations != nil:
		return "webhookEndpointOperations"
	case set.UserSessions != nil:
		return "userSessions"
	case set.UserAdministration != nil:
		return "userAdministration"
	}
	return ""
}
