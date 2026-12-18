package sqlmigrations

import "embed"

// MigrationsFS holds all ordered SQL migration files under sql/migrations/.
//
//go:embed migrations/*.sql
var MigrationsFS embed.FS
