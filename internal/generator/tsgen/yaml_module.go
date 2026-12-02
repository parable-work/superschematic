package tsgen

// YAMLVersion is the release of the yaml package a types package depends
// on when it reads YAML through validators/yaml.ts
// (typescript.yaml_package = "yaml"). The reader's options are checked
// against js-yaml's load at this release.
const YAMLVersion = "2.9.1"
