// @fixture/own-rules stands in for a distribution's package that declared
// a wire rule itself before the core had it. Its writeNull is its own
// declaration, not the core's, whatever a naming file's [package_aliases]
// says of the package: the loader finds a decorator by the package that
// declares it.
export type { Nullable } from "@superschematic/schema";
export const writeNull: PropertyDecorator = () => {};
