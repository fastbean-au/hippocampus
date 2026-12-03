package db

import (
	"context"
	"database/sql"
	"strconv"
	"strings"

	log "github.com/sirupsen/logrus"
)

// This file is the whole of what the package knows about the differences between the SQL dialects
// it speaks. Everything else - the queries, the consolidation scans, the schema, the accounting - is
// written once and reads its dialect-specific fragments from here.
//
// That boundary is the point, and it is enforced: TestDialectKnowledgeIsConfined fails the build if
// any file in the package outside the declared dialect files compares d.driver. There are two of
// those files, and the other is metadata.go - the JSON accessors and the byte-length expression are
// dialect knowledge too, and live beside the reasoning about NULL-versus-empty-string that they
// cannot be understood apart from. A fourth dialect is a row in the table below plus an arm in each
// of that file's two switches.
//
// Before this file existed the same
// knowledge was spelled out at fifty-odd call sites across thirteen files, three CREATE TABLE
// statements at a time, which had two consequences worth stating plainly. Adding a fourth dialect
// meant finding all fifty. And a dialect that was merely UNTESTED on a path looked exactly like one
// that was handled there - which is how spreading activation came to be silently inert on Postgres.
//
// The design is a table rather than an interface with three implementations. Almost every
// difference is one token - a column type, a function name, a capability - and a table puts all
// three answers on adjacent lines where they can be compared, rather than in three files where they
// can quietly drift. The handful of differences that are structural rather than lexical (the upsert
// form, index management, the registry lock) stay as switches, but they stay HERE.

