package tsreader

import "testing"

func TestOperationDecoratorPrecedence(t *testing.T) {
	api := func(name string) decoratorRef {
		return decoratorRef{id: symbolIdentity{pkg: "@superschematic/api", name: name}}
	}
	other := decoratorRef{id: symbolIdentity{pkg: "elsewhere", name: "behaviorOperations"}}
	if got := operationsDecorator([]decoratorRef{other, api("auth")}); got != nil {
		t.Fatalf("unexpected decorator %s", got.id.name)
	}
	for _, tc := range []struct {
		names []string
		want  string
	}{
		{[]string{"importer", "graphOperations", "rowFeatureOperations"}, "graphOperations"},
		{[]string{"invitationOperations", "shareLinkOperations"}, "invitationOperations"},
		{[]string{"shareLinkOperations", "invitationOperations"}, "shareLinkOperations"},
	} {
		list := []decoratorRef{other}
		for _, name := range tc.names {
			list = append(list, api(name))
		}
		if got := operationsDecorator(list); got == nil || got.id.name != tc.want {
			t.Errorf("decorators %v selected %v, want %s", tc.names, got, tc.want)
		}
	}
}
