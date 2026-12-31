// Package store keeps the service's record in Postgres: sandboxes, pods and
// snapshots. Every replica reads and writes it; a change in flight is owned
// by one replica at a time through a lease on its row (op_owner, op_until),
// taken with FOR UPDATE SKIP LOCKED, so a replica that dies leaves the work
// to another once the lease runs out.
package store

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
)

//go:embed migrations/*.sql
var migrations embed.FS

// Sandbox states, as OpenSandbox names them.
const (
	Pending    = "Pending"
	Running    = "Running"
	Pausing    = "Pausing"
	Paused     = "Paused"
	Resuming   = "Resuming"
	Stopping   = "Stopping"
	Terminated = "Terminated"
	Failed     = "Failed"
)

// Transitional states are worked on by a replica holding the row's lease.
var Transitional = []string{Pending, Pausing, Resuming, Stopping}

// Snapshot states and kinds.
const (
	SnapCreating = "Creating"
	SnapReady    = "Ready"
	SnapFailed   = "Failed"
	SnapDeleting = "Deleting"

	KindClient = "client"
	KindPause  = "pause"
)

// Pod phases.
const (
	PodStarting = "starting"
	PodReady    = "ready"
	PodBound    = "bound"
	PodDeleting = "deleting"
)

// ErrNotFound is returned for a row that does not exist (or is not the
// client's).
var ErrNotFound = errors.New("not found")

type Store struct{ db *pgxpool.Pool }

// ApplicationName is the application_name of every connection the service
// makes (from v0.3.0), whatever the database URL says: UpgradeGuard tells
// replicas of this service from older ones and other clients by it.
const ApplicationName = "sandbox-service"

// Open connects and applies the migrations.
func Open(ctx context.Context, url string) (*Store, error) {
	return open(ctx, url, -1)
}

// open migrates up to version, or all the way with -1 (tests stop early).
func open(ctx context.Context, url string, version int64) (*Store, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("database url: %w", err)
	}
	cfg.ConnConfig.RuntimeParams["application_name"] = ApplicationName
	db, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if err := db.Ping(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("database: %w", err)
	}
	sqldb := stdlib.OpenDBFromPool(db)
	defer sqldb.Close()
	if err := migrate(ctx, sqldb, version); err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db: db}, nil
}

func migrate(ctx context.Context, db *sql.DB, version int64) error {
	p, err := goose.NewProvider(goose.DialectPostgres, db, mustSub(migrations, "migrations"),
		goose.WithSessionLocker(newLocker()))
	if err != nil {
		return err
	}
	if version >= 0 {
		_, err = p.UpTo(ctx, version)
	} else {
		_, err = p.Up(ctx)
	}
	if err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	return nil
}

func (s *Store) Close() { s.db.Close() }

// Ping checks the database answers.
func (s *Store) Ping(ctx context.Context) error { return s.db.Ping(ctx) }

// ---- sandboxes ----------------------------------------------------------

// IdlePolicy is OpenSandbox's lifecycle.idlePolicy.
type IdlePolicy struct {
	IdleTimeoutSeconds int          `json:"idleTimeoutSeconds,omitempty"`
	OnIdle             string       `json:"onIdle,omitempty"`
	WakeOnAccess       *bool        `json:"wakeOnAccess,omitempty"`
	ActiveProbe        *ActiveProbe `json:"activeProbe,omitempty"`
}

// Wakes reports whether traffic may wake the sandbox.
func (p *IdlePolicy) Wakes() bool {
	return p != nil && (p.WakeOnAccess == nil || *p.WakeOnAccess)
}

type ActiveProbe struct {
	Port           int    `json:"port"`
	Path           string `json:"path"`
	TimeoutSeconds int    `json:"timeoutSeconds,omitempty"`
}

// RenewalPolicy is OpenSandbox's lifecycle.renewalPolicy.
type RenewalPolicy struct {
	ExtendSeconds int `json:"extendSeconds"`
}

type Sandbox struct {
	ID              string
	Client          string
	Runtime         string
	State           string
	Reason          string
	Message         string
	Metadata        map[string]string
	EnvSealed       []byte
	IdlePolicy      *IdlePolicy
	RenewalPolicy   *RenewalPolicy
	RestoreSnapshot string
	Generation      int
	Revision        int64
	Pod             string
	Namespace       string
	PodIP           string
	Attempts        int
	AutoPause       bool
	// EgressDomains are the domains the sandbox may reach (lower case, no
	// trailing dot; "*.a.com" for any subdomain of a.com). Empty reaches none.
	EgressDomains []string
	// Image, when set, is what the workload container runs instead of the
	// runtime's.
	Image          *WorkloadImage
	CreatedAt      time.Time
	ExpiresAt      *time.Time
	PausedAt       *time.Time
	TransitionAt   time.Time
	LastActivityAt time.Time
	RenewedAt      *time.Time
	EndedAt        *time.Time
	// Lease is the lease token of a claim (ClaimOps); empty otherwise.
	Lease string
}

// WorkloadImage is a sandbox's own workload: URI "" is the runtime's image
// with this entrypoint.
type WorkloadImage struct {
	URI        string   `json:"uri,omitempty"`
	Entrypoint []string `json:"entrypoint"`
}

const sandboxCols = `id, client, runtime, state, reason, message, metadata, env_sealed, idle_policy,
	renewal_policy, coalesce(restore_snapshot, ''), generation, coalesce(pod, ''), coalesce(namespace, ''),
	coalesce(pod_ip, ''), attempts, auto_pause, created_at, expires_at, paused_at, transition_at,
	last_activity_at, renewed_at, ended_at, egress_domains, image, revision`