// dialect describes one SQL dialect. Every field is either a fragment spliced into shared SQL or a
// capability the shared code branches on; there is no behaviour in the struct itself.
type dialect struct {
	// name is the dialect's name for logs and test failures.
	name string

	// engineName is the database engine's name as an operator would write it, for display: the
	// store's card in the deployment view. Not name, which is the dialect's identifier.
	engineName string

	// --- Placeholders --------------------------------------------------------------------------

	// numberedPlaceholders is set for a dialect wanting $1, $2 ... rather than the package's shared
	// ? style. See rebind.
	numberedPlaceholders bool

	// --- Column types --------------------------------------------------------------------------
	//
	// Spliced into the shared CREATE TABLE templates. The three dialects differ only in these, which
	// is why the templates can be written once.

	// idType is an indexed identifier column compared BYTE FOR BYTE.
	//
	// Both halves of that are load-bearing on MySQL, and neither is on the other two. It cannot use
	// an unbounded TEXT as a primary key or in a full-column index, hence the length - 255
	// characters comfortably holds the generated UUIDs and stays inside InnoDB's utf8mb4 index-width
	// limit. And its default collation (utf8mb4_0900_ai_ci) is case- and accent-insensitive, under
	// which ids differing only in case would be the SAME KEY: client ids "abc" and "ABC" would
	// collide (a duplicate key on create, a silent merge on import) and keyset pagination would walk
	// a different order, so the same archive would change record identity across drivers.
	//
	// group_name takes this type too, for the same two reasons: it is indexed, and group scoping
	// compares it byte-for-byte (see auth.GroupInScope).
	idType string

	// labelType is a short indexed text column that is not an id (a hostname, a version, a role).
	// It shares idType's indexability constraint but not its collation requirement.
	labelType string

	// textType is an unbounded, unindexed text column.
	textType string

	// blobType is an opaque byte column - memory bodies, which may hold a gzip stream.
	blobType string

	// bigintType is a 64-bit integer column. Nanosecond timestamps and byte counts are stored in
	// these, so an INTEGER that infers 32 bits is not an option: Postgres types a whole expression,
	// including the placeholder compared against it, from the column, so a narrow column makes the
	// arithmetic overflow at runtime rather than the schema complain at startup.
	bigintType string

	// doubleType is a 64-bit floating point column.
	doubleType string

	// boolType is a boolean column. Bound as a Go bool everywhere, which is correct against all
	// three whether the storage is an integer or a native boolean.
	boolType string

	// jsonType is the metadata column's type. It must be NULL-able with no DEFAULT wherever it is
	// used; see the schema comment on metadata.
	jsonType string

	// boolFalse is the false literal a boolean column defaults to. Kept separate from boolType
	// rather than folded into it because the dialect storing booleans as integers wants the integer
	// literal, and writing FALSE there would change the column's declared type and so its affinity.
	boolFalse string

	// textDefaultEmpty is the DEFAULT clause giving a text column the empty string, INCLUDING its
	// leading space, or empty where the dialect forbids a default on a text column at all. Every
	// insert in the package supplies those columns explicitly, so the absence costs nothing.
	textDefaultEmpty string

	// blobDefaultEmpty is the same for a byte column, whose empty literal all three spell
	// differently where they allow one.
	blobDefaultEmpty string

	// autoIncrementPK is a server-assigned monotonic surrogate primary key, spelled three
	// completely different ways.
	autoIncrementPK string

	// --- Expression fragments -----------------------------------------------------------------

	// greatestFunc is the SCALAR two-argument maximum. SQLite spells it MAX, whose two-argument
	// form is a scalar function; the server dialects' MAX is aggregate-only and the scalar is
	// GREATEST.
	greatestFunc string

	// blobBytesFunc is the byte length of a blob column. Two of the three spell it LENGTH, which on
	// Postgres counts characters and has no meaning for BYTEA at all, so that one wants
	// OCTET_LENGTH. Used by the migration that backfills callback_queue.payload_bytes, which is the
	// only place a stored blob's size is read rather than written alongside it.
	blobBytesFunc string

	// --- Capabilities ---------------------------------------------------------------------------

	// singleWriter is set for a dialect admitting one writer at a time, which therefore cannot
	// deadlock against itself and needs no write retry.
	singleWriter bool

	// returning is set for a dialect supporting INSERT/UPDATE/DELETE ... RETURNING. Where it is
	// not, the affected rows have to be read in a separate statement inside the same transaction.
	returning bool

	// upsertExcluded names the row alias carrying the proposed values inside an upsert's update
	// clause. Empty means the dialect wants MySQL's ON DUPLICATE KEY UPDATE form instead of the
	// standard ON CONFLICT one; see upsert.
	upsertExcluded string

	// upsertValuesFunc is set for a duplicate-key dialect that refers to the proposed row as
	// VALUES(column) rather than through a row alias the statement declares. MariaDB has only that
	// spelling; MySQL deprecated it in 8.0.20 in favour of the alias. Meaningless where
	// upsertExcluded is set.
	upsertValuesFunc bool

	// indexIfNotExists is set for a dialect supporting CREATE INDEX IF NOT EXISTS and DROP INDEX IF
	// EXISTS. Where it is not, existence has to be probed first.
	indexIfNotExists bool

	// addColumnIfNotExists is set for a dialect supporting ALTER TABLE ... ADD COLUMN IF NOT
	// EXISTS natively, making the probe in addColumnIfMissing unnecessary there.
	addColumnIfNotExists bool

	// pageFootprint is set where StorageFootprint reads the store's pages in use rather than asking
	// a catalogue per table: the embedded dialect, whose file has no catalogue of sizes but whose
	// pages minus the freelist are exactly what it occupies. It is a REPORT, read against UsedBytes,
	// and never what the capacity target is checked against - UsedBytes is the live-row estimate on
	// every dialect (TODO-3 item 213).
	pageFootprint bool

	// compacts is set where Preserve does real work (an incremental vacuum and a WAL checkpoint).
	// Both servers reclaim space on their own schedule and the call is a no-op there.
	compacts bool

	// walFile is set where there is a client-visible write-ahead log file to stat, which is what
	// consolidation.walTriggerBytes needs.
	walFile bool

	// contentSearch is set where this dialect keeps a content-search index of its own, so that
	// SearchMemories works without an OpenSearch cluster beside it. All three do; the field stays
	// because it is what ContentSearchAvailable reads, and a fourth dialect arriving without a full
	// text search of its own is the ordinary case rather than an unthinkable one.
	contentSearch bool

	// contentIndexCascades is set where that index is an ORDINARY table kept in step with memories
	// by a foreign key, rather than a virtual table kept in step by a trigger. It is the one
	// structural difference between the two shapes, and it decides three things: how the index is
	// created, how a row is addressed in it (by memory id rather than by rowid), and which
	// migration creates it - the embedded dialect's index shipped in v0.23.0 and the server
	// dialects' long after, so a store records whichever one applies to it. See search_dialect.go.
	contentIndexCascades bool

	// onlineBackup is set where the store can copy itself, consistently and beside a live writer, in
	// one statement: SQLite's VACUUM INTO, which reads one snapshot and writes a compacted, WAL-free
	// copy. The server dialects have their own tools for this (pg_dump, mysqldump) and the service
	// does not stand in for them. See backup.go.
	onlineBackup bool

	// instanceRegistry is set where the peer registry table is kept. Deliberately off for the
	// embedded dialect: it is single-instance by construction, so the table would have exactly one
	// row and nothing to tell anyone.
	instanceRegistry bool

	// countsChangedRows is set for a dialect whose UPDATE reports rows CHANGED rather than rows
	// MATCHED, so a no-op update is indistinguishable from one that matched nothing and existence
	// has to be confirmed separately.
	countsChangedRows bool

	// memoryRowOverheadBytes is what one memory row costs this dialect beyond its stored payload:
	// the row header, the columns the payload sum does not measure, and the entries the row earns
	// in the primary key and the two secondary indexes. It is an ALLOWANCE rather than a
	// measurement, and it has to be: no server returns space freed by a DELETE to the filesystem,
	// so a relation-size reading would plateau at its high-water mark and eviction would chase a
	// figure that cannot drop. See usedBytesLiveRows.
	//
	// Measured per dialect rather than assumed - it was one 256-byte constant shared by all three
	// from the initial commit until it was measured, by which point the Postgres row alone cost
	// 400. TestRowOverheadMatchesRealStorage is what holds each of these to real disk.
	memoryRowOverheadBytes int64

	// contentIndexRowOverheadBytes and contentIndexPayloadPerMille are what one memory's entry in
	// the store's OWN content index costs, added only where that index is present (see
	// contentIndexed). Two terms because one will not do: the per-row part is the index row and its
	// key, and the proportional part is the inverted form of the body, which necessarily grows with
	// the body it indexes. A flat allowance sized for a short body under-counts a long one by three
	// times over on the dialect that stores the body a second time.
	contentIndexRowOverheadBytes int64
	contentIndexPayloadPerMille  int64

	// rowOverheadBytes is the same allowance for the store's other counted rows - events and the
	// two link tables. They carry no content index, and a link row has no payload of its own worth
	// measuring, so they take a plain per-row figure. It is the memory row's own allowance rather
	// than a separately derived one: those rows are a small share of a store whose bytes are
	// memories, and an allowance nobody has measured is better set to a number that was than to a
	// rounder one that was not.
	rowOverheadBytes int64

	// tombstoneRowBytes and outboxRowBytes are what one row of the forgotten log and one row of the
	// search outbox cost this dialect, structurally: the row, its columns, and the entries it earns
	// in the surrogate primary key and the table's two (one, for the outbox) secondary indexes.
	// These are the only two tables in the store whose bytes ARE their row count times an allowance,
	// which is what lets a byte cap on either convert to a row cap exactly (rowsWithinBytes).
	//
	// Per dialect for the reason memoryRowOverheadBytes is: they were one pair of constants shared
	// by all three until they were measured, at which point a tombstone cost 163 bytes on the
	// embedded dialect and 342 on MySQL against a flat 192 charged to both.
	// TestAncillaryAllowancesMatchRealStorage is what holds them to real disk.
	//
	// They are STRUCTURAL - what the rows and their indexes occupy after a compaction - and
	// deliberately do not allow for space the engine has not reclaimed. That is not an omission: the
	// same figure feeds rowsWithinBytes, and a cap that grew with a table's dead tuples would prune
	// harder, leave more dead tuples, and prune harder again. It is the death spiral
	// usedBytesLiveRows refuses a file-size measure to avoid, and the reason AncillaryTable reports
	// unreclaimed space as DiskBytes beside this rather than inside it.
	tombstoneRowBytes int64
	outboxRowBytes    int64

	// relationBytes measures what one named table and everything built over it really occupy,
	// indexes and space the engine has not returned included. It takes the table name as its one
	// bind parameter and returns a single count, and it must be a CATALOGUE lookup: this runs once
	// per sleep cycle, where a scan would not be affordable.
	//
	// Empty on the embedded dialect, which has nothing to report: a page a delete frees returns to
	// the freelist UsedBytes already excludes. MySQL answers only once catalogueSession has made its
	// catalogue current.
	//
	// Reported and never regulated on, for the reason the structural figures above give.
	relationBytes string

	// indexFootprint lists what each index over one named table really occupies, and how many
	// entries it holds: the per-index half of the same reading, and the only one that says WHICH
	// index to act on. It takes the table name as its one bind parameter and returns a row per
	// index, largest first, so a caller that truncates the list keeps the one that matters.
	//
	// It must be a CATALOGUE lookup for the reason relationBytes must, and that rules out the
	// authoritative answer: pgstatindex reports avg_leaf_density directly, but it reads every page
	// of the index to do it, which on the 533 MB index this exists about is not a figure to take
	// once a sleep cycle - and it needs an extension a managed instance may not have installed.
	// Bytes against entries is measured, exact, free, and says the same thing: an index costing
	// 2,700 bytes an entry over a 37-byte key is air, whatever the density figure would have been.
	//
	// Empty on the embedded dialect, which has nothing to report, and on MySQL, whose per-index
	// sizes live only in mysql.innodb_index_stats - a table an application user is ordinarily not
	// granted. MySQL reports its indexes as one total instead; see relationIndexBytes.
	indexFootprint string

	// relationIndexBytes totals what the indexes over one named table occupy, for a dialect that
	// can say that much and not which index holds it. Consulted only where indexFootprint is empty,
	// so a dialect that lists its indexes derives the total from the list and the two cannot
	// disagree. Same bind parameter and the same catalogue-only rule as relationBytes.
	relationIndexBytes string

	// catalogueSession is a statement run on a pinned connection before relationBytes and
	// relationIndexBytes are read through it, for a dialect whose catalogue is not current until a
	// session setting says so; catalogueSessionReset puts the setting back before the connection
	// returns to the pool. Empty where the catalogue is current as it stands, and then nothing is
	// pinned at all - which matters on the embedded dialect, whose pool is one connection.
	//
	// A session setting rather than a DSN parameter, though the driver would apply one to every
	// connection it opens: a server refusing the variable would then refuse every CONNECTION, and a
	// reading that exists to be reported must not be able to stop the store from opening. Scoped
	// to the measurement, a refusal fails the measurement and nothing else.
	catalogueSession      string
	catalogueSessionReset string

	// rebuildIndex rebuilds one index online, given its quoted name as the format's one verb; see
	// index_rebuild.go for why a store needs it. abandonedRebuilds lists, for one table bound as its
	// parameter, the invalid copies an interrupted rebuild left, and dropIndexOnline drops one of
	// them by quoted name.
	//
	// Empty where there is no online rebuild to run, which is the embedded dialect (a freed page is
	// returned by incremental_vacuum) and MySQL (InnoDB keeps its B-trees dense and reuses the
	// tablespace's free space; OPTIMIZE TABLE returns that, but it rebuilds the whole table and is
	// left to the operator). RebuildBloatedIndexes is then a no-op.
	rebuildIndex      string
	abandonedRebuilds string
	dropIndexOnline   string

	// idCollationMigration is set where an id column's collation is a property that can be wrong on
	// a database created by an older version and has to be corrected in place. Only the dialect
	// whose default collation is case-insensitive has one - the others compare byte-for-byte with no
	// collation to state. See the id_collation migration.
	idCollationMigration bool

	// versionQuery returns the database's own name and version as one display string, for the
	// store's node in the deployment topology view. It names the product as well as the number
	// because the number alone does not say which engine it belongs to, and it is the engine's own
	// answer rather than the driver's: what is reported is what an operator would be told by the
	// server they would have to upgrade. On the embedded dialect that is the SQLite library compiled
	// into this binary, which is the same thing.
	versionQuery string

	// notifyChange is a statement run inside every transaction that records into the change log,
	// waking the readers that listen for it (changenotify.go) once the transaction commits. Empty
	// where the dialect has no notification to send, and there every reader polls alone. Only
	// PostgreSQL has one: LISTEN/NOTIFY is delivered at commit, in commit order, which is exactly
	// when a reader can see the row. Its payload is the schema, so stores sharing a database in
	// separate schemas do not wake one another's readers.
	notifyChange string
}

