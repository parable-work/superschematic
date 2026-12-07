package sdkgen

// TypeIdentifier is the name the SDK and its types package give the schema
// type name in TypeScript: a dotted scalar's symbol, Identity.UUID's
// IdentityUUID, and any other name as it is. The form and record models
// (tsuigen, #699) import the types package's types and validators by it.
func TypeIdentifier(name string) string { return normalizeTSTypeIdentifier(name) }