func scanSandbox(row pgx.Row) (*Sandbox, error) {
	var sb Sandbox
	var meta, idle, renew, egress, image []byte
	err := row.Scan(&sb.ID, &sb.Client, &sb.Runtime, &sb.State, &sb.Reason, &sb.Message, &meta, &sb.EnvSealed,
		&idle, &renew, &sb.RestoreSnapshot, &sb.Generation, &sb.Pod, &sb.Namespace, &sb.PodIP, &sb.Attempts,
		&sb.AutoPause, &sb.CreatedAt, &sb.ExpiresAt, &sb.PausedAt, &sb.TransitionAt, &sb.LastActivityAt,
		&sb.RenewedAt, &sb.EndedAt, &egress, &image, &sb.Revision)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	sb.Metadata = map[string]string{}
	_ = json.Unmarshal(meta, &sb.Metadata)
	sb.EgressDomains = []string{}
	_ = json.Unmarshal(egress, &sb.EgressDomains)
	if len(image) > 0 && string(image) != "null" {
		sb.Image = &WorkloadImage{}
		_ = json.Unmarshal(image, sb.Image)
	}
	if len(idle) > 0 && string(idle) != "null" {
		sb.IdlePolicy = &IdlePolicy{}
		_ = json.Unmarshal(idle, sb.IdlePolicy)
	}
	if len(renew) > 0 && string(renew) != "null" {
		sb.RenewalPolicy = &RenewalPolicy{}
		_ = json.Unmarshal(renew, sb.RenewalPolicy)
	}
	return &sb, nil
}

func jsonOrNil(v any, isNil bool) []byte {
	if isNil {
		return nil
	}
	b, _ := json.Marshal(v)
	return b
}

// InsertSandbox records a new sandbox. With an idempotency key already used
// by the client, it inserts nothing and returns the earlier sandbox.
func (s *Store) InsertSandbox(ctx context.Context, sb *Sandbox, idemKey string) (*Sandbox, error) {
	var out *Sandbox
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if idemKey != "" {
			var id string
			err := tx.QueryRow(ctx, `SELECT sandbox_id FROM idempotency WHERE client = $1 AND key = $2`, sb.Client, idemKey).Scan(&id)
			if err == nil {
				got, err := scanSandbox(tx.QueryRow(ctx, `SELECT `+sandboxCols+` FROM sandboxes WHERE id = $1`, id))
				out = got
				return err
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}
		err := insertSandbox(ctx, tx, sb)
		if err != nil {
			return err
		}
		if idemKey != "" {
			if _, err := tx.Exec(ctx, `INSERT INTO idempotency (client, key, sandbox_id, created_at) VALUES ($1,$2,$3,$4)`,
				sb.Client, idemKey, sb.ID, sb.CreatedAt); err != nil {
				return err
			}
		}
		out = sb
		return nil
	})
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.Code == "23505" && idemKey != "" {
		// A concurrent create with the same key won; return its sandbox.
		return s.InsertSandbox(ctx, sb, idemKey)
	}
	return out, err
}

func insertSandbox(ctx context.Context, tx pgx.Tx, sb *Sandbox) error {
	meta, _ := json.Marshal(sb.Metadata)
	egress, _ := json.Marshal(append([]string{}, sb.EgressDomains...))
	return tx.QueryRow(ctx, `INSERT INTO sandboxes (id, client, runtime, state, reason, message, metadata, env_sealed,
			idle_policy, renewal_policy, restore_snapshot, generation, created_at, expires_at, transition_at, last_activity_at,
			egress_domains, image)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,nullif($11,''),0,$12,$13,$12,$12,$14,$15) RETURNING revision`,
		sb.ID, sb.Client, sb.Runtime, sb.State, sb.Reason, sb.Message, meta, sb.EnvSealed,
		jsonOrNil(sb.IdlePolicy, sb.IdlePolicy == nil), jsonOrNil(sb.RenewalPolicy, sb.RenewalPolicy == nil),
		sb.RestoreSnapshot, sb.CreatedAt, sb.ExpiresAt, egress, jsonOrNil(sb.Image, sb.Image == nil)).Scan(&sb.Revision)
}

// GetSandbox reads a sandbox; with client set, only that client's.
func (s *Store) GetSandbox(ctx context.Context, id, client string) (*Sandbox, error) {
	sb, err := scanSandbox(s.db.QueryRow(ctx, `SELECT `+sandboxCols+` FROM sandboxes WHERE id = $1`, id))
	if err != nil {
		return nil, err
	}
	if client != "" && sb.Client != client {
		return nil, ErrNotFound
	}
	return sb, nil
}

