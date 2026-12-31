package store

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// Namespace names cannot contain a slash. Keep a single in-flight
// holder per namespace but remember refusals separately per runtime.
// Even a pods quota can be scoped to a particular priority class.
func quotaKey(p *Pod) string { return p.Namespace + "/" + p.Runtime }

// ReservePod commits a visible starting row before Create. Serialize counts
// across namespaces of a runtime, and across runtimes in a namespace. No
// transaction or pooled connection is held during the Kubernetes request.
func (s *Store) ReservePod(ctx context.Context, p *Pod, softCap, maxPods int) (bool, error) {
	reserved := false
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('sandbox-service:admit:' || $1))`, p.Runtime); err != nil {
			return err
		}
		// One Create at a time per namespace, even on the first refusal.
		// Outlive the 30s Create timeout but recover if the creator dies.
		tag, err := tx.Exec(ctx, `INSERT INTO pod_admission(namespace,holder,until_at)
 VALUES ($1,$2,clock_timestamp()+interval '35 seconds')
 ON CONFLICT(namespace) DO UPDATE SET holder=excluded.holder,until_at=excluded.until_at
 WHERE pod_admission.until_at <= clock_timestamp()`, p.Namespace, p.Name)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		var room bool
		if err := tx.QueryRow(ctx, `SELECT
 NOT EXISTS (SELECT 1 FROM pod_admission WHERE namespace=$5 AND until_at>clock_timestamp()) AND
 (SELECT count(*) FROM pods WHERE runtime=$1)<$2 AND
 ($3::int=0 OR (SELECT count(*) FROM pods WHERE namespace=$4)<$3)`, p.Runtime, maxPods, softCap, p.Namespace, quotaKey(p)).Scan(&room); err != nil {
			return err
		}
		if !room {
			_, err := tx.Exec(ctx, `DELETE FROM pod_admission WHERE namespace=$1`, p.Namespace)
			return err
		}
		reserved = true
		return insertPod(ctx, tx, p)
	})
	return reserved && err == nil, err
}

// FinishCreate atomically replaces a refused reservation with a shared
// cooldown. A late result cannot overwrite a newer holder.
func (s *Store) FinishCreate(ctx context.Context, p *Pod, keepRow, quota bool) error {
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `DELETE FROM pod_admission WHERE namespace=$1 AND holder=$2`, p.Namespace, p.Name)
		if err != nil {
			return err
		}
		if quota && tag.RowsAffected() == 1 {
			if _, err := tx.Exec(ctx, `INSERT INTO pod_admission(namespace,holder,until_at)
                VALUES($1,'',clock_timestamp()+interval '2 seconds')
                ON CONFLICT(namespace) DO UPDATE SET until_at=excluded.until_at`, quotaKey(p)); err != nil {
				return err
			}
		}
		if !keepRow {
			_, err := tx.Exec(ctx, `DELETE FROM pods WHERE name=$1`, p.Name)
			return err
		}
		return nil
	})
}

// ReleasePod consumes the disappearance once. Duplicate watch events
// cannot clear a later cooldown or revoke an in-flight Create.
func (s *Store) ReleasePod(ctx context.Context, p *Pod) (bool, error) {
	tag, err := s.db.Exec(ctx, `WITH gone AS (
 DELETE FROM pods WHERE name=$1 AND namespace=$2 AND phase='deleting' RETURNING namespace
 ), cleared AS (
 DELETE FROM pod_admission WHERE holder='' AND split_part(namespace,'/',1) IN (SELECT namespace FROM gone)
 ) SELECT namespace FROM gone`, p.Name, p.Namespace)
	return tag.RowsAffected() == 1, err
}
