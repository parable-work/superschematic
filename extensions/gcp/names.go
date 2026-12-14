package gcp

import (
	"fmt"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/stack/resname"
)

// kebab lowercases a name and joins its words with hyphens: Orders is
// orders, ShopAPIServer is shop-api-server, shop-api stays shop-api. It is
// ir.Kebab, the one spelling every platform names its resources by.
func kebab(name string) string { return ir.Kebab(name) }

// snake is kebab with underscores, for a Postgres database's name.
func snake(name string) string { return strings.ReplaceAll(kebab(name), "-", "_") }

// Derived names (D97). A name the target makes from a service's, a
// class's or the stack's name can be longer than the resource it names
// takes: a job's deployable, named after its API and its class, is the id
// of its service account, which holds 30 characters. Such a name is
// shortened rather than refused, to a prefix of it and a hash of the
// whole, so one name always shortens alike and two names shorten apart.
// A name that fits is never shortened, so what a deploy made before
// keeps its name. A shortened resource that takes labels keeps its
// deployable's whole name in nameLabel.
const (
	// accountIDMax is how many characters a service account's id holds,
	// the fewest of the names a workload's deployable makes.
	accountIDMax = 30

	// postgresIdentifierMax is how many bytes a Postgres identifier holds
	// (NAMEDATALEN - 1), limiting database names and IAM database users.
	postgresIdentifierMax = 63

	// nameLabel is the label that holds a shortened resource's
	// deployable, and labelMax how many characters a label's value holds.
	nameLabel = "superschematic-deployable"
	labelMax  = 63
)

// labelValue is name as a label's value: each character a label does not
// take made a hyphen, shortened to labelMax.
func labelValue(name string) string {
	b := []byte(name)
	for i, c := range b {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' && c != '_' {
			b[i] = '-'
		}
	}
	return resname.Shorten(string(b), labelMax, "-")
}

// nameLabels are the labels of a resource named after deployable d: its
// whole name in nameLabel when the resource's name was shortened, and
// none when it fits, so such a resource is as a deploy made it before.
func nameLabels(d ir.ResolvedDeployable, short bool) map[string]any {
	if !short {
		return nil
	}
	return map[string]any{nameLabel: labelValue(kebab(d.Name))}
}

// checkLength refuses a name a GCP resource cannot take: shorter than min
// or longer than max characters, or under a parameter longer than leaves
// room for one character of the value. rename is what names it anew, which
// the refusal tells the engineer to change: `the deployable`, or for a
// job, whose name its API and class make (D52), `the job's class or its
// API`. A long name the target derives reaches it shortened (fit, D97),
// so it refuses a long one only when the author gave it, or when a
// parameter's name leaves too little of it to shorten.
func checkLength(what string, name any, min, max int, rename string) error {
	n, refs := resname.LiteralLength(name)
	switch {
	case !refs && n < min:
		return fmt.Errorf("%s %q is %d characters, and GCP needs at least %d; give %s a longer name", what, name, n, min, rename)
	case !refs && n > max:
		return fmt.Errorf("%s %q is %d characters, and GCP allows %d; give %s a shorter name", what, name, n, max, rename)
	case refs && n >= max:
		return fmt.Errorf("%s is %d characters before its parameter values, and GCP allows %d in all; give %s a shorter name", what, n, max, rename)
	}
	return nil
}

// describeName formats a literal or parameterized name for error messages.
func describeName(name any) string {
	switch name := name.(type) {
	case string:
		return name
	case ir.Parameter:
		return "<" + string(name) + ">"
	case ir.Concat:
		var b strings.Builder
		for _, part := range name {
			b.WriteString(describeName(part))
		}
		return b.String()
	default:
		return fmt.Sprint(name)
	}
}

// checkPostgresUser refuses an IAM database user (`<account>@<project>.iam`)
// that exceeds Postgres's 63-byte identifier limit (postgresIdentifierMax,
// D97): a 30-character service account in a 30-character project reaches 65
// bytes. Under a parameterized environment it requires resname.ParameterRoom bytes
// of room for parameter values so each member's user fits within 63 bytes.
func checkPostgresUser(what string, user, account any, project, rename string) error {
	n, refs := resname.LiteralLength(user)
	switch {
	case !refs && n > postgresIdentifierMax:
		return fmt.Errorf("%s %q (service account %q in project %q) is %d bytes, and Postgres allows at most %d; give %s or the GCP project a shorter name",
			what, user, describeName(account), project, n, postgresIdentifierMax, rename)
	case refs && n >= postgresIdentifierMax:
		return fmt.Errorf("%s (service account %q in project %q) is %d bytes before its parameter values, and Postgres allows at most %d; give %s or the GCP project a shorter name",
			what, describeName(account), project, n, postgresIdentifierMax, rename)
	case refs && n+resname.ParameterRoom > postgresIdentifierMax:
		return fmt.Errorf("%s (service account %q in project %q) is %d bytes before its parameter values, leaving fewer than %d bytes of room for them, and Postgres allows at most %d; give %s or the GCP project a shorter name",
			what, describeName(account), project, n, resname.ParameterRoom, postgresIdentifierMax, rename)
	}
	return nil
}

// renameOf is what names a deployable anew, for checkLength: a job's name
// is its API's and its class's (ir.JobDeployableName), as a worker's is
// (ir.WorkerDeployableName, D53), a deriver's (ir.DeriverDeployableName,
// D74) and an app's (ir.AppDeployableName, D78), every other deployable's
// its own.
func renameOf(d ir.ResolvedDeployable) string {
	switch d.Kind {
	case ir.DeployableJob:
		return "the job's class or its API"
	case ir.DeployableWorker:
		return "the worker's class or its API"
	case ir.DeployableDeriver:
		return "the deriver's class or its API"
	case ir.DeployableApp:
		return "the app's class or its API"
	}
	return "the deployable"
}
