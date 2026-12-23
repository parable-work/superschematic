package registry

import (
	"fmt"
	"maps"
	"slices"

	ir "github.com/parable-work/superschematic/ir"
)

// blockDecorator returns @block of @superschematic/db, only in DB schemas
// (#1348): the class is a block a RichText field may hold, and its fields
// the block's attributes. Apply reads the declaration; the loader's checks
// hold the class to what a document and a JSON Schema can carry.
func blockDecorator() DecoratorSpec {
	return DecoratorSpec{
		Name: "block", Packages: []string{pkgDB}, Target: TargetType,
		Kinds: []string{string(ir.SchemaKindDB)},
		Apply: func(n Node, args []any, _ Site) error {
			if n.Type.Block != nil {
				return fmt.Errorf("a class takes one @block")
			}
			def, err := blockOf(n.Type.Name, args)
			if err != nil {
				return err
			}
			n.Type.Block = def
			return nil
		},
	}
}

func blockOf(typeName string, args []any) (*ir.BlockDef, error) {
	const shape = `@block({ content: "none" }) or @block({ content: "blocks" })`
	if len(args) != 1 {
		return nil, fmt.Errorf("@block on %s takes one options object: %s", typeName, shape)
	}
	obj, ok := args[0].(map[string]any)
	if !ok {
		return nil, ArgErrorf(0, "@block on %s takes an options object: %s", typeName, shape)
	}
	for _, key := range slices.Sorted(maps.Keys(obj)) {
		if key != "content" {
			return nil, ArgErrorf(0, "@block on %s has no option %q: %s", typeName, key, shape)
		}
	}
	content, _ := obj["content"].(string)
	if content != ir.RichTextContentNone && content != ir.RichTextContentBlocks {
		return nil, ArgErrorf(0, `@block on %s: content is "none", a block that is whole in itself, or "blocks", one that holds any number of blocks; got %v. A block takes no other rule on what it holds: two edits, merged, could leave it broken`, typeName, obj["content"])
	}
	return &ir.BlockDef{Content: content}, nil
}
