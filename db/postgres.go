package db

import (
	"context"
	"database/sql"
	sqldriver "database/sql/driver"
	"fmt"

	"github.com/jackc/pgx/v5/stdlib"
	log "github.com/sirupsen/logrus"
)

// advisoryLockKey is the pg_advisory_lock key identifying "a hippocampus instance owns this
// database". The value is arbitrary but must be stable across versions; it is the ASCII bytes of
// "hipo" so a collision with another application's key is unlikely and it is recognisable in
// pg_locks output.
const advisoryLockKey = int64(0x6869706f)

// NewPostgres opens the Postgres database at the given DSN and prepares it for use. When
// consolidate is true this instance is the one that runs sleep cycles, so it takes the
// session-scoped advisory lock — the single-consolidator lock, held for the life of the process —
// and a second consolidating instance pointed at the same database fails fast here instead of
// silently running concurrent sleep cycles against shared data. When consolidate is false the lock
// is skipped: the instance opens read/write but never consolidates, so it can run alongside the one
// consolidating instance as a horizontally scaled replica. Exactly one instance in a
// deployment must be started with consolidate true.
func NewPostgres(dsn string, consolidate bool, opts ...Option) (*DB, error) {
	log.Trace("func() NewPostgres")

	sqlDB, err := sql.Open("pgx", dsn)
	if err != nil {
		log.Errorf("failed to open postgres database: %s", err.Error())

		return nil, err
	}

	return setupPostgres(sqlDB, consolidate, opts...)
}

// setupPostgres prepares an already-opened Postgres handle: it caps the pooled connection lifetime,
// takes the single-consolidator advisory lock when consolidate is true, initialises the schema, and
// starts the lock keepalive. It is split out from NewPostgres, which only turns a DSN into the
// handle, so this preparation logic can be exercised against a mocked database/sql handle without a
// live server.
func setupPostgres(sqlDB *sql.DB, consolidate bool, opts ...Option) (*DB, error) {
	// Recycle pooled connections before a server-side idle timeout can close them under the pool
	// (see serverConnMaxLifetime). The pinned lock connection is exempt (never returned while held)
	// and is instead kept alive by the keepalive started below.
	sqlDB.SetConnMaxLifetime(serverConnMaxLifetime)

	d := &DB{sql: sqlDB, driver: driverPostgres}

	applyOptions(d, opts)

	if consolidate {
		if err := d.acquireInstanceLock(); err != nil {
			_ = sqlDB.Close()

			return nil, err
		}
	}

	if err := d.initSchema(); err != nil {
		if d.lockConn != nil {
			_ = d.lockConn.Close()
		}

		_ = sqlDB.Close()

		return nil, err
	}

	// A no-op when the lock was not taken (consolidate false), so a replica starts no keepalive.
	d.startLockKeepalive()

	return d, nil
}

// NewPostgresReadOnly opens the Postgres database at the given DSN without taking the instance
// advisory lock, for tooling (the --backfill-search CLI mode) that only reads memories and events
// and so may run alongside a live service instance without violating the single-instance design. It
// runs no schema initialisation: initPostgresSchema's ALTER TABLE ... ADD COLUMN IF NOT EXISTS takes
// a brief ACCESS EXCLUSIVE lock even when it no-ops, which would contend with the very service the
// tool is meant to run beside. Instead it probes that the tables exist, failing fast
// like NewSQLiteReadOnly does for a missing file.
func NewPostgresReadOnly(dsn string) (*DB, error) {
	log.Trace("func() NewPostgresReadOnly")

	sqlDB, err := sql.Open("pgx", dsn)
	if err != nil {
		log.Errorf("failed to open postgres database: %s", err.Error())

		return nil, err
	}

	return setupPostgresReadOnly(sqlDB)
}

// setupPostgresReadOnly prepares an already-opened Postgres handle for read-only tooling, probing
// that the tables exist without taking the instance lock or running schema initialisation. Split
// out from NewPostgresReadOnly so it can be driven by a mocked handle.
func setupPostgresReadOnly(sqlDB *sql.DB) (*DB, error) {
	d := &DB{sql: sqlDB, driver: driverPostgres}

	if err := d.checkReadOnlyTables(); err != nil {
		_ = sqlDB.Close()
		log.Errorf("failed to open postgres database read-only: %s", err.Error())

		return nil, err
	}

	return d, nil
}

// acquireInstanceLock takes the instance advisory lock on a dedicated connection pinned for the
// life of the process. Advisory locks are session-scoped, so the lock must live on a connection
// that is never returned to the pool; Close releases it by closing that connection.
func (d *DB) acquireInstanceLock() error {
	log.Trace("func() db.acquireInstanceLock")

	conn, err := d.sql.Conn(context.Background())
	if err != nil {
		log.Errorf("failed to open advisory lock connection: %s", err.Error())

		return err
	}

	var locked bool

	if err := conn.QueryRowContext(
		context.Background(),
		`SELECT pg_try_advisory_lock($1)`,
		advisoryLockKey,
	).Scan(&locked); err != nil {
		_ = conn.Close()
		log.Errorf("failed to acquire instance advisory lock: %s", err.Error())

		return err
	}

	if !locked {
		_ = conn.Close()

		return fmt.Errorf("%w (the advisory lock on this database) - the service is single-instance only", ErrInstanceLockHeld)
	}

	d.lockConn = conn

	return nil
}