// dialects is the table. One row per dialect; a fourth is a fourth row plus whatever structural
// helpers below do not already cover it.
var dialects = map[driver]*dialect{

	driverSQLite: {
		name:                 "sqlite",
		engineName:           "SQLite",
		numberedPlaceholders: false,
		idType:               "TEXT",
		labelType:            "TEXT",
		textType:             "TEXT",
		blobType:             "BLOB",
		// SQLite's INTEGER is a variable-width signed integer up to 64 bits, so it is already the
		// 64-bit column the server dialects have to say BIGINT for.
		bigintType:           "INTEGER",
		doubleType:           "REAL",
		boolType:             "INTEGER",
		jsonType:             "TEXT",
		boolFalse:            "0",
		textDefaultEmpty:     " DEFAULT ''",
		blobDefaultEmpty:     " DEFAULT x''",
		autoIncrementPK:      "INTEGER PRIMARY KEY AUTOINCREMENT",
		greatestFunc:         "MAX",
		blobBytesFunc:        "LENGTH",
		singleWriter:         true,
		onlineBackup:         true,
		returning:            true,
		upsertExcluded:       "excluded",
		indexIfNotExists:     true,
		addColumnIfNotExists: false,
		pageFootprint:        true,
		compacts:             true,
		walFile:              true,
		contentSearch:        true,
		contentIndexCascades: false,
		// These are what UsedBytes counts here as on the servers, and what the eviction and preview
		// estimates subtract. The floor decomposes as 78 B of row, 107 B of listing index, 50 B of
		// primary key autoindex and 27 B of covering index; the FTS5 index is CONTENTLESS, which is
		// why its proportional term is the smallest of the three dialects by some way - it holds an
		// inverted index and not a second copy of the body.
		memoryRowOverheadBytes:       290,
		contentIndexRowOverheadBytes: 95,
		contentIndexPayloadPerMille:  190,
		rowOverheadBytes:             290,
		// The narrowest of the three, and the only one where the figure is exact rather than a
		// floor: a page freed by a prune returns to the freelist, which UsedBytes already excludes,
		// so there is no unreclaimed space for relationBytes to report - hence none here.
		tombstoneRowBytes:     165,
		outboxRowBytes:        75,
		relationBytes:         "",
		indexFootprint:        "",
		relationIndexBytes:    "",
		catalogueSession:      "",
		catalogueSessionReset: "",
		rebuildIndex:          "",
		abandonedRebuilds:     "",
		dropIndexOnline:       "",
		instanceRegistry:      false,
		countsChangedRows:     false,
		idCollationMigration:  false,
		versionQuery:          `SELECT 'SQLite ' || sqlite_version()`,
		notifyChange:          "",
	},

	driverPostgres: {
		name:                 "postgres",
		engineName:           "PostgreSQL",
		numberedPlaceholders: true,
		idType:               "TEXT",
		labelType:            "TEXT",
		textType:             "TEXT",
		blobType:             "BYTEA",
		bigintType:           "BIGINT",
		doubleType:           "DOUBLE PRECISION",
		boolType:             "BOOLEAN",
		jsonType:             "JSONB",
		boolFalse:            "FALSE",
		textDefaultEmpty:     " DEFAULT ''",
		blobDefaultEmpty:     " DEFAULT ''::bytea",
		autoIncrementPK:      "BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY",
		greatestFunc:         "GREATEST",
		blobBytesFunc:        "OCTET_LENGTH",
		singleWriter:         false,
		returning:            true,
		upsertExcluded:       "excluded",
		indexIfNotExists:     true,
		addColumnIfNotExists: true,
		pageFootprint:        false,
		compacts:             false,
		walFile:              false,
		contentSearch:        true,
		contentIndexCascades: true,
		// 24 B tuple header, an item pointer, alignment, a 37-byte id and ten more columns at the
		// default fillfactor, plus this row's entries in the primary key and the two secondary
		// indexes. The content index is a tsvector under a GIN index: a row and its key, plus the
		// lexemes, which grow with the body - sublinearly, since a longer body repeats words it has
		// already used, so the two terms are fitted across bodies from 175 bytes to four kilobytes
		// rather than taken from either end.
		memoryRowOverheadBytes:       400,
		contentIndexRowOverheadBytes: 750,
		contentIndexPayloadPerMille:  420,
		rowOverheadBytes:             400,
		// A 24-byte tuple header and an item pointer before any column, then three btree entries -
		// the identity primary key and the two secondary indexes - of which the one on id carries a
		// 37-byte key.
		tombstoneRowBytes: 255,
		outboxRowBytes:    120,
		// to_regclass answers NULL rather than raising for a table this store does not have, which
		// is the read-only opens and any store that never enabled the feature.
		relationBytes: `SELECT COALESCE(pg_total_relation_size(to_regclass(?)), 0)`,
		// GREATEST rather than COALESCE on reltuples: a relation this build has never analysed
		// carries -1 since PG 14, which is an absence rather than a count and must not travel as a
		// negative entry count into a bytes-per-entry division.
		indexFootprint: `SELECT i.relname, pg_relation_size(i.oid), GREATEST(i.reltuples, 0)::bigint
			FROM pg_index x
			JOIN pg_class i ON i.oid = x.indexrelid
			WHERE x.indrelid = to_regclass(?)
			ORDER BY pg_relation_size(i.oid) DESC, i.relname ASC`,
		// The pg_class catalogue is current as it stands, so nothing is pinned to read it.
		relationIndexBytes:    "",
		catalogueSession:      "",
		catalogueSessionReset: "",
		// CONCURRENTLY is the point: the plain form takes a lock that blocks every write to the
		// table for the length of the build. An interrupted one leaves an invalid index whose name
		// ends _ccnew (_ccnew1, _ccnew2 on a repeat), which is what abandonedRebuilds looks for.
		rebuildIndex: `REINDEX INDEX CONCURRENTLY %s`,
		abandonedRebuilds: `SELECT i.relname
			FROM pg_index x
			JOIN pg_class i ON i.oid = x.indexrelid
			WHERE x.indrelid = to_regclass(?) AND NOT x.indisvalid AND i.relname ~ '_ccnew[0-9]*$'`,
		dropIndexOnline:      `DROP INDEX CONCURRENTLY IF EXISTS %s`,
		instanceRegistry:     true,
		countsChangedRows:    false,
		idCollationMigration: false,
		// server_version rather than version(): the latter carries the compiler and the platform
		// the server was built on, which is a paragraph where a label is wanted.
		versionQuery: `SELECT 'PostgreSQL ' || current_setting('server_version')`,
		notifyChange: `SELECT pg_notify('` + changeNotifyChannel + `', current_schema())`,
	},

	driverMySQL: {
		name:                 "mysql",
		engineName:           "MySQL",
		numberedPlaceholders: false,
		idType:               "VARCHAR(255) COLLATE " + mysqlBinaryCollation,
		labelType:            "VARCHAR(255)",
		textType:             "TEXT",
		blobType:             "LONGBLOB",
		bigintType:           "BIGINT",
		doubleType:           "DOUBLE",
		boolType:             "BOOLEAN",
		jsonType:             "JSON",
		boolFalse:            "FALSE",
		// MySQL allows only expression defaults on TEXT and BLOB columns, so neither gets one.
		textDefaultEmpty: "",
		blobDefaultEmpty: "",
		autoIncrementPK:  "BIGINT AUTO_INCREMENT PRIMARY KEY",
		greatestFunc:     "GREATEST",
		blobBytesFunc:    "LENGTH",
		singleWriter:     false,
		// MySQL has no RETURNING in any form - not on INSERT, UPDATE or DELETE.
		returning: false,
		// Empty selects the ON DUPLICATE KEY UPDATE form; the row alias it names is supplied by
		// upsert itself.
		upsertExcluded:       "",
		indexIfNotExists:     false,
		addColumnIfNotExists: false,
		pageFootprint:        false,
		compacts:             false,
		walFile:              false,
		contentSearch:        true,
		contentIndexCascades: true,
		// Larger than Postgres's for one reason above all: the id is VARCHAR(255) under utf8mb4, so
		// every index entry reserves four bytes per character. The content index is the expensive
		// one here - a FULLTEXT index is an index on a COLUMN, so the table holds a second,
		// uncompressed copy of the body, and the proportional term is above 1.0 for that reason
		// alone.
		memoryRowOverheadBytes:       1050,
		contentIndexRowOverheadBytes: 2030,
		contentIndexPayloadPerMille:  1639,
		rowOverheadBytes:             1050,
		// The largest of the three for the reason the memory row's allowance is: the id columns are
		// VARCHAR(255) under utf8mb4, so an index entry over one reserves four bytes per character,
		// and InnoDB's clustered index carries the whole row in its leaf pages.
		tombstoneRowBytes: 345,
		outboxRowBytes:    185,
		// Both readings come from information_schema.TABLES, which is current only with
		// information_schema_stats_expiry at 0 - see catalogueSession. What they report is what
		// InnoDB's own statistics say, recalculated in the background once a tenth of a table's
		// rows have changed, so a reading lags a burst by seconds. That is the same lag as
		// pg_class.reltuples and acceptable for the same reason: nothing acts on it.
		//
		// The relation is DATA_LENGTH + INDEX_LENGTH + DATA_FREE. The first two are the pages the
		// clustered index (which IS the table) and the secondary indexes have reserved; DATA_FREE is
		// what the tablespace holds and no index is using. That third term is where this dialect's
		// unreclaimed space lives, and it is a different shape from PostgreSQL's: InnoDB merges a
		// page that a purge leaves under half full and returns emptied pages to the tablespace, so
		// its B-trees stay dense under churn - measured, six rounds of inserting 30,000 rows and
		// deleting the oldest 27,000 held DATA_LENGTH at 2.1 MB for 3,000 rows while DATA_FREE
		// levelled off at 13.6 MB. The space is reused rather than growing without bound, but the
		// file keeps its high-water mark until OPTIMIZE TABLE, and that is real disk.
		//
		// DATA_FREE assumes a table in its own tablespace, the default since 5.6 and how this store
		// creates every table. A table created into the shared system tablespace reports THAT
		// tablespace's free space, the same figure on every such table - so on a server configured
		// with innodb_file_per_table off this over-reads. Not detectable here without the PROCESS
		// privilege, which is what INFORMATION_SCHEMA.INNODB_TABLES needs.
		//
		// Two readings this deliberately does not take. INNODB_TABLESPACES.FILE_SIZE needs that
		// same privilege and is allocation granularity. And a FULLTEXT index's inverted index lives
		// in auxiliary tables that information_schema.TABLES does not list at all, so the content
		// index's figure here is its column and its document-id index - an under-reading, stated so
		// nobody mistakes it for the whole.
		relationBytes: `SELECT COALESCE(SUM(DATA_LENGTH + INDEX_LENGTH + DATA_FREE), 0)
			FROM information_schema.TABLES WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ?`,
		indexFootprint: "",
		// The secondary indexes only: the primary key is the clustered index, which is the table's
		// rows, and so is counted in what TableFootprint calls the heap.
		relationIndexBytes: `SELECT COALESCE(SUM(INDEX_LENGTH), 0)
			FROM information_schema.TABLES WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ?`,
		// information_schema.TABLES serves its sizes from a cache information_schema_stats_expiry
		// refreshes at most every 86,400 seconds by default, so read as it stands it answers with
		// yesterday's size - it was measured reporting 16 KiB for a ten-thousand-row table, having
		// last been looked at while that table was empty. At 0 it asks InnoDB instead. It cannot be
		// set per statement (SET_VAR refuses it, warning 3637), and ANALYZE TABLE would be a write
		// on the consolidating path, so it is a session setting on a connection pinned for the
		// measurement. The variable needs no privilege to set.
		catalogueSession:      `SET SESSION information_schema_stats_expiry = 0`,
		catalogueSessionReset: `SET SESSION information_schema_stats_expiry = DEFAULT`,
		rebuildIndex:          "",
		abandonedRebuilds:     "",
		dropIndexOnline:       "",
		instanceRegistry:      true,
		countsChangedRows:     true,
		idCollationMigration:  true,
		versionQuery:          `SELECT CONCAT('MySQL ', VERSION())`,
		notifyChange:          "",
	},
}

