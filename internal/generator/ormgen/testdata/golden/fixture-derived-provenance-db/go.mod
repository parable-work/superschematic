module example.com/schemas/orm/fixture-derived-provenance-db

go 1.27.3

require (
	example.com/schemas/types/go/fixture-derived-provenance-db v0.0.0-00010101000000-000000000000
	github.com/jackc/pgx/v5 v5.11.0
	github.com/parable-work/superscalar/go v1.0.0
	github.com/parable-work/superschematic/ir v0.0.0-00010101000000-000000000000
	github.com/parable-work/superschematic/runtime/schema/go v0.0.0-00010101000000-000000000000
	github.com/parable-work/superschematic/runtime/rules/go v0.0.0-00010101000000-000000000000
)

require (
	github.com/jackc/pgpassfile v1.0.0 // indirect
	github.com/jackc/pgservicefile v0.0.0-20240606120523-5a60cdf6a761 // indirect
	github.com/jackc/puddle/v2 v2.2.2 // indirect
	golang.org/x/sync v0.17.0 // indirect
	golang.org/x/text v0.29.0 // indirect
)

replace example.com/schemas/types/go/fixture-derived-provenance-db => ../../types/go/fixture-derived-provenance-db