// SandboxAt finds the Running sandbox whose bound pod has this address in
// namespace ns, read fresh. Anything else, including more than one match,
// is ErrNotFound.
func (s *Store) SandboxAt(ctx context.Context, ns, ip string) (*Sandbox, error) {
	rows, err := s.db.Query(ctx, `SELECT `+sandboxCols+` FROM sandboxes s
		WHERE s.namespace = $1 AND s.pod_ip = $2 AND s.state = 'Running'
		AND EXISTS (SELECT 1 FROM pods p WHERE p.name = s.pod AND p.namespace = s.namespace
			AND p.sandbox_id = s.id AND p.phase = 'bound' AND p.ip = s.pod_ip)
		LIMIT 2`, ns, ip)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var found []*Sandbox
	for rows.Next() {
		sb, err := scanSandbox(rows)
		if err != nil {
			return nil, err
		}
		found = append(found, sb)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(found) != 1 {
		return nil, ErrNotFound
	}
	return found[0], nil
}

// SandboxOnPod finds the Running sandbox bound to the pod, read fresh;
// ErrNotFound otherwise (a warm pod, a pod of an earlier generation).
func (s *Store) SandboxOnPod(ctx context.Context, pod string) (*Sandbox, error) {
	return scanSandbox(s.db.QueryRow(ctx, `SELECT `+sandboxCols+` FROM sandboxes s
		WHERE s.pod = $1 AND s.state = 'Running'
		AND EXISTS (SELECT 1 FROM pods p WHERE p.name = s.pod AND p.namespace = s.namespace
			AND p.sandbox_id = s.id AND p.phase = 'bound' AND p.ip = s.pod_ip)`, pod))
}

// ListSandboxes pages through a client's sandboxes, newest first.
func (s *Store) ListSandboxes(ctx context.Context, client string, states []string, meta map[string]string, page, size int) ([]*Sandbox, int, error) {
	where := []string{"client = $1"}
	args := []any{client}
	if len(states) > 0 {
		args = append(args, states)
		where = append(where, fmt.Sprintf("state = ANY($%d)", len(args)))
	}
	if len(meta) > 0 {
		b, _ := json.Marshal(meta)
		args = append(args, b)
		where = append(where, fmt.Sprintf("metadata @> $%d", len(args)))
	}
	w := strings.Join(where, " AND ")
	var total int
	if err := s.db.QueryRow(ctx, `SELECT count(*) FROM sandboxes WHERE `+w, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	args = append(args, size, (page-1)*size)
	rows, err := s.db.Query(ctx, `SELECT `+sandboxCols+` FROM sandboxes WHERE `+w+
		fmt.Sprintf(` ORDER BY created_at DESC, id LIMIT $%d OFFSET $%d`, len(args)-1, len(args)), args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []*Sandbox
	for rows.Next() {
		sb, err := scanSandbox(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, sb)
	}
	return out, total, rows.Err()
}

// SandboxesIn lists every sandbox in the given states.
func (s *Store) SandboxesIn(ctx context.Context, states ...string) ([]*Sandbox, error) {
	rows, err := s.db.Query(ctx, `SELECT `+sandboxCols+` FROM sandboxes WHERE state = ANY($1)`, states)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Sandbox
	for rows.Next() {
		sb, err := scanSandbox(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sb)
	}
	return out, rows.Err()
}

// PatchMetadata merges patch into a sandbox's metadata; a nil value
// removes the key.
func (s *Store) PatchMetadata(ctx context.Context, id, client string, patch map[string]*string) (*Sandbox, error) {
	var out *Sandbox
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		sb, err := scanSandbox(tx.QueryRow(ctx, `SELECT `+sandboxCols+` FROM sandboxes WHERE id = $1 AND client = $2 FOR UPDATE`, id, client))
		if err != nil {
			return err
		}
		out = sb
		return patchMetadata(ctx, tx, sb, patch)
	})
	return out, err
}

func patchMetadata(ctx context.Context, tx pgx.Tx, sb *Sandbox, patch map[string]*string) error {
	for k, v := range patch {
		if v == nil {
			delete(sb.Metadata, k)
		} else {
			sb.Metadata[k] = *v
		}
	}
	b, _ := json.Marshal(sb.Metadata)
	if _, err := tx.Exec(ctx, `UPDATE sandboxes SET metadata = $2 WHERE id = $1`, sb.ID, b); err != nil {
		return err
	}
	return nil
}

// Transition moves a sandbox from one of from to to, releasing any lease;
// false when it was not in one of from.
func (s *Store) Transition(ctx context.Context, id, client string, from []string, to, reason, message string, autoPause bool) (bool, error) {
	tag, err := s.db.Exec(ctx, `UPDATE sandboxes SET state = $3, reason = $4, message = $5, auto_pause = $6,
		transition_at = now(), op_owner = NULL, op_until = NULL
		WHERE id = $1 AND ($2 = '' OR client = $2) AND state = ANY($7)`, id, client, to, reason, message, autoPause, from)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// SweepTransition applies an idle or expiry decision only to the observation
// that prompted it. A probe may outlive a whole pause and resume cycle.
func (s *Store) SweepTransition(ctx context.Context, sb *Sandbox, to, reason, message string) (bool, error) {
	tag, err := s.db.Exec(ctx, `UPDATE sandboxes SET state=$2, reason=$3, message=$4, auto_pause=$5,
  transition_at=now(), op_owner=NULL, op_until=NULL
  WHERE id=$1 AND state=$6 AND revision=$7 AND expires_at IS NOT DISTINCT FROM $8
  AND (NOT $5 OR last_activity_at=$9)`, sb.ID, to, reason, message, to == Pausing, sb.State, sb.Revision, sb.ExpiresAt, sb.LastActivityAt)
	return tag.RowsAffected() == 1, err
}

// SetExpiry sets a sandbox's expiry.
func (s *Store) SetExpiry(ctx context.Context, id, client string, at time.Time) (bool, error) {
	tag, err := s.db.Exec(ctx, `UPDATE sandboxes SET expires_at = $3 WHERE id = $1 AND client = $2
		AND state <> ALL($4)`, id, client, at, []string{Terminated, Stopping})
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// ClaimOps takes the lease of up to limit sandboxes in a transitional
// state that no live replica holds. Each claim gets its own lease token,
// owner plus a random suffix, in Sandbox.Lease: a request that changes the
// state clears the lease, so a worker still holding the old token can no
// longer write.
func (s *Store) ClaimOps(ctx context.Context, owner string, lease time.Duration, limit int) ([]*Sandbox, error) {
	var out []*Sandbox
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+sandboxCols+` FROM sandboxes
			WHERE state = ANY($1) AND (op_until IS NULL OR op_until < now())
			ORDER BY transition_at LIMIT $2 FOR UPDATE SKIP LOCKED`, Transitional, limit)
		if err != nil {
			return err
		}
		for rows.Next() {
			sb, err := scanSandbox(rows)
			if err != nil {
				rows.Close()
				return err
			}
			out = append(out, sb)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, sb := range out {
			sb.Lease = owner + "/" + randomSuffix()
			if _, err := tx.Exec(ctx, `UPDATE sandboxes SET op_owner = $2, op_until = now() + $3::interval WHERE id = $1`,
				sb.ID, sb.Lease, lease.String()); err != nil {
				return err
			}
		}
		return nil
	})
	return out, err
}

// ReleaseOp gives a lease up at once, so the next claim may take the row.
func (s *Store) ReleaseOp(ctx context.Context, id, lease string) error {
	_, err := s.db.Exec(ctx, `UPDATE sandboxes SET op_owner = NULL, op_until = NULL WHERE id = $1 AND op_owner = $2`, id, lease)
	return err
}

// ExtendOp keeps a lease; false when another replica took it.
func (s *Store) ExtendOp(ctx context.Context, id, owner string, lease time.Duration) (bool, error) {
	tag, err := s.db.Exec(ctx, `UPDATE sandboxes SET op_until = now() + $3::interval WHERE id = $1 AND op_owner = $2`,
		id, owner, lease.String())
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// ErrLostLease is returned when another replica took over a sandbox.
var ErrLostLease = errors.New("store: lease lost")

// SaveOp writes what a replica holding the lease changed. release ends the
// lease (the sandbox reached a stable state). A state change sets
// transition_at. Expiry belongs to renewals and may have changed since claim.
func (s *Store) SaveOp(ctx context.Context, sb *Sandbox, owner string, release bool) error {
	tag, err := s.db.Exec(ctx, `UPDATE sandboxes SET
		transition_at = CASE WHEN state <> $2 THEN now() ELSE transition_at END,
		state = $2, reason = $3, message = $4, restore_snapshot = nullif($5, ''), generation = $6,
		pod = nullif($7, ''), namespace = nullif($8, ''), pod_ip = nullif($9, ''), attempts = $10,
		paused_at = $11, ended_at = $12,
		last_activity_at = CASE WHEN $2 = 'Running' AND state <> 'Running' THEN now() ELSE last_activity_at END,
		op_owner = CASE WHEN $13 THEN NULL ELSE op_owner END,
		op_until = CASE WHEN $13 THEN NULL ELSE op_until END
		WHERE id = $1 AND op_owner = $14`,
		sb.ID, sb.State, sb.Reason, sb.Message, sb.RestoreSnapshot, sb.Generation, sb.Pod, sb.Namespace, sb.PodIP,
		sb.Attempts, sb.PausedAt, sb.EndedAt, release, owner)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrLostLease
	}
	return nil
}

// RecordPodLoss preserves the first diagnosis before deleting the Pod.
// The sandbox still occupies capacity until a later GET proves absence.
func (s *Store) RecordPodLoss(ctx context.Context, sb *Sandbox, reason, message string) (bool, error) {
	tag, err := s.db.Exec(ctx, `UPDATE sandboxes SET reason=$5, message=$6, pod_ip=NULL, revision=revision+1
  WHERE id=$1 AND generation=$2 AND pod=$3 AND revision=$4 AND state='Running' AND reason<>$5`,
		sb.ID, sb.Generation, sb.Pod, sb.Revision, reason, message)
	return tag.RowsAffected() == 1, err
}

// FailRunning marks a running sandbox failed (its pod was lost), unless it
// moved on meanwhile.
func (s *Store) FailRunning(ctx context.Context, id string, generation int, reason, message string) (bool, error) {
	tag, err := s.db.Exec(ctx, `UPDATE sandboxes SET state = 'Failed', reason = $3, message = $4, transition_at = now(),
		pod = NULL, pod_ip = NULL, op_owner = NULL, op_until = NULL
		WHERE id = $1 AND generation = $2 AND state = 'Running'`, id, generation, reason, message)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// RecordActivity raises last_activity_at of each sandbox to its time.
func (s *Store) RecordActivity(ctx context.Context, at map[string]time.Time) error {
	if len(at) == 0 {
		return nil
	}
	ids := make([]string, 0, len(at))
	ts := make([]time.Time, 0, len(at))
	for id, t := range at {
		ids = append(ids, id)
		ts = append(ts, t)
	}
	_, err := s.db.Exec(ctx, `UPDATE sandboxes s SET last_activity_at = greatest(s.last_activity_at, a.t)
		FROM unnest($1::text[], $2::timestamptz[]) AS a(id, t) WHERE s.id = a.id`, ids, ts)
	return err
}

// Renew moves the expiry of a renew-on-access sandbox forward, at most
// once a minute.
func (s *Store) Renew(ctx context.Context, id string, until time.Time) error {
	_, err := s.db.Exec(ctx, `UPDATE sandboxes SET expires_at = greatest(expires_at, $2), renewed_at = now()
		WHERE id = $1 AND renewal_policy IS NOT NULL AND state = ANY($3)
		AND (renewed_at IS NULL OR renewed_at < now() - interval '1 minute')`, id, until, []string{Running, Pausing, Resuming})
	return err
}

// PurgeEnded deletes terminated sandboxes that ended before t.
func (s *Store) PurgeEnded(ctx context.Context, t time.Time) error {
	_, err := s.db.Exec(ctx, `DELETE FROM sandboxes WHERE state = 'Terminated' AND ended_at < $1`, t)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(ctx, `DELETE FROM idempotency WHERE created_at < now() - interval '1 day'`)
	return err
}

// ---- pods ---------------------------------------------------------------

type Pod struct {
	Name            string
	Namespace       string
	Runtime         string
	Hash            string
	SandboxID       string
	Generation      int
	RestoreSnapshot string
	Phase           string
	IP              string
	Reason          string
	CreatedAt       time.Time
	ReadyAt         *time.Time
	Attempt         string `json:"-"`
	ObservedUID     string `json:"-"`
	ConfirmDue      bool   `json:"-"`
}

const podCols = `name, namespace, runtime, hash, coalesce(sandbox_id, ''), generation, coalesce(restore_snapshot, ''),
	phase, coalesce(ip, ''), reason, created_at, ready_at,coalesce(create_attempt,''),coalesce(observed_uid,''), coalesce(confirm_after<=clock_timestamp(),false)`

func scanPod(row pgx.Row) (*Pod, error) {
	var p Pod
	err := row.Scan(&p.Name, &p.Namespace, &p.Runtime, &p.Hash, &p.SandboxID, &p.Generation, &p.RestoreSnapshot,
		&p.Phase, &p.IP, &p.Reason, &p.CreatedAt, &p.ReadyAt, &p.Attempt, &p.ObservedUID, &p.ConfirmDue)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &p, err
}

// InsertPod records a pod before it is created in Kubernetes, so a replica
// that dies mid-create leaves a row the orphan sweep finds.
func (s *Store) InsertPod(ctx context.Context, p *Pod) error {
	return insertPod(ctx, s.db, p)
}

func insertPod(ctx context.Context, db interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}, p *Pod) error {
	_, err := db.Exec(ctx, `INSERT INTO pods (name, namespace, runtime, hash, sandbox_id, generation, restore_snapshot, phase, created_at)
		VALUES ($1,$2,$3,$4,nullif($5,''),$6,nullif($7,''),$8,$9)`,
		p.Name, p.Namespace, p.Runtime, p.Hash, p.SandboxID, p.Generation, p.RestoreSnapshot, p.Phase, p.CreatedAt)
	return err
}

// Pods lists every pod row.
func (s *Store) Pods(ctx context.Context) ([]*Pod, error) {
	rows, err := s.db.Query(ctx, `SELECT `+podCols+` FROM pods ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Pod
	for rows.Next() {
		p, err := scanPod(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// GetPod reads one pod row.
func (s *Store) GetPod(ctx context.Context, name string) (*Pod, error) {
	return scanPod(s.db.QueryRow(ctx, `SELECT `+podCols+` FROM pods WHERE name = $1`, name))
}

// PodReady marks a starting pod ready at ip.
func (s *Store) PodReady(ctx context.Context, name, ip string) error {
	_, err := s.db.Exec(ctx, `UPDATE pods SET phase = CASE WHEN phase = 'starting' THEN 'ready' ELSE phase END,
		ip = $2, ready_at = coalesce(ready_at, now()) WHERE name = $1`, name, ip)
	return err
}

// SetPodPhase sets a pod's phase and reason.
func (s *Store) SetPodPhase(ctx context.Context, name, phase, reason string) error {
	_, err := s.db.Exec(ctx, `UPDATE pods SET phase = $2, reason = $3 WHERE name = $1`, name, phase, reason)
	return err
}

// DeletePodRow forgets a pod that is gone.
func (s *Store) DeletePodRow(ctx context.Context, name string) error {
	_, err := s.db.Exec(ctx, `DELETE FROM pods WHERE name = $1`, name)
	return err
}

// ClaimWarmPod binds the oldest ready warm pod of the runtime's current
// template to a sandbox; nil when there is none.
func (s *Store) ClaimWarmPod(ctx context.Context, runtime, hash, sandbox string, generation int) (*Pod, error) {
	p, err := scanPod(s.db.QueryRow(ctx, `UPDATE pods SET sandbox_id = $3, generation = $4, phase = 'bound'
		WHERE name = (SELECT name FROM pods WHERE runtime = $1 AND hash = $2 AND phase = 'ready' AND sandbox_id IS NULL
			ORDER BY created_at LIMIT 1 FOR UPDATE SKIP LOCKED)
		RETURNING `+podCols, runtime, hash, sandbox, generation))
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	return p, err
}

// TakeSpare marks an unbound pod deleting, unless a sandbox took it
// meanwhile; false then.
func (s *Store) TakeSpare(ctx context.Context, name, why string) (bool, error) {
	tag, err := s.db.Exec(ctx, `UPDATE pods SET phase = 'deleting', reason = $2
		WHERE name = $1 AND sandbox_id IS NULL AND create_attempt IS NULL AND phase IN ('starting', 'ready')`, name, why)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// BindPod marks a pod made for a sandbox as bound.
func (s *Store) BindPod(ctx context.Context, name string) error {
	_, err := s.db.Exec(ctx, `UPDATE pods SET phase = 'bound' WHERE name = $1`, name)
	return err
}

// WithRuntimeLock runs fn while holding a transaction-scoped advisory lock
// for the runtime, so two replicas never top up the same warm pool at once.
// ok is false when another replica holds it.
func (s *Store) WithRuntimeLock(ctx context.Context, runtime string, fn func() error) (ok bool, err error) {
	err = pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtext('sandbox-service:warm:' || $1))`, runtime).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			return nil
		}
		return fn()
	})
	return ok, err
}

