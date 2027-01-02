module example.com/acme/schemas/orm/fixture-version-graph-db

go 1.27.3

require (
	example.com/acme/schemas/types/go/fixture-version-graph-db v0.0.0-00010101000000-000000000000
	github.com/jackc/pgx/v5 v5.11.0
	example.com/acme/scalars v1.0.0
	example.com/acme/schema-ir v0.0.0-00010101000000-000000000000
	example.com/acme/versiongraph v0.0.0-00010101000000-000000000000
	example.com/acme/schema-runtime v0.0.0-00010101000000-000000000000
)

require (
	github.com/jackc/pgpassfile v1.0.0 // indirect
	github.com/jackc/pgservicefile v0.0.0-20240606120523-5a60cdf6a761 // indirect
	github.com/jackc/puddle/v2 v2.2.2 // indirect
	golang.org/x/sync v0.17.0 // indirect
	golang.org/x/text v0.29.0 // indirect
)

replace example.com/acme/schemas/types/go/fixture-version-graph-db => ../../types/go/fixture-version-graph-db

replace example.com/acme/scalars => ../../vendor/acme-scalars

replace example.com/acme/schema-ir => ../../vendor/acme-schema-ir

replace example.com/acme/versiongraph => ../../vendor/acme-versiongraph
