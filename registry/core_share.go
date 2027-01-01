package registry

import (
	"fmt"
	"maps"
	"regexp"
	"slices"

	ir "github.com/parable-work/superschematic/ir"
)

// shareDecorators returns the declarations of links, invitations and
// mentions (#1360, #1348), from @superschematic/db and only in DB schemas:
// @shareLinks on the class that is the table of share links, @invitations
// on the one of invitations, whose fields the loader fills, and @mentions
// on a table with a RichText field. ir.Schema.Validate checks what each
// declaration alone decides, and the loader's verification pass the tables
// and the queue it names.
func shareDecorators() []DecoratorSpec {
	return []DecoratorSpec{
		{
			Name: "shareLinks", Packages: []string{pkgDB}, Target: TargetType, externalSource: true,
			Kinds: []string{string(ir.SchemaKindDB)},
			Apply: func(n Node, args []any, _ Site) error {
				if len(args) != 0 {
					return fmt.Errorf("@shareLinks on %s takes no arguments: the loader fills the class's fields", n.Type.Name)
				}
				n.Type.ShareLinks = &ir.ShareLinksDef{}
				return nil
			},
		},
		{
			Name: "invitations", Packages: []string{pkgDB}, Target: TargetType, externalSource: true,
			Kinds: []string{string(ir.SchemaKindDB)},
			Apply: func(n Node, args []any, _ Site) error {
				if len(args) != 0 {
					return fmt.Errorf("@invitations on %s takes no arguments: the loader fills the class's fields", n.Type.Name)
				}
				n.Type.Invitations = &ir.InvitationsDef{}
				return nil
			},
		},
		{
			Name: "mentions", Packages: []string{pkgDB}, Target: TargetType,
			Kinds: []string{string(ir.SchemaKindDB)},
			Apply: func(n Node, args []any, _ Site) error {
				if n.Type.Mentions != nil {
					return fmt.Errorf("a class takes one @mentions")
				}
				def, err := mentionsOf(n.Type.Name, args)
				if err != nil {
					return err
				}
				n.Type.Mentions = def
				return nil
			},
		},
	}
}

// mentionsOf reads @mentions<T>({ people, queue }) on the class named
// typeName.
func mentionsOf(typeName string, args []any) (*ir.MentionsDef, error) {
	const shape = "@mentions<T>({ people, queue })"
	if len(args) != 1 {
		return nil, fmt.Errorf("@mentions on %s takes one options object: %s", typeName, shape)
	}
	obj, ok := args[0].(map[string]any)
	if !ok {
		return nil, ArgErrorf(0, "@mentions on %s takes an options object: %s", typeName, shape)
	}
	def := &ir.MentionsDef{}
	for _, key := range slices.Sorted(maps.Keys(obj)) {
		var err error
		switch key {
		case "people":
			if def.People, err = classOrName(obj[key]); err != nil {
				return nil, ArgErrorf(0, "@mentions on %s: people is the table whose rows a document mentions, by its class: %v", typeName, err)
			}
		case "queue":
			if def.Queue, err = classOrName(obj[key]); err != nil {
				return nil, ArgErrorf(0, "@mentions on %s: queue is the @queue class a new mention enqueues a message on: %v", typeName, err)
			}
		default:
			return nil, ArgErrorf(0, "@mentions on %s has no option %q; it takes people and queue", typeName, key)
		}
	}
	return def, nil
}

// shareOperationDecorators returns @shareLinkOperations(Type, { path? }) and
// @invitationOperations(Type, { path? }), from @superschematic/api (#1360),
// each on a class with no members, which the walker reads as an operation
// set, and @linkAccess() on a hand-written operation. The loader adds the
// sets' operations; the rules that read the API's database are the
// verification pass's, so every form meets them.
func shareOperationDecorators() []DecoratorSpec {
	return []DecoratorSpec{
		{
			Name: "shareLinkOperations", Packages: []string{pkgAPI}, Target: TargetOperationSet,
			Apply: func(n Node, args []any, _ Site) error {
				typeName, path, err := shareSetOf("shareLinkOperations", "Page", args, n.OperationSet)
				if err != nil {
					return err
				}
				n.OperationSet.ShareLinkOperations = &ir.ShareLinkOperationsConfig{Type: typeName, Path: path}
				return nil
			},
		},
		{
			Name: "invitationOperations", Packages: []string{pkgAPI}, Target: TargetOperationSet,
			Apply: func(n Node, args []any, _ Site) error {
				typeName, path, err := shareSetOf("invitationOperations", "Page", args, n.OperationSet)
				if err != nil {
					return err
				}
				n.OperationSet.InvitationOperations = &ir.InvitationOperationsConfig{Type: typeName, Path: path}
				return nil
			},
		},
		{
			Name: "linkAccess", Packages: []string{pkgAPI}, Target: TargetOperation,
			Apply: func(n Node, args []any, _ Site) error {
				if len(args) != 0 {
					return fmt.Errorf("@linkAccess takes no arguments: a request that carries a share link alone may reach the operation")
				}
				n.Field.LinkAccess = true
				return nil
			},
		},
	}
}

// routeSegment is a path option's form: one segment of a route.
var routeSegment = regexp.MustCompile(`^[a-z][a-z0-9]*(-[a-z0-9]+)*$`)

// shareSetOf reads the table and the options of the decorator name on set.
func shareSetOf(name, example string, args []any, set *ir.OperationSet) (typeName, path string, err error) {
	other := importerContradicts(set)
	if other == "" && set.Importer != nil {
		other = "importer"
	}
	switch other {
	case "":
	case name:
		return "", "", fmt.Errorf("@%s appears twice on the class: a set serves one table", name)
	default:
		return "", "", fmt.Errorf("@%s contradicts @%s on the same class: a class takes one of them", name, other)
	}
	if len(args) != 1 && len(args) != 2 {
		return "", "", fmt.Errorf("@%s takes a table, imported from the API's database, and its options: @%s(%s)", name, name, example)
	}
	if typeName, err = DecodeClassRef(args[0]); err != nil {
		return "", "", ArgErrorf(0, "@%s takes the table as a class, imported from the API's database: %v", name, err)
	}
	if len(args) == 1 {
		return typeName, "", nil
	}
	options, ok := args[1].(map[string]any)
	if !ok {
		return "", "", ArgErrorf(1, "@%s takes its options as an object, { path? }", name)
	}
	for _, key := range slices.Sorted(maps.Keys(options)) {
		if key != "path" {
			return "", "", ArgErrorf(1, "@%s takes path, not %s", name, key)
		}
		if path, ok = options[key].(string); !ok || !routeSegment.MatchString(path) {
			return "", "", ArgErrorf(1, "@%s: path is the one segment its routes are under below the row's, in kebab case; got %v", name, options[key])
		}
	}
	return typeName, path, nil
}
