module github.com/parable-work/superschematic/runtime/schema/go

go 1.27.3

require (
	github.com/parable-work/superscalar/go v0.0.0-20261208153526-85b1fce5146e
	github.com/parable-work/superschematic/ir v0.0.0
	github.com/stretchr/testify v1.12.1
	go.yaml.in/yaml/v3 v3.0.5
)

require github.com/google/uuid v1.6.0 // indirect

replace github.com/parable-work/superschematic/ir => ../../../ir