// mariaDBDialect is MariaDB's row. It is not a fourth entry in the table above because MariaDB is
// not a fourth driver: it speaks MySQL's wire protocol through the same go-sql-driver DSN, so the
// mysql driver opens it and detectMariaDB picks this row once the server has said what it is. Every
// structural branch on driverMySQL - the GET_LOCK registry lock, the information_schema probes, the
// DROP INDEX naming its table - holds for MariaDB unchanged, which is why the row is derived from
// MySQL's rather than written out: what is listed here is the whole of the difference, and a new
// MySQL field cannot be forgotten on this side.
var mariaDBDialect = deriveMariaDB(dialects[driverMySQL])

// deriveMariaDB returns a copy of the MySQL row with MariaDB's differences applied.
func deriveMariaDB(mysql *dialect) *dialect {
	mariaDB := *mysql

	mariaDB.name = "mariadb"
	mariaDB.engineName = "MariaDB"

	// MariaDB never took up the INSERT ... AS alias, MySQL 8.0.19's replacement for VALUES(); it is a
	// syntax error there, and VALUES(column) is the only way to name the proposed row.
	mariaDB.upsertValuesFunc = true

	// MariaDB has no information_schema_stats_expiry, because it has no statistics cache for the
	// variable to expire: information_schema.TABLES asks InnoDB on every read. Setting it is an
	// unknown-variable error, and with nothing to set the catalogue reads through the pool.
	mariaDB.catalogueSession = ""
	mariaDB.catalogueSessionReset = ""

	// VERSION() carries the build's suffix ("11.4.13-MariaDB-ubu2404"), whose first part already
	// names the server; only the number is wanted beside the name.
	mariaDB.versionQuery = `SELECT CONCAT('MariaDB ', SUBSTRING_INDEX(VERSION(), '-', 1))`

	// Measured on 11.4, where the same schema costs markedly less than on MySQL 8.4: MySQL's figures
	// over-read MariaDB's real storage by up to 2.1 times, which would hold a store to half its byte
	// target. The plain row came in at 584 bytes for a 175-byte body and 777 for a 1,135-byte one on
	// a podman host, and at 481 for the short body on CI's runner. That last gap is exactly 1 MiB
	// of tablespace file: InnoDB extends a file in fixed steps, and a store this small sits near a
	// step, so the short-body figure is only good to about a step either way. 520 keeps every one
	// of those readings inside TestRowOverheadMatchesRealStorage's band. The content index fits 660
	// bytes a row plus 1.776 per indexed byte on top of it, to within 4% across all four indexed
	// cases - its row term carries what the plain row gave up, so an indexed store's estimate is
	// the one that was fitted.
	//
	// The outbox row measures within 1% of MySQL's and keeps its figure. The tombstone did too until
	// the November 2026 patch round (10.11.20, 11.4.14, 11.8.10), which stopped reserving one 1 MiB
	// extent the clustered index had been given ahead of need: the same 10,000 rows on the same 89
	// leaf pages went from 161 allocated pages to 97, and the reading from 342 bytes a row to 238.
	// The rows did not shrink, so 240 is what a current server really holds; an older patch
	// release over-reads by about 1.4 times, which prunes the forgotten log early rather than
	// letting it outgrow its cap.
	mariaDB.memoryRowOverheadBytes = 520
	mariaDB.rowOverheadBytes = 520
	mariaDB.contentIndexRowOverheadBytes = 660
	mariaDB.contentIndexPayloadPerMille = 1776
	mariaDB.tombstoneRowBytes = 240

	return &mariaDB
}

