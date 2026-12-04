package typegen

import (
	"fmt"
	"os"
	"path/filepath"
)

// EnumsPackageDir is the directory of a types module that holds the
// schema's own enums with go.enums_package = "on". Its package, enums,
// imports the standard library and the scalar library's validation package,
// which has no cgo, so a Go program that needs only the enums links no
// scalar archive. The types package declares each enum and each member as
// an alias of the package's.
const EnumsPackageDir = "enums"

// enumsPackageAlias is the name enums.go of the types package imports the
// enums package under. resolveImports gives it to no dependency module.
const enumsPackageAlias = "localenums"

// enumsPackageFile is the enums package's one file, relative to the module.
var enumsPackageFile = filepath.Join(EnumsPackageDir, "enums.go")

// WritesEnumsPackage reports whether the module has an enums package:
// go.enums_package is "on" and the schema declares an enum of its own.
func (o *ModuleOutput) WritesEnumsPackage() bool {
	return o.Naming.Go.WritesEnumsPackage() && len(o.Enums) > 0
}

// EnumsPackagePath is the import path of the module's enums package.
func (o *ModuleOutput) EnumsPackagePath() string {
	return o.ModulePath + "/" + EnumsPackageDir
}

// EnumsFile is what enums.tmpl renders: one Go file of enums. It is the
// types package's enums.go, and the enums package's with
// go.enums_package = "on".
type EnumsFile struct {
	PackageName string

	// PackageComment is the package's comment, each line a // line. Only
	// the enums package has one.
	PackageComment string

	// Validation is the package the file aliases ValidationError from. It
	// is nil when the file needs no alias: it declares no enum, or
	// scalars.go of the same package declares the alias.
	Validation *ValidationImport

	// Imports are the packages the aliases name.
	Imports []ModuleImport

	// Aliases are the enums the file declares as aliases of another
	// package's, each with its members: a dependency's enums, then, in
	// the types package of a module with an enums package, the schema's
	// own.
	Aliases []ImportedEnumInfo

	// Enums are the enums the file declares in full, with their methods.
	Enums []EnumInfo

	// LenientJSON writes no UnmarshalJSON for the enums, so encoding/json
	// decodes each as the string it is (go.enum_json = "lenient").
	LenientJSON bool

	// EmptyIsUnset makes each enum's UnmarshalJSON read "" as the unset
	// value, which a required enum field writes with
	// go.required_enum_omitzero = "off".
	EmptyIsUnset bool
}

// enumDecoding sets the file's enum decoding from the [go] table.
func (o *ModuleOutput) enumDecoding(file EnumsFile) EnumsFile {
	file.LenientJSON = o.Naming.Go.DecodesEnumsLeniently()
	file.EmptyIsUnset = !o.Naming.Go.OmitsUnsetRequiredEnums()
	return file
}

// ValidationImport is the import a file aliases ValidationError from.
type ValidationImport struct {
	// Alias is the import's name in the import declaration, empty for the
	// package's own.
	Alias string
	Path  string
	// Package is the name the file reaches the package by.
	Package string
}

// scalarsValidation is the scalar library's binding, which the types
// package imports as scalars.
func (o *ModuleOutput) scalarsValidation() *ValidationImport {
	return &ValidationImport{Alias: "scalars", Path: o.Naming.ScalarGoModule, Package: "scalars"}
}

// packageValidation is the scalar library's validation package, which has
// no cgo.
func (o *ModuleOutput) packageValidation() *ValidationImport {
	return &ValidationImport{Path: o.Naming.ScalarGoValidationPackage(), Package: "validation"}
}

// enumsFile is enums.go of the types package. Without an enums package it
// declares the schema's enums in full. With one it aliases them, and takes
// ValidationError from the validation package, so a types package with no
// scalars.go imports no cgo package for its enums either.
func (o *ModuleOutput) enumsFile() EnumsFile {
	file := EnumsFile{
		PackageName: o.PackageName,
		Imports:     o.EnumImports(),
		Aliases:     o.ImportedEnums,
		Enums:       o.Enums,
	}
	if len(o.Enums) > 0 && !o.WritesScalars() {
		file.Validation = o.scalarsValidation()
	}
	file = o.enumDecoding(file)
	if !o.WritesEnumsPackage() {
		return file
	}
	if file.Validation != nil {
		file.Validation = o.packageValidation()
	}
	file.Imports = append([]ModuleImport{{Alias: enumsPackageAlias, Path: o.EnumsPackagePath()}}, file.Imports...)
	file.Aliases = append([]ImportedEnumInfo(nil), o.ImportedEnums...)
	for _, enum := range o.Enums {
		file.Aliases = append(file.Aliases, ImportedEnumInfo{Name: enum.Name, Doc: enum.Doc, ImportAlias: enumsPackageAlias, Values: enum.Values})
	}
	file.Enums = nil
	return file
}

// enumsPackage is enums.go of the enums package: the schema's own enums in
// full. An enum the schema imports stays an alias in the types package,
// which reaches the dependency's enums package through the dependency's
// types package.
func (o *ModuleOutput) enumsPackage() EnumsFile {
	comment := fmt.Sprintf(`// Package enums holds the enums of the %s schema.
// It imports no cgo package, so a program that needs only these enums
// links no scalar archive. The types package of the module declares the
// same names as aliases.`, o.SchemaName)
	return o.enumDecoding(EnumsFile{
		PackageName:    EnumsPackageDir,
		PackageComment: comment,
		Validation:     o.packageValidation(),
		Enums:          o.Enums,
	})
}

// removeEmptyEnumsPackage removes the enums package's directory when the
// module no longer writes the package and nothing else is left in it.
func removeEmptyEnumsPackage(outputDir string) error {
	dir := filepath.Join(outputDir, EnumsPackageDir)
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) > 0 {
		return nil
	}
	if err := os.Remove(dir); err != nil {
		return fmt.Errorf("failed to remove the empty %s: %w", EnumsPackageDir, err)
	}
	return nil
}
