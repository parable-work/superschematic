// @fixture/schema-alias stands in for the package a distribution's schemas
// import the core's wrappers and decorators from under its own name. It
// declares nothing: each name it exports is the core's, so the loader reads
// it as the core's. A naming file lists it in [package_aliases].
export * from "@superschematic/schema";