// ---- snapshots ----------------------------------------------------------

type Snapshot struct {
	ID           string
	Client       string
	Runtime      string
	SandboxID    string
	Kind         string
	Name         string
	State        string
	Reason       string
	Message      string
	ObjectKey    string
	Size         *int64
	SHA256       string
	CreatedAt    time.Time
	TransitionAt time.Time
	ExpiresAt    *time.Time
}

const snapCols = `id, client, runtime, sandbox_id, kind, name, state, reason, message, object_key, size_bytes,
	coalesce(sha256, ''), created_at, transition_at, expires_at`

func scanSnap(row pgx.Row) (*Snapshot, error) {
	var sn Snapshot
	err := row.Scan(&sn.ID, &sn.Client, &sn.Runtime, &sn.SandboxID, &sn.Kind, &sn.Name, &sn.State, &sn.Reason,
		&sn.Message, &sn.ObjectKey, &sn.Size, &sn.SHA256, &sn.CreatedAt, &sn.TransitionAt, &sn.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &sn, err
}

// InsertSnapshot records a snapshot to take. A client snapshot is refused
// (returns the running one) while another of the same sandbox is Creating.
func (s *Store) InsertSnapshot(ctx context.Context, sn *Snapshot) (*Snapshot, error) {
	var out *Snapshot
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('sandbox-service:snap:' || $1))`, sn.SandboxID); err != nil {
			return err
		}
		running, err := scanSnap(tx.QueryRow(ctx, `SELECT `+snapCols+` FROM snapshots WHERE sandbox_id = $1 AND kind = $2
			AND state = 'Creating' LIMIT 1`, sn.SandboxID, sn.Kind))
		if err == nil {
			out = running
			return nil
		}
		if !errors.Is(err, ErrNotFound) {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO snapshots (id, client, runtime, sandbox_id, kind, name, state, object_key, created_at, transition_at, expires_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$9,$10)`,
			sn.ID, sn.Client, sn.Runtime, sn.SandboxID, sn.Kind, sn.Name, sn.State, sn.ObjectKey, sn.CreatedAt, sn.ExpiresAt)
		out = sn
		return err
	})
	return out, err
}

