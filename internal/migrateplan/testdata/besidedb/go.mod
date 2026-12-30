// A module of its own, so the database drivers stay out of the compiler's
// module graph. The migrateplan package's tests build it and run it: it
// applies the plans they make with the migration runner, and runs SQL
// between them (#1325).
module example.com/superschematic/besidedb

go 1.27.3

replace github.com/parable-work/superschematic/runtime/migrate/go => ../../../../runtime/migrate/go

require (
	github.com/jackc/pgx/v5 v5.11.0
	github.com/parable-work/superschematic/runtime/migrate/go v0.0.0-00010101000000-000000000000
)

require (
	github.com/dustin/go-humanize v1.0.1 // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/jackc/pgpassfile v1.0.0 // indirect
	github.com/jackc/pgservicefile v0.0.0-20240606120523-5a60cdf6a761 // indirect
	github.com/mattn/go-isatty v0.0.24 // indirect
	github.com/ncruces/go-strftime v1.0.0 // indirect
	github.com/remyoudompheng/bigfft v0.0.0-20230129092748-24d4a6f8daec // indirect
	golang.org/x/sys v0.50.0 // indirect
	golang.org/x/text v0.44.0 // indirect
	modernc.org/libc v1.77.1 // indirect
	modernc.org/mathutil v1.7.1 // indirect
	modernc.org/memory v1.12.1 // indirect
	modernc.org/sqlite v1.60.1 // indirect
)
