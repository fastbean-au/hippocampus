package db

import (
	"context"
	"maps"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The table in docs/consolidation.md, "What counts toward capacityBytes", is the one place a reader
// is told what the byte capacity target counts. It is a copy of two things in code: the tables
// usedBytesLiveRows sums (countedTables, which StorageFootprint reads the same set from) and the
// tables it leaves out. A table that joined the estimate without joining the page, or a new table
// nobody decided about, would leave the one answer to "what counts?" wrong while still looking
// complete - which is how the answer came to be spread over six sections, two of them contradicting
// the code (TODO-3 item 213).

// capacityRowPattern matches one row of that table: the table name in inline code, then whether it
// counts.
var capacityRowPattern = regexp.MustCompile("^\\|\\s*`([\\w.]+)`\\s*\\|\\s*([^|]*?)\\s*\\|")

// notCountedTables is every table the store keeps that the estimate deliberately leaves out.
var notCountedTables = []string{
	tombstonesTable,
	searchOutboxTable,
	callbackQueueTable,
	changeLogTable,
	significanceLevelsTable,
	instancesTable,
	schemaMigrationsTable,
	keyLedgerTable,
}

// TestCapacityDocsMatchTheCountedTables holds the documented table to the code in both directions,
// and on SQLite to every table the store really has.
func TestCapacityDocsMatchTheCountedTables(t *testing.T) {
	t.Parallel()

	documented := documentedCapacityRows(t)
	database := newTestDB(t)

	// The content index is counted wherever a store keeps one, so it is documented as counted
	// whether or not this particular test store does.
	counted := database.countedTables()
	if !slices.Contains(counted, contentSearchTable) {
		counted = append(counted, contentSearchTable)
	}

	want := map[string]string{"memories.external_bytes": "separate axis"}

	for _, table := range counted {
		want[table] = "counted"
	}

	for _, table := range notCountedTables {
		want[table] = "not counted"
	}

	for table, verdict := range want {
		if documented[table] != verdict {
			t.Errorf("docs/consolidation.md says '%s' is %q toward capacityBytes, want %q - update the "+
				"table in \"What counts toward capacityBytes\"", table, documented[table], verdict)
		}
	}

	for table := range documented {
		if _, known := want[table]; !known {
			t.Errorf("docs/consolidation.md lists '%s' in \"What counts toward capacityBytes\", which "+
				"is neither counted (countedTables) nor in notCountedTables", table)
		}
	}

	if testDialect(t) != driverSQLite {

		return
	}

	for _, table := range sqliteTables(t, database) {
		if _, known := want[table]; !known {
			t.Errorf("the store has a table '%s' that \"What counts toward capacityBytes\" does not "+
				"mention: decide whether it counts, then add it to countedTables or notCountedTables "+
				"and to the page", table)
		}
	}
}

// documentedCapacityRows reads the table, returning each documented name against its verdict.
func documentedCapacityRows(t *testing.T) map[string]string {
	t.Helper()

	rows := map[string]string{}

	for _, line := range docSection(t, "consolidation.md", "### What counts toward `capacityBytes`") {
		row := capacityRowPattern.FindStringSubmatch(line)
		if row == nil {
			continue
		}

		rows[row[1]] = row[2]
	}

	if len(rows) == 0 {
		t.Fatal("found no rows in docs/consolidation.md \"What counts toward capacityBytes\" - the " +
			"table's shape changed")
	}

	return rows
}

// sqliteTables lists the store's own tables, leaving out SQLite's internal ones, the content
// index's shadow tables (which are the index, and documented as it) and the key ledger's
// build table, which exists only while a migration is rebuilding the ledger.
func sqliteTables(t *testing.T, database *DB) []string {
	t.Helper()

	rows, err := database.query(context.Background(), `SELECT name FROM sqlite_master WHERE type = 'table'`)
	if err != nil {
		t.Fatalf("listing tables: %s", err)
	}

	defer func() { _ = rows.Close() }()

	tables := map[string]bool{}

	for rows.Next() {
		var name string

		if err := rows.Scan(&name); err != nil {
			t.Fatalf("reading a table name: %s", err)
		}

		switch {

		case strings.HasPrefix(name, "sqlite_"),
			strings.HasPrefix(name, contentSearchTable+"_"),
			name == keyLedgerBuildTable:
			continue

		}

		tables[name] = true
	}

	if err := rows.Err(); err != nil {
		t.Fatalf("listing tables: %s", err)
	}

	return slices.Sorted(maps.Keys(tables))
}
