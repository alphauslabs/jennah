// Package postgres implements dsstore.Backend over PostgreSQL 16+ with pgvector.
package postgres

import (
	"fmt"
	"strings"

	"github.com/alphauslabs/jennah/pkg/dsstore"
)

// ControlPlaneDDL defines the dataset directory and schema catalog tables in
// PostgreSQL. Every statement is idempotent (IF NOT EXISTS).
var ControlPlaneDDL = []string{
	`CREATE TABLE IF NOT EXISTS dataset_directory (
		enterprise_id TEXT        NOT NULL,
		dataset_id    TEXT        NOT NULL,
		display_name  TEXT,
		location      TEXT        NOT NULL,
		database      TEXT        NOT NULL,
		status        TEXT        NOT NULL,
		status_detail TEXT,
		created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
		updated_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
		deleted_at    TIMESTAMPTZ,
		PRIMARY KEY (enterprise_id, dataset_id)
	)`,

	`CREATE TABLE IF NOT EXISTS dataset_tables (
		enterprise_id TEXT        NOT NULL,
		dataset_id    TEXT        NOT NULL,
		logical_name  TEXT        NOT NULL,
		physical_name TEXT        NOT NULL,
		primary_key   TEXT[],
		status        TEXT        NOT NULL,
		status_detail TEXT,
		created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
		updated_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
		deleted_at    TIMESTAMPTZ,
		PRIMARY KEY (enterprise_id, dataset_id, logical_name)
	)`,

	`CREATE TABLE IF NOT EXISTS dataset_columns (
		enterprise_id TEXT        NOT NULL,
		dataset_id    TEXT        NOT NULL,
		logical_name  TEXT        NOT NULL,
		column_name   TEXT        NOT NULL,
		physical_name TEXT        NOT NULL,
		column_type   TEXT        NOT NULL,
		nullable      BOOLEAN     NOT NULL,
		managed       BOOLEAN     NOT NULL,
		vector_dims   BIGINT,
		source_column TEXT,
		embedding_gen TEXT,
		created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
		deleted_at    TIMESTAMPTZ,
		PRIMARY KEY (enterprise_id, dataset_id, logical_name, column_name),
		FOREIGN KEY (enterprise_id, dataset_id, logical_name)
			REFERENCES dataset_tables (enterprise_id, dataset_id, logical_name)
			ON DELETE CASCADE
	)`,

	`CREATE TABLE IF NOT EXISTS dataset_indexes (
		enterprise_id TEXT        NOT NULL,
		dataset_id    TEXT        NOT NULL,
		logical_name  TEXT        NOT NULL,
		index_name    TEXT        NOT NULL,
		physical_name TEXT        NOT NULL,
		columns       TEXT[],
		is_unique     BOOLEAN     NOT NULL,
		status        TEXT        NOT NULL,
		created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
		deleted_at    TIMESTAMPTZ,
		PRIMARY KEY (enterprise_id, dataset_id, logical_name, index_name),
		FOREIGN KEY (enterprise_id, dataset_id, logical_name)
			REFERENCES dataset_tables (enterprise_id, dataset_id, logical_name)
			ON DELETE CASCADE
	)`,
}

// DataPlaneDDL defines the platform-owned data-plane tables for dataset commit
// idempotency keys and row-retention policy tracking in PostgreSQL.
var DataPlaneDDL = []string{
	`CREATE EXTENSION IF NOT EXISTS vector WITH SCHEMA public`,

	`CREATE TABLE IF NOT EXISTS dataset_commit_keys (
		enterprise_id    TEXT        NOT NULL,
		dataset_id       TEXT        NOT NULL,
		idempotency_key  TEXT        NOT NULL,
		fingerprint      TEXT        NOT NULL,
		commit_timestamp TIMESTAMPTZ NOT NULL DEFAULT now(),
		receipt          JSONB,
		PRIMARY KEY (enterprise_id, dataset_id, idempotency_key)
	)`,

	`CREATE INDEX IF NOT EXISTS idx_dataset_commit_keys_ts
		ON dataset_commit_keys (commit_timestamp)`,

	`CREATE TABLE IF NOT EXISTS dataset_table_retentions (
		physical_table   TEXT        NOT NULL,
		retention_column TEXT        NOT NULL,
		retention_days   INTEGER     NOT NULL,
		updated_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
		PRIMARY KEY (physical_table)
	)`,
}

