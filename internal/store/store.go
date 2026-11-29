// Package store は、machineに1つのSQLite（state.db）である。
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"

	_ "modernc.org/sqlite"

	"github.com/taknya/slotctl/internal/ports"
)

// DBName は、状態のfile名。
const DBName = "state.db"

// schemaVersion は、state.dbのschemaの版（PRAGMA user_version）。
// 1はv0.1.0（leaseが(project, slot)で決まる）。2はpoolを持つ。3はprojectを名前だけで識別する。
// leases.down_started_at（down中の印）は、既定値0の列を足すだけの互換な変更なので、版は3のままにする。
// 古い版のslotctlも同じstate.dbを使い続けられる（その版はこの列を知らず、downの間もtransactionを握る）。
const schemaVersion = 3

// projects.port_baseはprojectの最初のpool用に確保する帯。各poolの帯はpool_bandsに記録する。
const schemaSQL = `
CREATE TABLE projects (
	name TEXT PRIMARY KEY,
	port_base INTEGER NOT NULL
);
CREATE TABLE pool_bands (
	project TEXT NOT NULL,
	pool TEXT NOT NULL,
	port_base INTEGER NOT NULL,
	PRIMARY KEY (project, pool)
);
CREATE TABLE leases (
	project TEXT NOT NULL,
	pool TEXT NOT NULL,
	slot INTEGER NOT NULL,
	holder TEXT NOT NULL,
	acquired_at INTEGER NOT NULL,
	renewed_at INTEGER NOT NULL,
	expires_at INTEGER NOT NULL,
	down_started_at INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (project, pool, slot)
);
`

// addDownStartedAtSQL は、v0.7.0で足した列である。0はdown中でない。
const addDownStartedAtSQL = `ALTER TABLE leases ADD COLUMN down_started_at INTEGER NOT NULL DEFAULT 0;`

// migrateV1SQL は、v0.1.0のstate.dbを引き継ぐ。既存のleaseは既定poolのもの、port帯（projects.port_base）は既定poolの帯のまま。
const migrateV1SQL = `
CREATE TABLE pool_bands (
	project TEXT NOT NULL,
	pool TEXT NOT NULL,
	port_base INTEGER NOT NULL,
	PRIMARY KEY (project, pool)
);
CREATE TABLE leases_v2 (
	project TEXT NOT NULL,
	pool TEXT NOT NULL,
	slot INTEGER NOT NULL,
	holder TEXT NOT NULL,
	acquired_at INTEGER NOT NULL,
	renewed_at INTEGER NOT NULL,
	expires_at INTEGER NOT NULL,
	PRIMARY KEY (project, pool, slot)
);
INSERT INTO leases_v2(project, pool, slot, holder, acquired_at, renewed_at, expires_at)
	SELECT project, 'default', slot, holder, acquired_at, renewed_at, expires_at FROM leases;
DROP TABLE leases;
ALTER TABLE leases_v2 RENAME TO leases;
`

// migrateV2SQL は、projectとrepositoryの結びつきを捨てる。port帯とleaseは保つ。
const migrateV2SQL = `ALTER TABLE projects DROP COLUMN repo;`

// Lease は、枠の貸し出しである。時刻はUnix秒。
type Lease struct {
	Project    string
	Pool       string
	Slot       int
	Holder     string
	AcquiredAt int64
	RenewedAt  int64
	ExpiresAt  int64
	// DownStartedAt は、downを始めた時刻（Unix秒）。0ならdown中でない。
	// downはtransactionの外で走るので、走っている間はこの印で他のprocessから守る。
	DownStartedAt int64
}

// Store は、state.dbを開いたものである。
type Store struct{ db *sql.DB }