// dialect returns the active dialect's description. The driver field is set once at construction
// and never changes, so this needs no lock and cannot fail: an unknown driver value would be a
// programming error in a constructor, not a runtime condition, and is reported as one.
func (d *DB) dialect() *dialect {
	if d.mariaDB {

		return mariaDBDialect
	}

	dialect, ok := dialects[d.driver]
	if !ok {
		log.Panicf("no dialect registered for driver %d - a constructor set an unknown driver", d.driver)
	}

	return dialect
}

// contentIndexed reports whether this store carries its own content-search index, which is what
// decides whether a memory's footprint includes a share of it.
//
// Deliberately not ContentSearchAvailable, which also asks whether this open may WRITE the index: a
// read-only tool open of a store that has one is still looking at the disk the index occupies, and
// an estimate that shrank because of how the store was opened would be a different figure for the
// same bytes.
func (d *DB) contentIndexed() bool {
	return d.dialect().contentSearch && !d.contentIndexOff
}

// memoryFootprint estimates the disk one memory occupies: its stored payload - the body as it is
// held, compressed or not, plus its metadata - and everything the store spends carrying it.
//
// The two figures are different measurements and not two parts of one: payloadBytes is what the row
// occupies (the body AS STORED, compressed or not, plus its metadata), while indexedBytes is what the
// content index holds for it (memories.indexed_bytes - the PLAIN body, bounded, and zero for a binary
// memory, which is never indexed). Neither substitutes for the other. Metadata appears in the first
// and not the second because the index does not index it.
//
// This is the figure the capacity target governs, so the four places that compute it must agree
// exactly or a cycle stops before it has freed what it believes it has: UsedBytes on the server
// dialects, EvictMemories' estimate of what a deletion frees, PreviewConsolidation's dry run and
// RetainedStats. All four reach it through here.
//
// One case the estimate does not model, and it errs the safe way: memories written before
// indexed_bytes existed have no recorded figure, so callers fall back to their stored body length.
// That is exact for an uncompressed row and low for a compressed one, which leaves an upgraded store
// estimating no worse than it did before - and every row written since is right.
func (d *DB) memoryFootprint(payloadBytes int64, indexedBytes int64) int64 {
	return d.memoriesFootprint(1, payloadBytes, indexedBytes)
}