// pgIdentKey returns the PostgreSQL catalog key for an identifier, respecting
// PostgreSQL's 63-byte NAMEDATALEN truncation limit.
func pgIdentKey(ident string) string {
	if len(ident) > 63 {
		return ident[:63]
	}
	return ident
}

// quotePGIdent renders a validated physical column identifier for PostgreSQL
// SQL/DDL text. All inputs pass ValidateLogicalName (^[a-z][a-z0-9_]*$).
func quotePGIdent(physical string) string {
	return `"` + physical + `"`
}

func pgColumnType(c dsstore.ColumnDecl) (string, bool) {
	switch c.Type {
	case dsstore.TypeString:
		return "TEXT", true
	case dsstore.TypeInt64:
		return "BIGINT", true
	case dsstore.TypeFloat64:
		return "DOUBLE PRECISION", true
	case dsstore.TypeBool:
		return "BOOLEAN", true
	case dsstore.TypeTimestamp:
		return "TIMESTAMPTZ", true
	case dsstore.TypeDate:
		return "DATE", true
	case dsstore.TypeBytes:
		return "BYTEA", true
	case dsstore.TypeJSON:
		return "JSONB", true
	case dsstore.TypeVector:
		if c.VectorDims <= 0 {
			return "", false
		}
		return fmt.Sprintf("vector(%d)", c.VectorDims), true
	default:
		return "", false
	}
}

func pgKeyColumns(logical []string) []string {
	out := make([]string, 0, len(logical))
	for _, c := range logical {
		out = append(out, quotePGIdent(dsstore.PhysicalColumnName(c)))
	}
	return out
}

func createTableDDL(physical string, d *dsstore.TableDecl, managed []dsstore.ColumnDecl) string {
	var b strings.Builder
	fmt.Fprintf(&b, "CREATE TABLE IF NOT EXISTS %s (\n", physical)
	b.WriteString("\tenterprise_id TEXT NOT NULL,\n")
	b.WriteString("\tdataset_id TEXT NOT NULL,\n")
	for _, c := range append(append([]dsstore.ColumnDecl{}, d.Columns...), managed...) {
		t, _ := pgColumnType(c)
		null := ""
		if !c.Nullable {
			null = " NOT NULL"
		}
		fmt.Fprintf(&b, "\t%s %s%s,\n", quotePGIdent(dsstore.PhysicalColumnName(c.Name)), t, null)
	}
	key := append([]string{"enterprise_id", "dataset_id"}, pgKeyColumns(d.PrimaryKey)...)
	fmt.Fprintf(&b, "\tPRIMARY KEY (%s)\n)", strings.Join(key, ", "))
	return b.String()
}

func addColumnDDL(physical string, c dsstore.ColumnDecl) string {
	t, _ := pgColumnType(c)
	null := ""
	if !c.Nullable {
		null = " NOT NULL"
	}
	return fmt.Sprintf("ALTER TABLE %s ADD COLUMN IF NOT EXISTS %s %s%s", physical, quotePGIdent(dsstore.PhysicalColumnName(c.Name)), t, null)
}

func createIndexDDL(physicalIndex, physicalTable string, ix dsstore.IndexDecl) string {
	unique := ""
	if ix.Unique {
		unique = "UNIQUE "
	}
	cols := append([]string{"enterprise_id", "dataset_id"}, pgKeyColumns(ix.Columns)...)
	return fmt.Sprintf("CREATE %sINDEX IF NOT EXISTS %s ON %s (%s)", unique, physicalIndex, physicalTable, strings.Join(cols, ", "))
}

func dropIndexDDL(physicalIndex string) string {
	return "DROP INDEX IF EXISTS " + physicalIndex
}

func dropTableDDL(physical string) string {
	return "DROP TABLE IF EXISTS " + physical
}