// Open は、dirのstate.dbを開く。transactionは常にBEGIN IMMEDIATEで始まり、複数のprocessから安全に使える。
func Open(dir string) (*Store, error) {
	// 借り手のpathを持つので、同じmachineの他の利用者から読めないようにする
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	// SQLiteに作らせると0644になるので、先に空のfileを0600で作る（journalもこの権限に合わせて作られる）
	f, err := os.OpenFile(filepath.Join(dir, DBName), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	f.Close()
	q := url.Values{}
	q.Add("_pragma", "busy_timeout(15000)")
	q.Set("_txlock", "immediate")
	u := url.URL{Scheme: "file", Path: filepath.Join(dir, DBName), RawQuery: q.Encode()}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db}
	if err := s.migrate(context.Background()); err != nil {
		db.Close()
		return nil, fmt.Errorf("state.db を準備できません: %w", err)
	}
	return s, nil
}

// Close は、state.dbを閉じる。
func (s *Store) Close() error { return s.db.Close() }

// migrate は、schemaを今の版にする。版の確認から更新までを1つのtransactionで行い、
// 複数のprocessが同時に開いても、移行は1回だけ走る。
func (s *Store) migrate(ctx context.Context) error {
	// 今の版なら、書き込みのlockを取らずに済ませる（renewなどの速さを保つ）。
	var cur int
	if err := s.db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&cur); err != nil {
		return err
	}
	if cur == schemaVersion {
		has, err := s.hasDownStartedAt(ctx)
		if err != nil || has {
			return err
		}
	}
	return s.Tx(ctx, func(tx *sql.Tx) error {
		var v int
		if err := tx.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&v); err != nil {
			return err
		}
		switch {
		case v == schemaVersion:
			// 版は同じで、down_started_atの列だけが無いstate.dbに足す（他のprocessが先に足したかもしれない）。
			has, err := hasColumn(ctx, tx, "leases", "down_started_at")
			if err != nil || has {
				return err
			}
			_, err = tx.ExecContext(ctx, addDownStartedAtSQL)
			return err
		case v > schemaVersion:
			return fmt.Errorf("state.db は新しい版のslotctlが作ったものです（schema %d、この版は%d）", v, schemaVersion)
		case v == 0:
			if _, err := tx.ExecContext(ctx, schemaSQL); err != nil {
				return err
			}
		default:
			// 古い版から順に、今の版まで移行する。
			for _, step := range []struct {
				from int
				sql  string
			}{{1, migrateV1SQL}, {2, migrateV2SQL}} {
				if v > step.from {
					continue
				}
				if _, err := tx.ExecContext(ctx, step.sql); err != nil {
					return err
				}
			}
		}
		if v != 0 {
			has, err := hasColumn(ctx, tx, "leases", "down_started_at")
			if err != nil {
				return err
			}
			if !has {
				if _, err := tx.ExecContext(ctx, addDownStartedAtSQL); err != nil {
					return err
				}
			}
		}
		_, err := tx.ExecContext(ctx, fmt.Sprintf(`PRAGMA user_version = %d`, schemaVersion))
		return err
	})
}

type queryRower interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func hasColumn(ctx context.Context, q queryRower, table, column string) (bool, error) {
	var n int
	err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?`, table, column).Scan(&n)
	return n > 0, err
}

// hasDownStartedAt は、書き込みのlockを取らずに列の有無を見る（renewなどの速さを保つ）。
func (s *Store) hasDownStartedAt(ctx context.Context) (bool, error) {
	return hasColumn(ctx, s.db, "leases", "down_started_at")
}

// Tx は、BEGIN IMMEDIATEのtransactionでfnを実行する。fnがerrorを返したらrollbackする。
func (s *Store) Tx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

// EnsureProject は、projectを記録して、そのport帯の先頭を返す。
// 初めてのprojectには、portStartから1000ずつ空いている帯を割り当てる。
// projectは名前だけで識別する。どのrepositoryから呼ばれたかは問わない。
func EnsureProject(ctx context.Context, tx *sql.Tx, name string, portStart int) (int, error) {
	var base int
	err := tx.QueryRowContext(ctx, `SELECT port_base FROM projects WHERE name = ?`, name).Scan(&base)
	if err == nil {
		return base, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	base, err = allocateBand(ctx, tx, portStart)
	if err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO projects(name, port_base) VALUES (?, ?)`, name, base); err != nil {
		return 0, err
	}
	return base, nil
}