// memoriesFootprint is memoryFootprint over an aggregate: a row count and the sum of those rows'
// stored payloads. The arithmetic is done here rather than in SQL deliberately - the proportional
// term is a ratio, and integer division is spelled differently on every dialect while a float bound
// into a parameter a server has inferred as an integer arrives as zero.
func (d *DB) memoriesFootprint(rows int64, payloadBytes int64, indexedBytes int64) int64 {
	dialect := d.dialect()

	footprint := payloadBytes + rows*dialect.memoryRowOverheadBytes

	if d.contentIndexed() {
		footprint += rows*dialect.contentIndexRowOverheadBytes +
			indexedBytes*dialect.contentIndexPayloadPerMille/1000
	}

	return footprint
}

// rowsFootprint is the same for the store's rows that carry no content index and no body of their
// own: events and the two link tables.
func (d *DB) rowsFootprint(rows int64, payloadBytes int64) int64 {
	return payloadBytes + rows*d.dialect().rowOverheadBytes
}

// rebind converts the package's shared ?-style placeholders to the numbered style a dialect wants.
// Queries throughout the package are written with ?; the dialects that consume them as-is get the
// query back untouched. None of the package's SQL carries a literal '?' inside a string, so a plain
// character scan is sufficient.
func (d *DB) rebind(query string) string {
	if !d.dialect().numberedPlaceholders {
		return query
	}

	var b strings.Builder

	n := 0

	for i := 0; i < len(query); i++ {
		if query[i] != '?' {
			b.WriteByte(query[i])

			continue
		}

		n++
		b.WriteByte('$')
		b.WriteString(strconv.Itoa(n))
	}

	return b.String()
}

// greatest is the scalar two-argument maximum over the named expressions - the decay clock, which
// is the later of a row's creation and its last recall. Every consolidation, preview, retention and
// reinforcement scan ages from it, so it must mean the same thing on every dialect.
func (d *DB) greatest(a string, b string) string {
	return d.dialect().greatestFunc + `(` + a + `, ` + b + `)`
}

// upsertSpec describes an INSERT that re-writes the row when its key is already present. Every
// upsert in the package is this shape, which is why they share one builder rather than each
// carrying its own pair of dialect arms.
type upsertSpec struct {
	// table is the target table.
	table string

	// columns is the inserted column list, comma-separated, in the same spelling the package's
	// SELECTs use so a spec can be written against an existing column constant. The generated
	// VALUES list is sized from it.
	columns string

	// key is the conflicting unique or primary key.
	key []string

	// update names the columns re-written from the proposed row when the key already exists. A
	// column in columns but not here keeps its stored value - which is how a re-link re-weights an
	// edge without disturbing when it was created.
	//
	// Empty means keep the stored row entirely: an insert that loses the race leaves the winner's
	// row exactly as it was, which is what a ledger recording when something FIRST happened needs.
	update []string

	// values overrides the generated single-row VALUES list. The bulk import paths build one tuple
	// per row and pass the whole clause here; an empty string means one row of placeholders is
	// generated from the column count.
	values string
}

// upsert renders an upsertSpec in the active dialect.
//
// The two forms differ in more than spelling. The standard one names the conflicting key explicitly
// and refers to the proposed row through a fixed alias; MySQL infers the key from whichever unique
// index the insert violated and needs the proposed row aliased by the statement itself (the AS
// clause, which is why MySQL 8.0.20 is the floor - the older VALUES() spelling is deprecated, and
// is the only one MariaDB has; see upsertValuesFunc).
// Inferring the key is a real difference and not merely a syntactic one, but every upsert here has
// exactly one unique key, so the two agree.
func (d *DB) upsert(spec upsertSpec) string {
	values := spec.values

	if values == "" {
		values = `(` + placeholders(strings.Count(spec.columns, ",")+1) + `)`
	}

	insert := `INSERT INTO ` + spec.table + ` (` + spec.columns + `)
		VALUES ` + values

	alias := d.dialect().upsertExcluded
	if alias == "" {
		alias = "new"
	}

	// Keeping the stored row is the third form, and the two dialects disagree about it more than
	// they do about updating. One says so directly; the other has no DO NOTHING and expresses it as
	// an assignment that changes nothing, which is the idiom rather than a trick.
	if len(spec.update) == 0 {
		if d.dialect().upsertExcluded == "" {
			key := spec.key[0]

			return insert + `
		ON DUPLICATE KEY UPDATE ` + key + ` = ` + key
		}

		return insert + `
		ON CONFLICT (` + strings.Join(spec.key, ", ") + `) DO NOTHING`
	}

	valuesFunc := d.dialect().upsertExcluded == "" && d.dialect().upsertValuesFunc

	assignments := make([]string, len(spec.update))
	for i, column := range spec.update {
		if valuesFunc {
			assignments[i] = column + " = VALUES(" + column + ")"

			continue
		}

		assignments[i] = column + " = " + alias + "." + column
	}

	if valuesFunc {
		return insert + `
		ON DUPLICATE KEY UPDATE ` + strings.Join(assignments, ", ")
	}

	if d.dialect().upsertExcluded == "" {
		return insert + ` AS ` + alias + `
		ON DUPLICATE KEY UPDATE ` + strings.Join(assignments, ", ")
	}

	return insert + `
		ON CONFLICT (` + strings.Join(spec.key, ", ") + `) DO UPDATE SET ` + strings.Join(assignments, ", ")
}

// columnProbe is the query asking whether a table has a given column, bound to (table, column).
// SQLite exposes a table's shape as the pragma_table_info table-valued function; both server
// dialects have information_schema but disagree about how the current schema is named. Written in
// the shared ? style, so the caller rebinds like any other query.
func (d *DB) columnProbe() string {
	switch d.driver {

	case driverMySQL:
		return `SELECT column_name FROM information_schema.columns
			WHERE table_schema = DATABASE() AND table_name = ? AND column_name = ?`

	case driverPostgres:
		return `SELECT column_name FROM information_schema.columns
			WHERE table_schema = CURRENT_SCHEMA() AND table_name = ? AND column_name = ?`

	default:
		return `SELECT name FROM pragma_table_info(?) WHERE name = ?`

	}
}

