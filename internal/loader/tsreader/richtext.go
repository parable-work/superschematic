package tsreader

import (
	ir "github.com/parable-work/superschematic/ir"
)

// richTextUsage is how RichText is written, for its errors (#1348).
const richTextUsage = `RichText takes a type literal of its options: RichText, or RichText<{ blocks: [InvoiceCard] }>, where each block is a @block class`

// richTextFromTypeArgs reads RichText<{ blocks }> (#1348): a field that
// holds a document. The options are read from the written literal, as
// FileUpload's constraints are, since blocks names classes. A block of
// another service, which an API's own type may list, is an import, as a
// field of the type would be.
func (w *walker) richTextFromTypeArgs(node *astNode, args *astNodeList) (*typeInfo, *SchemaError) {
	def := &ir.RichTextDef{}
	info := &typeInfo{ref: ir.TypeRef{Name: ir.RichTextScalarName}, isScalar: true, richText: def}
	if _, ok := w.schema.Scalars[ir.RichTextScalarName]; !ok {
		w.schema.Scalars[ir.RichTextScalarName] = &ir.ScalarDef{
			Name:              ir.RichTextScalarName,
			LanguagePrimitive: ir.LanguageString,
			TypeMappings:      w.scalarTypeMappings(ir.RichTextScalarName),
		}
	}
	if args == nil || len(args.Nodes) == 0 {
		return info, nil
	}
	if len(args.Nodes) != 1 {
		return nil, errorAtNode(node, "%s", richTextUsage)
	}
	members, serr := w.fileConfigMembers(args.Nodes[0], richTextUsage)
	if serr != nil {
		return nil, serr
	}
	for _, member := range members {
		if member.key != "blocks" {
			return nil, errorAtNode(member.node, "RichText has no option %q; it takes blocks", member.key)
		}
		tuple := member.value
		for tuple.Kind == kindTypeOperator || tuple.Kind == kindParenthesizedType {
			if tuple.Kind == kindTypeOperator {
				tuple = tuple.AsTypeOperatorNode().Type
			} else {
				tuple = tuple.AsParenthesizedTypeNode().Type
			}
		}
		if tuple.Kind != kindTupleType {
			return nil, errorAtNode(member.node, "RichText blocks is a tuple of @block classes: [InvoiceCard]")
		}
		for _, element := range tuple.Elements() {
			if element.Kind != kindTypeReference {
				return nil, errorAtNode(element, "RichText blocks is a tuple of @block classes: [InvoiceCard]")
			}
			block, serr := w.resolveTypeNode(element)
			if serr != nil {
				return nil, serr
			}
			if !block.isObject || block.ref.IsArray || block.ref.IsMap || block.nullable || block.relation {
				return nil, errorAtNode(element, "RichText blocks is a tuple of @block classes: [InvoiceCard]")
			}
			w.recordReference(block)
			def.Blocks = append(def.Blocks, block.ref.Name)
		}
	}
	return info, nil
}