// allocateBand は、projectの予約と全poolを含め、machineで空いている帯を探す。
func allocateBand(ctx context.Context, tx *sql.Tx, portStart int) (int, error) {
	rows, err := tx.QueryContext(ctx, `SELECT port_base FROM projects UNION SELECT port_base FROM pool_bands`)
	if err != nil {
		return 0, err
	}
	used := map[int]bool{}
	for rows.Next() {
		var b int
		if err := rows.Scan(&b); err != nil {
			rows.Close()
			return 0, err
		}
		used[b] = true
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()
	base := portStart
	for used[base] {
		base += ports.BandSize
	}
	if base+ports.BandSize-1 > ports.Max {
		return 0, fmt.Errorf("portの帯が足りません（%dから始めて%dを超えます）", portStart, ports.Max)
	}
	return base, nil
}

// EnsurePoolBand は、poolの帯を返す。最初のpoolにはprojectの予約、以降は空いている帯を記録する。
func EnsurePoolBand(ctx context.Context, tx *sql.Tx, project, pool string, portStart int) (int, error) {
	var base int
	err := tx.QueryRowContext(ctx, `SELECT port_base FROM pool_bands WHERE project = ? AND pool = ?`, project, pool).Scan(&base)
	if err == nil {
		return base, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	var projectBase int
	if err := tx.QueryRowContext(ctx, `SELECT port_base FROM projects WHERE name = ?`, project).Scan(&projectBase); err != nil {
		return 0, err
	}
	var used int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM pool_bands WHERE port_base = ?`, projectBase).Scan(&used); err != nil {
		return 0, err
	}
	base = projectBase
	err = nil
	if used > 0 {
		base, err = allocateBand(ctx, tx, portStart)
	}
	if err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO pool_bands(project, pool, port_base) VALUES (?, ?, ?)`, project, pool, base); err != nil {
		return 0, err
	}
	return base, nil
}

// ProjectBase は、記録済みのprojectのport帯の先頭を返す。未記録ならfoundがfalse。
func ProjectBase(ctx context.Context, tx *sql.Tx, name string) (base int, found bool, err error) {
	err = tx.QueryRowContext(ctx, `SELECT port_base FROM projects WHERE name = ?`, name).Scan(&base)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	return base, err == nil, err
}

// LeaseColumns は、leasesの列。
const LeaseColumns = `project, pool, slot, holder, acquired_at, renewed_at, expires_at, down_started_at`

// insertColumns は、InsertLeaseが書く列。down_started_atは既定値0（down中でない）にする。
const insertColumns = `project, pool, slot, holder, acquired_at, renewed_at, expires_at`

func scanLease(row interface{ Scan(...any) error }) (Lease, error) {
	var l Lease
	err := row.Scan(&l.Project, &l.Pool, &l.Slot, &l.Holder, &l.AcquiredAt, &l.RenewedAt, &l.ExpiresAt, &l.DownStartedAt)
	return l, err
}

func queryLeases(ctx context.Context, tx *sql.Tx, where string, args ...any) ([]Lease, error) {
	rows, err := tx.QueryContext(ctx, `SELECT `+LeaseColumns+` FROM leases WHERE `+where+` ORDER BY pool, slot`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Lease
	for rows.Next() {
		l, err := scanLease(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// LeasesOf は、projectの全poolの全leaseを、poolの名前・枠の番号順に返す。
func LeasesOf(ctx context.Context, tx *sql.Tx, project string) ([]Lease, error) {
	return queryLeases(ctx, tx, `project = ?`, project)
}

// LeasesOfPool は、poolの全leaseを枠の番号順に返す。
func LeasesOfPool(ctx context.Context, tx *sql.Tx, project, pool string) ([]Lease, error) {
	return queryLeases(ctx, tx, `project = ? AND pool = ?`, project, pool)
}

// LeasesOfHolder は、holderの全poolのleaseを、poolの名前順に返す。
func LeasesOfHolder(ctx context.Context, tx *sql.Tx, project, holder string) ([]Lease, error) {
	return queryLeases(ctx, tx, `project = ? AND holder = ?`, project, holder)
}

// LeaseOfHolder は、holderのpoolのleaseを返す。無ければnil。
func LeaseOfHolder(ctx context.Context, tx *sql.Tx, project, pool, holder string) (*Lease, error) {
	l, err := scanLease(tx.QueryRowContext(ctx,
		`SELECT `+LeaseColumns+` FROM leases WHERE project = ? AND pool = ? AND holder = ?`, project, pool, holder))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &l, nil
}

// InsertLease は、leaseを作る。
func InsertLease(ctx context.Context, tx *sql.Tx, l Lease) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO leases(`+insertColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		l.Project, l.Pool, l.Slot, l.Holder, l.AcquiredAt, l.RenewedAt, l.ExpiresAt)
	return err
}

// TransferLease は、枠のleaseを新しいholderへ譲る。
func TransferLease(ctx context.Context, tx *sql.Tx, l Lease) error {
	_, err := tx.ExecContext(ctx,
		`UPDATE leases SET holder = ?, acquired_at = ?, renewed_at = ?, expires_at = ? WHERE project = ? AND pool = ? AND slot = ?`,
		l.Holder, l.AcquiredAt, l.RenewedAt, l.ExpiresAt, l.Project, l.Pool, l.Slot)
	return err
}

// ExtendLease は、枠のleaseのハートビートと期限を更新する。
func ExtendLease(ctx context.Context, tx *sql.Tx, project, pool string, slot int, renewedAt, expiresAt int64) error {
	_, err := tx.ExecContext(ctx, `UPDATE leases SET renewed_at = ?, expires_at = ? WHERE project = ? AND pool = ? AND slot = ?`,
		renewedAt, expiresAt, project, pool, slot)
	return err
}

// ExtendHolder は、holderの全poolのleaseの期限を更新する。leaseが無ければ何もしない。
func ExtendHolder(ctx context.Context, tx *sql.Tx, project, holder string, renewedAt, expiresAt int64) error {
	_, err := tx.ExecContext(ctx, `UPDATE leases SET renewed_at = ?, expires_at = ? WHERE project = ? AND holder = ?`,
		renewedAt, expiresAt, project, holder)
	return err
}

// DeleteLease は、そのleaseがまだ同じ貸し出しであるときだけ消す。
func DeleteLease(ctx context.Context, tx *sql.Tx, l Lease) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM leases WHERE project = ? AND pool = ? AND slot = ? AND holder = ? AND acquired_at = ?`,
		l.Project, l.Pool, l.Slot, l.Holder, l.AcquiredAt)
	return err
}

// MarkDowning は、そのleaseがまだ同じ貸し出しであるときだけ、down中の印（startedAt）を付ける。
func MarkDowning(ctx context.Context, tx *sql.Tx, l Lease, startedAt int64) error {
	_, err := tx.ExecContext(ctx, `UPDATE leases SET down_started_at = ? WHERE project = ? AND pool = ? AND slot = ? AND holder = ? AND acquired_at = ?`,
		startedAt, l.Project, l.Pool, l.Slot, l.Holder, l.AcquiredAt)
	return err
}

// ClearDowning は、自分が付けた印（l.DownStartedAt）がまだ残っているときだけ消す。
// 古い印を見て別のprocessがやり直していたら、その印は消さない。
func ClearDowning(ctx context.Context, tx *sql.Tx, l Lease) error {
	_, err := tx.ExecContext(ctx, `UPDATE leases SET down_started_at = 0 WHERE project = ? AND pool = ? AND slot = ? AND holder = ? AND acquired_at = ? AND down_started_at = ?`,
		l.Project, l.Pool, l.Slot, l.Holder, l.AcquiredAt, l.DownStartedAt)
	return err
}
