package db

import (
	"bytes"
	"context"
	"encoding/json"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/duckdb/duckdb-go/v2"
)

func setupTestDB(t *testing.T) *DB {
	t.Helper()
	db, err := New()
	if err != nil {
		t.Fatalf("failed to create DB: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// createTestParquet creates a small parquet file via DuckDB and returns the path.
func createTestParquet(t *testing.T, db *DB) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "test.parquet")

	_, err := db.conn.Exec(`
		COPY (
			SELECT 1 AS id, 'alice' AS name, 30 AS age
			UNION ALL
			SELECT 2, 'bob', 25
			UNION ALL
			SELECT 3, NULL, 40
		) TO '` + path + `' (FORMAT PARQUET)
	`)
	if err != nil {
		t.Fatalf("failed to create test parquet: %v", err)
	}
	return path
}

func TestNew(t *testing.T) {
	db := setupTestDB(t)
	if db == nil {
		t.Fatal("expected non-nil DB")
	}
}

func TestDuckDBVersionMatchesPin(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "packaging", "duckdb.json"))
	if err != nil {
		t.Fatal(err)
	}
	var lock struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(data, &lock); err != nil {
		t.Fatal(err)
	}
	db := setupTestDB(t)
	var got string
	if err := db.conn.QueryRow("SELECT version()").Scan(&got); err != nil {
		t.Fatal(err)
	}
	if want := "v" + lock.Version; got != want {
		t.Fatalf("DuckDB version() = %q, want %q (from packaging/duckdb.json)", got, want)
	}
}

func TestSchema(t *testing.T) {
	db := setupTestDB(t)
	path := createTestParquet(t, db)

	cols, err := db.Schema(path)
	if err != nil {
		t.Fatalf("Schema() error: %v", err)
	}

	if len(cols) != 3 {
		t.Fatalf("expected 3 columns, got %d", len(cols))
	}

	expected := []struct {
		name     string
		dataType string
	}{
		{"id", "INTEGER"},
		{"name", "VARCHAR"},
		{"age", "INTEGER"},
	}

	for i, e := range expected {
		if cols[i].Name != e.name {
			t.Errorf("col[%d].Name = %q, want %q", i, cols[i].Name, e.name)
		}
		if cols[i].DataType != e.dataType {
			t.Errorf("col[%d].DataType = %q, want %q", i, cols[i].DataType, e.dataType)
		}
	}
}

func TestQuery(t *testing.T) {
	db := setupTestDB(t)
	path := createTestParquet(t, db)

	result, err := db.Query(context.Background(), DefaultQuery(path), 0, 100)
	if err != nil {
		t.Fatalf("Query() error: %v", err)
	}

	if result.Total != 3 {
		t.Errorf("Total = %d, want 3", result.Total)
	}
	if len(result.Rows) != 3 {
		t.Errorf("len(Rows) = %d, want 3", len(result.Rows))
	}
	if len(result.Columns) != 3 {
		t.Errorf("len(Columns) = %d, want 3", len(result.Columns))
	}

	// Check first row
	if result.Rows[0][0] != "1" {
		t.Errorf("row[0][0] = %q, want \"1\"", result.Rows[0][0])
	}
	if result.Rows[0][1] != "alice" {
		t.Errorf("row[0][1] = %q, want \"alice\"", result.Rows[0][1])
	}
}

func TestQueryPagination(t *testing.T) {
	db := setupTestDB(t)
	path := createTestParquet(t, db)

	// Page size 2, offset 0
	result, err := db.Query(context.Background(), DefaultQuery(path), 0, 2)
	if err != nil {
		t.Fatalf("Query() error: %v", err)
	}
	if result.Total != 3 {
		t.Errorf("Total = %d, want 3", result.Total)
	}
	if len(result.Rows) != 2 {
		t.Errorf("len(Rows) = %d, want 2", len(result.Rows))
	}

	// Page size 2, offset 2
	result, err = db.Query(context.Background(), DefaultQuery(path), 2, 2)
	if err != nil {
		t.Fatalf("Query() error: %v", err)
	}
	if len(result.Rows) != 1 {
		t.Errorf("len(Rows) = %d, want 1", len(result.Rows))
	}
}

func TestQueryCustomSQL(t *testing.T) {
	db := setupTestDB(t)
	path := createTestParquet(t, db)

	sql := "SELECT name, age FROM '" + path + "' WHERE age > 26"
	result, err := db.Query(context.Background(), sql, 0, 100)
	if err != nil {
		t.Fatalf("Query() error: %v", err)
	}

	if result.Total != 2 {
		t.Errorf("Total = %d, want 2", result.Total)
	}
	if len(result.Columns) != 2 {
		t.Errorf("len(Columns) = %d, want 2", len(result.Columns))
	}
}

func TestQueryBadSQL(t *testing.T) {
	db := setupTestDB(t)

	_, err := db.Query(context.Background(), "SELECT * FROM nonexistent_table", 0, 100)
	if err == nil {
		t.Error("expected error for bad SQL, got nil")
	}
}

func TestMetadata(t *testing.T) {
	db := setupTestDB(t)
	path := createTestParquet(t, db)

	meta, err := db.Metadata(path)
	if err != nil {
		t.Fatalf("Metadata() error: %v", err)
	}
	if len(meta) == 0 {
		t.Error("expected non-empty metadata")
	}
	// Exercise real Parquet metadata, including the nested metadata fields
	// that newer engines expose, rather than accepting a partially scanned row.
	for key, want := range map[string]string{
		"file_name":      path,
		"path_in_schema": "id",
		"num_values":     "3",
	} {
		if got := meta[key]; got != want {
			t.Errorf("metadata[%q] = %q, want %q", key, got, want)
		}
	}
}

