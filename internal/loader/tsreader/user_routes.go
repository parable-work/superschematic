package tsreader

// identityRoutesDecorator returns the class's first @userSessions or
// @userAdministration decorator, or nil. The loader fills these empty
// route sets after the verifier checks their declarations (D50).
func identityRoutesDecorator(decorators []decoratorRef) *decoratorRef {
	for i := range decorators {
		if decorators[i].id.is("@superschematic/api", "userSessions") || decorators[i].id.is("@superschematic/api", "userAdministration") {
			return &decorators[i]
		}
	}
	return nil
}