// GetSnapshot reads a snapshot; with client set, only that client's
// client-kind snapshots.
func (s *Store) GetSnapshot(ctx context.Context, id, client string) (*Snapshot, error) {
	sn, err := scanSnap(s.db.QueryRow(ctx, `SELECT `+snapCols+` FROM snapshots WHERE id = $1`, id))
	if err != nil {
		return nil, err
	}
	if client != "" && (sn.Client != client || sn.Kind != KindClient) {
		return nil, ErrNotFound
	}
	return sn, nil
}

// ListSnapshots pages through a client's snapshots, newest first.
func (s *Store) ListSnapshots(ctx context.Context, client, sandbox, name string, states []string, page, size int) ([]*Snapshot, int, error) {
	where := []string{"client = $1", "kind = 'client'", "state <> 'Deleting'"}
	args := []any{client}
	if sandbox != "" {
		args = append(args, sandbox)
		where = append(where, fmt.Sprintf("sandbox_id = $%d", len(args)))
	}
	if name != "" {
		args = append(args, name)
		where = append(where, fmt.Sprintf("name = $%d", len(args)))
	}
	if len(states) > 0 {
		args = append(args, states)
		where = append(where, fmt.Sprintf("state = ANY($%d)", len(args)))
	}
	w := strings.Join(where, " AND ")
	var total int
	if err := s.db.QueryRow(ctx, `SELECT count(*) FROM snapshots WHERE `+w, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	args = append(args, size, (page-1)*size)
	rows, err := s.db.Query(ctx, `SELECT `+snapCols+` FROM snapshots WHERE `+w+
		fmt.Sprintf(` ORDER BY created_at DESC, id LIMIT $%d OFFSET $%d`, len(args)-1, len(args)), args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []*Snapshot
	for rows.Next() {
		sn, err := scanSnap(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, sn)
	}
	return out, total, rows.Err()
}

// ClaimSnapshotOps takes the lease of snapshots to create or delete.
func (s *Store) ClaimSnapshotOps(ctx context.Context, owner string, lease time.Duration, limit int) ([]*Snapshot, error) {
	var out []*Snapshot
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+snapCols+` FROM snapshots
			WHERE state = ANY($1) AND kind = 'client' AND (op_until IS NULL OR op_until < now())
			ORDER BY transition_at LIMIT $2 FOR UPDATE SKIP LOCKED`, []string{SnapCreating, SnapDeleting}, limit)
		if err != nil {
			return err
		}
		for rows.Next() {
			sn, err := scanSnap(rows)
			if err != nil {
				rows.Close()
				return err
			}
			out = append(out, sn)
		}
		rows.Close()
		for _, sn := range out {
			if _, err := tx.Exec(ctx, `UPDATE snapshots SET op_owner = $2, op_until = now() + $3::interval WHERE id = $1`,
				sn.ID, owner, lease.String()); err != nil {
				return err
			}
		}
		return rows.Err()
	})
	return out, err
}