// ensureIndex creates an index if it is not already present, idempotently, on any dialect. Runs at
// init time on the bare handle, like the rest of the schema work.
//
// The dialects that support CREATE INDEX IF NOT EXISTS simply use it. MySQL has no such form and no
// way to ask for one, so it probes information_schema first - which is a race in principle and not
// in practice: schema init runs before the instance serves, and the server drivers already admit
// exactly one consolidating instance.
func (d *DB) ensureIndex(table string, name string, columns string) error {
	definition := `CREATE INDEX ` + name + ` ON ` + table + ` ` + columns

	if d.dialect().indexIfNotExists {
		if _, err := d.sql.Exec(`CREATE INDEX IF NOT EXISTS ` + name + ` ON ` + table + ` ` + columns); err != nil {
			log.Errorf("failed to create index '%s' on '%s': %s", name, table, err.Error())

			return err
		}

		return nil
	}

	exists, err := d.indexExists(table, name)
	if err != nil {
		return err
	}

	if exists {
		return nil
	}

	if _, err := d.sql.Exec(definition); err != nil {
		log.Errorf("failed to create index '%s' on '%s': %s", name, table, err.Error())

		return err
	}

	return nil
}

// dropIndexIfExists removes an index if it is present, idempotently, on any dialect. The same
// split as ensureIndex, plus MySQL's DROP INDEX naming the table where the others do not.
func (d *DB) dropIndexIfExists(table string, name string) error {
	if d.dialect().indexIfNotExists {
		if _, err := d.sql.Exec(`DROP INDEX IF EXISTS ` + name); err != nil {
			log.Errorf("failed to drop index '%s': %s", name, err.Error())

			return err
		}

		return nil
	}

	exists, err := d.indexExists(table, name)
	if err != nil {
		return err
	}

	if !exists {
		return nil
	}

	if _, err := d.sql.Exec(`DROP INDEX ` + name + ` ON ` + table); err != nil {
		log.Errorf("failed to drop index '%s' on '%s': %s", name, table, err.Error())

		return err
	}

	return nil
}

// indexExists probes for an index by name on the dialects that cannot ask for one conditionally.
// Only reached from ensureIndex and dropIndexIfExists, and only where indexIfNotExists is false.
func (d *DB) indexExists(table string, name string) (bool, error) {
	var count int

	probe := `SELECT COUNT(*) FROM information_schema.statistics
		WHERE table_schema = DATABASE() AND table_name = ? AND index_name = ?`

	if err := d.sql.QueryRow(d.rebind(probe), table, name).Scan(&count); err != nil {
		log.Errorf("failed to check for index '%s' on '%s': %s", name, table, err.Error())

		return false, err
	}

	return count > 0, nil
}