// usedBytesLiveRows estimates the store's live logical size for the server drivers: every row's
// payload bytes plus the same per-row allowance eviction uses when estimating the bytes a deletion
// will free, so the two measures converge - evicting rows estimated to free N bytes lowers this
// figure by exactly N. Both come from memoriesFootprint/rowsFootprint, which is what keeps them
// converged; see memoryFootprint for what the allowance covers and the one direction it errs in.
//
// A file-size measure (pg_database_size, information_schema table sizes) would be cheaper to
// read but is wrong here: neither server returns space freed by DELETE to the filesystem —
// Postgres's autovacuum and InnoDB's purge only make it internally reusable — so the reading
// would plateau at its high-water mark, and once past the capacity target, eviction would fire
// every cycle draining live memories without the figure ever dropping. Live-row accounting
// shrinks the moment rows are deleted, matching the SQLite measure's freelist exclusion.
// octet_length (a LENGTH synonym on MySQL) reads a stored value's byte size without loading the
// content, so the cost is one heap scan of the two tables per reading — and UsedBytes is only
// consulted when a byte capacity is configured.
//
// memories.external_bytes is deliberately NOT summed here. It measures a payload in another system,
// and this figure is what the store's own capacity target and its own eviction estimate are compared
// against; adding it would make eviction chase bytes that deleting a memory does not return to this
// disk. It is its own axis - see DB.ExternalBytes.
func (d *DB) usedBytesLiveRows(ctx context.Context) (int64, error) {
	log.Trace("func() db.usedBytesLiveRows")

	var (
		memoryRows, memoryBytes, memoryIndexedBytes int64
		eventRows, eventBytes                       int64
		linkRows                                    int64
	)

	ctx, cancel := d.opContext(ctx)
	defer cancel()

	if err := d.queryRow(
		ctx,
		// The counts and the sums come back separately rather than as one total because the
		// arithmetic over them is done in Go: see memoriesFootprint for why it is not done here.
		// Link rows are counted at the flat per-row overhead like everything else: an edge is two
		// ids and two integers, with no variable payload of its own worth measuring. Metadata is
		// measured rather than absorbed into that overhead - it is client-supplied and bounded well
		// above it (types.MaxMetadataBytes), and this figure must stay the exact complement of
		// EvictMemories' freed-bytes estimate, which measures it too.
		`SELECT
			(SELECT COUNT(*) FROM memories),
			(SELECT COALESCE(SUM(octet_length(body) + `+d.metadataBytesExpr("")+`), 0) FROM memories),
			(SELECT COALESCE(SUM(COALESCE(indexed_bytes, octet_length(body))), 0) FROM memories),
			(SELECT COUNT(*) FROM events),
			(SELECT COALESCE(SUM(
				octet_length(name) + octet_length(description) + `+d.metadataBytesExpr("")+`
			), 0) FROM events),
			(SELECT COUNT(*) FROM memory_links) + (SELECT COUNT(*) FROM event_links)`,
	).Scan(&memoryRows, &memoryBytes, &memoryIndexedBytes, &eventRows, &eventBytes, &linkRows); err != nil {
		log.Errorf("failed to estimate used bytes: %s", err.Error())

		return 0, err
	}

	used := d.memoriesFootprint(memoryRows, memoryBytes, memoryIndexedBytes) +
		d.rowsFootprint(eventRows, eventBytes) +
		d.rowsFootprint(linkRows, 0)

	return used, nil
}

// awaitChangeNotifications LISTENs on conn for the change log's notifications and calls wake for
// each one this store's schema sent, until the connection fails or ctx ends (see changenotify.go).
// wake is also called once the listener is established, for whatever committed before it was.
//
// The listening is done on the driver's own connection, which database/sql has no verb for, and
// the connection is always handed back as bad so the pool closes it rather than reusing a session
// that is still subscribed. It reports whether LISTEN took effect.
func (d *DB) awaitChangeNotifications(ctx context.Context, conn *sql.Conn, wake func()) (bool, error) {
	established := false

	err := conn.Raw(func(driverConn any) error {
		pgxConn, ok := driverConn.(*stdlib.Conn)
		if !ok {

			return fmt.Errorf("%w: listening needs a pgx connection, got %T", sqldriver.ErrBadConn, driverConn)
		}

		listener := pgxConn.Conn()

		var schema string

		if err := listener.QueryRow(ctx, `SELECT current_schema()`).Scan(&schema); err != nil {

			return fmt.Errorf("%w: reading the listener's schema: %w", sqldriver.ErrBadConn, err)
		}

		if _, err := listener.Exec(ctx, `LISTEN `+changeNotifyChannel); err != nil {

			return fmt.Errorf("%w: listening for changes: %w", sqldriver.ErrBadConn, err)
		}

		established = true

		log.Debugf("watch: listening for the change log's notifications in schema %s", schema)

		wake()

		for {
			notification, err := listener.WaitForNotification(ctx)
			if err != nil {

				return fmt.Errorf("%w: waiting for a change: %w", sqldriver.ErrBadConn, err)
			}

			if notification.Payload == schema {
				wake()
			}
		}
	})

	return established, err
}