// FinishSnapshot records the outcome of a snapshot being created; false
// when it is no longer Creating (deleted meanwhile).
func (s *Store) FinishSnapshot(ctx context.Context, sn *Snapshot) (bool, error) {
	tag, err := s.db.Exec(ctx, `UPDATE snapshots SET transition_at = now(),
		state = $2, reason = $3, message = $4, size_bytes = $5, sha256 = nullif($6, ''),
		op_owner = NULL, op_until = NULL WHERE id = $1 AND state = 'Creating'`,
		sn.ID, sn.State, sn.Reason, sn.Message, sn.Size, sn.SHA256)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// MarkSnapshotDeleting queues a snapshot's deletion.
func (s *Store) MarkSnapshotDeleting(ctx context.Context, id, client string) (bool, error) {
	// A snapshot being created is not deleted: its creator still writes.
	tag, err := s.db.Exec(ctx, `UPDATE snapshots SET state = 'Deleting', transition_at = now(), op_owner = NULL, op_until = NULL
		WHERE id = $1 AND ($2 = '' OR (client = $2 AND kind = 'client')) AND state IN ('Ready', 'Failed')`, id, client)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// Retain failures of either kind from the failure transition, independently
// of the archive TTL or whether the sandbox still exists.
const expiredFailure = "(state = 'Failed' AND transition_at <= now() - interval '168 hours')"

// ExpireSnapshots queues expired client snapshots for deletion.
func (s *Store) ExpireSnapshots(ctx context.Context) error {
	_, err := s.db.Exec(ctx, `UPDATE snapshots SET state = 'Deleting', transition_at = now(), op_owner = NULL, op_until = NULL
		WHERE kind = 'client' AND ((state = 'Ready' AND expires_at < now()) OR `+expiredFailure+`)`)
	return err
}

// DeleteSnapshotRow forgets a snapshot whose object is gone.
func (s *Store) DeleteSnapshotRow(ctx context.Context, id string) error {
	_, err := s.db.Exec(ctx, `DELETE FROM snapshots WHERE id = $1 AND (state <> 'Failed' OR `+expiredFailure+`)`, id)
	return err
}

// PauseSnapshotsOf lists the pause snapshots of a sandbox.
func (s *Store) PauseSnapshotsOf(ctx context.Context, sandbox string) ([]*Snapshot, error) {
	rows, err := s.db.Query(ctx, `SELECT `+snapCols+` FROM snapshots WHERE sandbox_id = $1 AND kind = 'pause'`, sandbox)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Snapshot
	for rows.Next() {
		sn, err := scanSnap(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sn)
	}
	return out, rows.Err()
}

// OrphanPauseSnapshots lists pause snapshots whose sandbox is gone or has
// moved past them.
func (s *Store) OrphanPauseSnapshots(ctx context.Context) ([]*Snapshot, error) {
	rows, err := s.db.Query(ctx, `SELECT `+snapCols+` FROM snapshots sn WHERE kind = 'pause'
		AND ((state IN ('Ready', 'Deleting') AND transition_at < now() - interval '1 minute') OR `+expiredFailure+`)
		AND NOT EXISTS (SELECT 1 FROM sandboxes s WHERE s.id = sn.sandbox_id AND s.state <> 'Terminated'
			AND (coalesce(s.restore_snapshot, '') = sn.id OR s.state = ANY($1)))`, Transitional)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Snapshot
	for rows.Next() {
		sn, err := scanSnap(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sn)
	}
	return out, rows.Err()
}

// InsertPauseSnapshot records the snapshot a pause takes, Creating.
// Its created_at is the database's now(), the clock of the sandbox's
// transition_at, which a retried pause compares it with.
func (s *Store) InsertPauseSnapshot(ctx context.Context, sn *Snapshot) error {
	err := s.db.QueryRow(ctx, `INSERT INTO snapshots (id, client, runtime, sandbox_id, kind, name, state, object_key, created_at, transition_at)
		VALUES ($1,$2,$3,$4,'pause','', 'Creating', $5, now(), now()) ON CONFLICT (id) DO NOTHING RETURNING created_at`,
		sn.ID, sn.Client, sn.Runtime, sn.SandboxID, sn.ObjectKey).Scan(&sn.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	return err
}

// ---- runtime sets ---------------------------------------------------------

// RuntimeSetRow is one stored version of the runtimes and execd.
type RuntimeSetRow struct {
	Version   int64
	Format    int
	Digest    string
	Document  []byte
	WrittenBy string
	WrittenAt time.Time
}

const runtimeSetCols = `version, format, digest, document::text, written_by, written_at`

func scanRuntimeSet(row pgx.Row) (*RuntimeSetRow, error) {
	var r RuntimeSetRow
	var doc string
	err := row.Scan(&r.Version, &r.Format, &r.Digest, &doc, &r.WrittenBy, &r.WrittenAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	r.Document = []byte(doc)
	return &r, err
}

// PublishRuntimeSet stores r when its version is higher than every stored
// one. It returns the row stored under r's version afterwards (r itself
// when published; another when the version was stored before), or nil
// when a higher version is stored and r's never was.
func (s *Store) PublishRuntimeSet(ctx context.Context, r *RuntimeSetRow) (published bool, same *RuntimeSetRow, err error) {
	err = pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('sandbox-service:runtime-sets'))`); err != nil {
			return err
		}
		got, err := scanRuntimeSet(tx.QueryRow(ctx, `SELECT `+runtimeSetCols+` FROM runtime_sets WHERE version = $1`, r.Version))
		if err == nil {
			same = got
			return nil
		}
		if !errors.Is(err, ErrNotFound) {
			return err
		}
		var newest int64
		if err := tx.QueryRow(ctx, `SELECT coalesce(max(version), 0) FROM runtime_sets`).Scan(&newest); err != nil {
			return err
		}
		if r.Version <= newest {
			return nil
		}
		if _, err := tx.Exec(ctx, `INSERT INTO runtime_sets (version, format, digest, document, written_by) VALUES ($1, $2, $3, $4::jsonb, $5)`,
			r.Version, r.Format, r.Digest, string(r.Document), r.WrittenBy); err != nil {
			return err
		}
		published, same = true, r
		return nil
	})
	return published, same, err
}

// RuntimeSets returns the newest stored set, and the newest one in a
// format of at most maxFormat (the same row when it qualifies); nil when
// there is none.
func (s *Store) RuntimeSets(ctx context.Context, maxFormat int) (newest, readable *RuntimeSetRow, err error) {
	newest, err = scanRuntimeSet(s.db.QueryRow(ctx, `SELECT `+runtimeSetCols+` FROM runtime_sets ORDER BY version DESC LIMIT 1`))
	if errors.Is(err, ErrNotFound) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	if newest.Format <= maxFormat {
		return newest, newest, nil
	}
	readable, err = scanRuntimeSet(s.db.QueryRow(ctx, `SELECT `+runtimeSetCols+` FROM runtime_sets WHERE format <= $1
		ORDER BY version DESC LIMIT 1`, maxFormat))
	if errors.Is(err, ErrNotFound) {
		return newest, nil, nil
	}
	return newest, readable, err
}

// RuntimeSet reads one stored version.
func (s *Store) RuntimeSet(ctx context.Context, version int64) (*RuntimeSetRow, error) {
	return scanRuntimeSet(s.db.QueryRow(ctx, `SELECT `+runtimeSetCols+` FROM runtime_sets WHERE version = $1`, version))
}

// ---- warm creations -------------------------------------------------------

// WarmCreationsLastMinute counts the warm pods created for runtime in the
// last minute by the database's clock (replicas' clocks may differ), and
// forgets entries older than ten minutes.
func (s *Store) WarmCreationsLastMinute(ctx context.Context, runtime string) (int, error) {
	if _, err := s.db.Exec(ctx, `DELETE FROM warm_creations WHERE created_at < now() - interval '10 minutes'`); err != nil {
		return 0, err
	}
	var n int
	err := s.db.QueryRow(ctx, `SELECT count(*) FROM warm_creations WHERE runtime = $1 AND created_at >= now() - interval '1 minute'`, runtime).Scan(&n)
	return n, err
}

// WarmCreated records a warm pod created for runtime.
func (s *Store) WarmCreated(ctx context.Context, runtime string) error {
	_, err := s.db.Exec(ctx, `INSERT INTO warm_creations (runtime) VALUES ($1)`, runtime)
	return err
}

// NewestRuntimeSetVersion is the highest stored version (0 for none).
func (s *Store) NewestRuntimeSetVersion(ctx context.Context) (int64, error) {
	var v int64
	err := s.db.QueryRow(ctx, `SELECT coalesce(max(version), 0) FROM runtime_sets`).Scan(&v)
	return v, err
}

// ---- upgrade guard ----------------------------------------------------------

// Session is another client connected as the service's database user.
type Session struct {
	ApplicationName string    `json:"applicationName"`
	Client          string    `json:"client"`
	Since           time.Time `json:"since"`
}

// GuardStatus is the upgrade guard: while Held, warm pools are left alone.
type GuardStatus struct {
	Held   bool      `json:"held"`
	Reason string    `json:"reason,omitempty"`
	Since  time.Time `json:"since,omitzero"`
	// Others are the sessions it waits for: connected as this database user
	// to this database with another application_name than ApplicationName
	// (v0.1.0 and v0.2.0 set none).
	Others []Session `json:"others,omitempty"`
}

// UpgradeGuard reports the upgrade guard (migration 0004), and clears it
// for every replica once no other client is connected as the service's
// database user: then no replica of v0.1.0 is left.
func (s *Store) UpgradeGuard(ctx context.Context) (GuardStatus, error) {
	var g GuardStatus
	err := s.db.QueryRow(ctx, `SELECT reason, since FROM upgrade_guard WHERE id = 1`).Scan(&g.Reason, &g.Since)
	if errors.Is(err, pgx.ErrNoRows) {
		return GuardStatus{}, nil
	}
	if err != nil {
		return g, err
	}
	rows, err := s.db.Query(ctx, `SELECT coalesce(application_name, ''), coalesce(host(client_addr), 'local'), backend_start
		FROM pg_stat_activity
		WHERE datname = current_database() AND usename = current_user AND pid <> pg_backend_pid()
			AND backend_type = 'client backend' AND coalesce(application_name, '') <> $1
		ORDER BY backend_start`, ApplicationName)
	if err != nil {
		return g, err
	}
	defer rows.Close()
	for rows.Next() {
		var o Session
		if err := rows.Scan(&o.ApplicationName, &o.Client, &o.Since); err != nil {
			return g, err
		}
		g.Others = append(g.Others, o)
	}
	if err := rows.Err(); err != nil {
		return g, err
	}
	if len(g.Others) > 0 {
		g.Held = true
		return g, nil
	}
	if _, err := s.db.Exec(ctx, `DELETE FROM upgrade_guard WHERE id = 1`); err != nil {
		return g, err
	}
	return GuardStatus{}, nil
}

// PodBinding is the current assignment, including pods still starting.
type PodBinding struct {
	SandboxID, Namespace, Name, Runtime, Hash string
	Generation                                int
}

// PodBindings requires both sides of the assignment to agree. A claim
// precedes SaveOp, and old pod rows can outlast a change of generation.
func (s *Store) PodBindings(ctx context.Context, client string, runtimes []string) ([]PodBinding, error) {
	rows, err := s.db.Query(ctx, `SELECT s.id, p.namespace, p.name, p.runtime, p.hash, p.generation
		FROM sandboxes s JOIN pods p ON p.sandbox_id = s.id AND p.name = s.pod
			AND p.namespace = s.namespace AND p.runtime = s.runtime AND p.generation = s.generation
		WHERE s.client = $1 AND s.runtime = ANY($2) AND p.generation > 0`, client, runtimes)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[PodBinding])
}

// OwnsPause checks that the operation still owns this exact retiring
// assignment. A stale worker must stop sending commands after handoff.
func (s *Store) OwnsPause(ctx context.Context, sb *Sandbox) (bool, error) {
	var ok bool
	err := s.db.QueryRow(ctx, `SELECT EXISTS (SELECT FROM sandboxes
 WHERE id=$1 AND op_owner=$2 AND op_until>clock_timestamp() AND state='Pausing'
 AND pod=$3 AND namespace=$4 AND generation=$5 AND pod_ip IS NULL)`,
		sb.ID, sb.Lease, sb.Pod, sb.Namespace, sb.Generation).Scan(&ok)
	return ok, err
}
