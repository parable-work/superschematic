package tsreader

// OnlyRequireMembers reports whether an apparent require call is a method
// declaration or signature. A bare reference anywhere in the file can be
// a loader, even inside a method body. Reject it and any parse error.
func OnlyRequireMembers(filename, text string) bool {
	file, diags, err := parseOne(filename, text)
	if err != nil || len(diags) > 0 || file.Text() != text {
		return false
	}
	seen := false
	var ambiguous func(*astNode) bool
	ambiguous = func(node *astNode) bool {
		if node.Kind == kindIdentifier && node.Text() == "require" {
			parent := node.Parent
			if parent == nil || parent.Name() != node {
				return true
			}
			switch {
			case parent.Kind == kindMethodDeclaration, parent.Parent != nil && parent.Parent.Kind == kindInterfaceDeclaration:
				seen = true
			case parent.Kind == kindParameter, parent.Kind == kindPropertyAccessExpression:
				// A parameter name or the member in obj.require is not a load.
			default:
				return true
			}
		}
		return node.ForEachChild(ambiguous)
	}
	return !file.ForEachChild(ambiguous) && seen
}