func TestMetadataFileNotFound(t *testing.T) {
	db := setupTestDB(t)
	if _, err := db.Metadata(filepath.Join(t.TempDir(), "missing.parquet")); err == nil {
		t.Fatal("expected missing Parquet file to return an error")
	}
}

func TestVariantQueryErrorAndRecovery(t *testing.T) {
	db := setupTestDB(t)
	result, err := db.Query(context.Background(), `SELECT 42::VARIANT AS value`, 0, 10)
	if err == nil || !strings.Contains(err.Error(), "cast VARIANT output columns to VARCHAR") {
		t.Fatalf("expected actionable VARIANT error, got result=%v err=%v", result, err)
	}
	if result != nil {
		t.Fatal("failed scan must not return a partial result")
	}
	// The failed scan must release the single connection. An explicit cast
	// provides a usable display value without silently rewriting user SQL.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result, err = db.Query(ctx, `SELECT (42::VARIANT)::VARCHAR AS value`, 0, 10)
	if err != nil {
		t.Fatalf("query after unsupported type: %v", err)
	}
	if result.Total != 1 || len(result.Rows) != 1 || result.Rows[0][0] != "42" {
		t.Fatalf("unexpected cast result: %+v", result)
	}
}

func TestLegacyDuckDBReadOnlyFileUnchanged(t *testing.T) {
	// Copy the shipped fixture: never attempt writes against the source file.
	original, err := os.ReadFile(filepath.Join("..", "..", "testdata", "test.duckdb"))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "legacy.duckdb")
	if err := os.WriteFile(path, original, 0600); err != nil {
		t.Fatal(err)
	}
	db, err := OpenDB(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	for _, query := range []string{
		"UPDATE users SET name = 'changed'",
		"DELETE FROM users",
		"CREATE TABLE unexpected (id INTEGER)",
	} {
		// Execute directly, so pagination/parser rejection cannot mask a
		// missing engine-level read-only constraint.
		if _, err := db.conn.Exec(query); err == nil {
			t.Errorf("read-only connection accepted %s", query)
		}
	}
	result, err := db.Query(context.Background(), "SELECT * FROM users", 0, 10)
	if err != nil || result == nil || result.Total != 3 {
		t.Fatalf("legacy file read after rejected writes: result=%+v err=%v", result, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(original, after) {
		t.Fatal("read-only access changed the legacy database bytes")
	}
}

func TestSchemaFileNotFound(t *testing.T) {
	db := setupTestDB(t)
	_, err := db.Schema("/nonexistent/file.parquet")
	if err == nil {
		t.Error("expected error for nonexistent file, got nil")
	}
}

func TestDefaultQuery(t *testing.T) {
	q := DefaultQuery("/tmp/test.parquet")
	if q != "SELECT * FROM '/tmp/test.parquet'" {
		t.Errorf("DefaultQuery = %q, unexpected", q)
	}
}

func TestFormatValue(t *testing.T) {
	tests := []struct {
		name string
		in   any
		want string
	}{
		{"uuid bytes", []byte{0x69, 0xb8, 0x4c, 0xa5, 0x93, 0x2b, 0x48, 0xa5, 0x85, 0xa2, 0xf5, 0x62, 0xad, 0xbf, 0xe3, 0x73}, "69b84ca5-932b-48a5-85a2-f562adbfe373"},
		{"zero uuid", make([]byte, 16), "00000000-0000-0000-0000-000000000000"},
		{"text bytes", []byte("hello"), "hello"},
		{"empty bytes", []byte{}, ""},
		{"int", 42, "42"},
		{"string", "foo", "foo"},
		{"nil", nil, ""},
		{"decimal", duckdb.Decimal{Width: 18, Scale: 2, Value: big.NewInt(123456)}, "1234.56"},
		{"decimal zero", duckdb.Decimal{Width: 10, Scale: 4, Value: big.NewInt(0)}, "0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := formatValue(tt.in)
			if got != tt.want {
				t.Errorf("formatValue(%v) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestQueryUUID(t *testing.T) {
	db := setupTestDB(t)

	result, err := db.Query(context.Background(), "SELECT uuid() AS id", 0, 1)
	if err != nil {
		t.Fatalf("Query() error: %v", err)
	}
	if len(result.Rows) != 1 {
		t.Fatalf("expected 1 row, got %d", len(result.Rows))
	}

	id := result.Rows[0][0]
	// UUID format: xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx (36 chars)
	if len(id) != 36 || id[8] != '-' || id[13] != '-' || id[18] != '-' || id[23] != '-' {
		t.Errorf("expected UUID format, got %q", id)
	}
}

func TestQueryDecimal(t *testing.T) {
	db := setupTestDB(t)

	result, err := db.Query(context.Background(), "SELECT 123.45::DECIMAL(10,2) AS price", 0, 1)
	if err != nil {
		t.Fatalf("Query() error: %v", err)
	}
	if len(result.Rows) != 1 {
		t.Fatalf("expected 1 row, got %d", len(result.Rows))
	}

	got := result.Rows[0][0]
	if got != "123.45" {
		t.Errorf("expected \"123.45\", got %q", got)
	}
}

func TestSchemaNotParquet(t *testing.T) {
	db := setupTestDB(t)

	// Create a non-parquet file
	dir := t.TempDir()
	path := filepath.Join(dir, "notparquet.txt")
	os.WriteFile(path, []byte("hello world"), 0644)

	_, err := db.Schema(path)
	if err == nil {
		t.Error("expected error for non-parquet file, got nil")
	}
}