// namedLock takes a session-scoped cross-instance lock on the supplied connection and returns its
// release. Both server dialects have one and spell it completely differently - one takes a numeric
// key, the other a string it must be told to scope to the current schema - which is the whole reason
// this lives here rather than at either of its two call sites. The embedded dialect needs no lock at
// all, its single connection already serialising every writer, and its callers say so before
// reaching here.
//
// The lock is held by the SESSION, so the connection must stay checked out for as long as the lock
// is wanted; every caller pins one and closes it after releasing.
func (d *DB) namedLock(ctx context.Context, conn *sql.Conn, key int64, name string) (func(), error) {
	switch d.driver {

	case driverPostgres:
		if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_lock($1)`, key); err != nil {
			return nil, err
		}

		return func() {
			_, _ = conn.ExecContext(context.Background(), `SELECT pg_advisory_unlock($1)`, key)
		}, nil

	case driverMySQL:
		// Scoped to the schema, because a MySQL named lock is server-global: two deployments sharing
		// one server would otherwise serialise against each other.
		if _, err := conn.ExecContext(ctx, `SELECT GET_LOCK(CONCAT(?, ':', DATABASE()), ?)`, name, int(schemaLockTimeout.Seconds())); err != nil {
			return nil, err
		}

		return func() {
			_, _ = conn.ExecContext(context.Background(), `SELECT RELEASE_LOCK(CONCAT(?, ':', DATABASE()))`, name)
		}, nil

	}

	return func() {}, nil
}

// reacquireInstanceLock retakes the single-consolidator lock on a fresh pinned connection after the
// old session died. Only the server dialects hold one; see verifyInstanceLock.
func (d *DB) reacquireInstanceLock() error {
	switch d.driver {

	case driverPostgres:
		return d.acquireInstanceLock()

	case driverMySQL:
		return d.acquireMySQLInstanceLock()

	}

	return nil
}

// releaseInstanceLock gives up the instance lock on its pinned session, ahead of Close closing that
// session. Closing it would release the lock anyway, but only once the server has torn the session
// down, which is asynchronous to the client's close: a standby or a restarting instance asking
// straight afterwards could still find it held. An explicit unlock returns once the lock is free.
func (d *DB) releaseInstanceLock() error {
	ctx, cancel := context.WithTimeout(context.Background(), instanceLockCheckTimeout)
	defer cancel()

	switch d.driver {

	case driverPostgres:
		_, err := d.lockConn.ExecContext(ctx, `SELECT pg_advisory_unlock($1)`, advisoryLockKey)

		return err

	case driverMySQL:
		_, err := d.lockConn.ExecContext(ctx, `SELECT RELEASE_LOCK(CONCAT('hippocampus:', DATABASE()))`)

		return err

	}

	return nil
}

// coreSchemaStatements is the CREATE TABLE for events and memories - the two tables holding
// everything the service stores - rendered for the active dialect.
//
// One template rather than three, and that is the point rather than a tidying. The three copies it
// replaced differed ONLY in the type of each column, so keeping them apart bought nothing and cost
// the one failure this schema cannot afford: a column added to one dialect's copy and forgotten in
// another, which produces a store that opens, serves, and is missing a field on exactly one backend.
//
// Returned as separate statements because one of the dialects rejects a multi-statement string
// unless its DSN opts in, and requiring that of every deployment for startup DDL alone is not worth
// it.
func (d *DB) coreSchemaStatements() []string {
	dialect := d.dialect()

	boolean := dialect.boolType + ` NOT NULL DEFAULT ` + dialect.boolFalse
	bigint := dialect.bigintType + ` NOT NULL DEFAULT 0`
	label := dialect.idType + ` NOT NULL DEFAULT ''`
	text := dialect.textType + ` NOT NULL` + dialect.textDefaultEmpty

	return []string{
		`CREATE TABLE IF NOT EXISTS events (
			id                        ` + dialect.idType + ` PRIMARY KEY,
			time_start                ` + bigint + `,
			time_end                  ` + bigint + `,
			significance_level_id     ` + dialect.bigintType + `,
			name                      ` + text + `,
			description               ` + text + `,
			memories_consolidated     ` + boolean + `,
			link_significance         ` + bigint + `,
			group_name                ` + label + `,
			metadata                  ` + dialect.jsonType + `
		)`,

		`CREATE TABLE IF NOT EXISTS memories (
			id                    ` + dialect.idType + ` PRIMARY KEY,
			timestamp             ` + bigint + `,
			significance_level_id ` + dialect.bigintType + `,
			event_id              ` + label + `,
			is_binary             ` + boolean + `,
			time_recalled         ` + bigint + `,
			recall_count          INTEGER NOT NULL DEFAULT 0,
			is_summary            ` + boolean + `,
			group_name            ` + label + `,
			is_compressed         ` + boolean + `,
			body_key_id           ` + label + `,
			link_significance     ` + bigint + `,
			external_bytes        ` + bigint + `,
			indexed_bytes         ` + dialect.bigintType + `,
			body                  ` + dialect.blobType + ` NOT NULL` + dialect.blobDefaultEmpty + `,
			metadata              ` + dialect.jsonType + `
		)`,
	}
}

// migrateCoreColumns adds the columns that arrived after events and memories were first created, so
// a database written by an older version of the service is migrated in place on startup. CREATE
// TABLE IF NOT EXISTS alone would silently skip every one of them on a table that already exists.
//
// Shared for the same reason coreSchemaStatements is: three lists that must stay in lockstep are
// three chances to forget one, and a forgotten entry only fails on the backend nobody ran.
func (d *DB) migrateCoreColumns() error {
	log.Trace("func() db.migrateCoreColumns")

	for _, column := range d.coreColumnMigrations() {
		if err := d.addColumnIfMissing(column.table, column.column, column.definition); err != nil {
			log.Errorf("failed to migrate %s.%s for %s: %s", column.table, column.column, column.why, err.Error())

			return err
		}
	}

	return nil
}

// coreColumn is one column added to events or memories after that table was first created.
type coreColumn struct {
	table      string
	column     string
	definition string

	// why names the feature the column arrived with, for the log line when adding it fails.
	why string
}

// coreColumnMigrations is the list migrateCoreColumns applies, rendered for the active dialect. It
// is a function of its own rather than a literal inside the loop so the schema-fixture drift guard
// can read the pairs out of it, and so a test can count them.
func (d *DB) coreColumnMigrations() []coreColumn {
	dialect := d.dialect()

	boolean := dialect.boolType + ` NOT NULL DEFAULT ` + dialect.boolFalse
	label := dialect.idType + ` NOT NULL DEFAULT ''`

	return []coreColumn{
		{"memories", "is_summary", boolean,
			"summaries, so a replaced event does not immediately requalify as a candidate"},

		// Bodies written before compression existed are all uncompressed, which is what the
		// column's default already says of them, so adding it is the whole migration.
		{"memories", "is_compressed", boolean, "body compression"},

		// Bodies written before encryption existed are all in the clear, which is what the
		// column's empty default already says of them. It is a core column rather than part of
		// migration 18 because the content-search migrations read bodies to populate themselves,
		// and every body read now reads this column too.
		{"memories", "body_key_id", label, "body encryption"},

		// Named group_name rather than group because GROUP is a reserved word in every dialect the
		// service speaks. It takes the id type so it stays indexable and compares byte-for-byte,
		// like the ids it is scoped alongside.
		{"memories", "group_name", label, "group labels"},
		{"events", "group_name", label, "group labels"},

		// The significance registry columns (see significance.go); backfilled from the old per-item
		// significance column by migrateSignificanceToLevels, after which the covering index is
		// rebuilt on significance_level_id.
		{"memories", "significance_level_id", dialect.bigintType, "the significance registry"},
		{"events", "significance_level_id", dialect.bigintType, "the significance registry"},

		// The link graph's denormalised aggregate (see link.go). 0 is right for a database that
		// predates links: it has none, and initLinkTables creates the graph empty.
		{"memories", "link_significance", dialect.bigintType + ` NOT NULL DEFAULT 0`, "the link graph"},
		{"events", "link_significance", dialect.bigintType + ` NOT NULL DEFAULT 0`, "the link graph"},

		// The size of the payload a memory POINTS AT, in whatever system holds it (see
		// contract.Memory.external_bytes). 0 is right for a database that predates it: every memory
		// written before the column existed points at nothing this store was told about, and a
		// zero contributes nothing to the external capacity axis - so an upgraded store behaves
		// exactly as it did until something starts recording sizes.
		{"memories", "external_bytes", dialect.bigintType + ` NOT NULL DEFAULT 0`, "the external capacity axis"},

		// How many bytes of this row's body the content index holds (see indexedBodyBytes). NULL-able
		// with no default, and the absence is meaningful: NULL is a row written before the column
		// existed, whose indexed size the estimate falls back to length(body) for - which is exactly
		// right for an uncompressed row and low for a compressed one, so an upgraded store estimates
		// no worse than it did. A recorded 0 is a different statement: a binary memory, which is
		// never indexed at all.
		{"memories", "indexed_bytes", dialect.bigintType, "the content index's share of the storage estimate"},

		// Metadata (see types/metadata.go) is deliberately NULL-able with no default, unlike
		// group_name beside it, and must stay that way on every dialect: a JSON accessor raises
		// "malformed JSON" on an empty string but returns NULL for NULL, so an ''-defaulted column
		// would make the FIRST metadata-filtered query fail against every row written before this
		// migration - a failure invisible to any fresh-database test.
		{"memories", "metadata", dialect.jsonType, "metadata"},
		{"events", "metadata", dialect.jsonType, "metadata"},
	}
}

// dialectFiles names the files permitted to know which dialect is active. Everything else in the
// package reads a fragment or a capability from the table above; see TestDialectKnowledgeIsConfined,
// which is what keeps that true.
var dialectFiles = map[string]bool{
	"dialect.go": true,

	// Content search, whose three implementations are three QUERY LANGUAGES over three index
	// shapes: an FTS5 virtual table matched with MATCH, a tsvector table matched with @@, and a
	// FULLTEXT index matched with AGAINST. None of that reduces to a fragment - each dialect needs
	// its own DDL, its own sanitiser, and its own scoring expression - and each is inseparable from
	// the reasoning about what it costs. The shared flow (when to index, what to index, the
	// backfill, the scan) stays in search.go, which knows nothing about which dialect it is on.
	"search_dialect.go": true,

	// The JSON accessors and the metadata byte-length expression. They live apart from the table
	// because neither is a single token: each is an expression whose shape differs per dialect, and
	// each is inseparable from a paragraph about why (the NULL-versus-empty-string trap, and MySQL's
	// mandatory COLLATE on an unquoted JSON value).
	"metadata.go": true,
}
