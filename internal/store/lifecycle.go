package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

var (
	ErrStaleTerm     = errors.New("lifecycle term is not current")
	ErrStaleRevision = errors.New("sandbox revision changed")
	ErrCreateGone    = errors.New("created sandbox ended")
)

// Fence identifies one authenticated writer and its immutable routing scope.
// Revision is required for pause, resume and invalidation only.
type Fence struct {
	Client, ScopeKey, Scope, Runtime string
	Term, Revision                   int64
}

// Barrier waits out all prior writes in this scope, including concurrent
// replays of this term. A lower term can never replace a higher one.
func (s *Store) Barrier(ctx context.Context, f Fence) error {
	tag, err := s.db.Exec(ctx, `INSERT INTO lifecycle_terms (client, scope, term) VALUES ($1,$2,$3)
		ON CONFLICT (client, scope) DO UPDATE SET term = excluded.term
		WHERE lifecycle_terms.term <= excluded.term`, f.Client, f.Scope, f.Term)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrStaleTerm
	}
	return err
}

// Keep the shared row lock until commit. A barrier either sees this write
// in subsequent inventory, or wins the lock first and rejects the write.
func (f Fence) lock(ctx context.Context, tx pgx.Tx) error {
	var term int64
	err := tx.QueryRow(ctx, `SELECT term FROM lifecycle_terms WHERE client=$1 AND scope=$2 FOR SHARE`, f.Client, f.Scope).Scan(&term)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && term != f.Term) {
		return ErrStaleTerm
	}
	return err
}

func (f Fence) Matches(sb *Sandbox) bool {
	return sb.Client == f.Client && sb.Runtime == f.Runtime && sb.Metadata[f.ScopeKey] == f.Scope
}

// InsertFenced reserves the key and inserts the sandbox atomically. On a
// race the loser waits for commit and reads the winner in a new statement.
func (s *Store) InsertFenced(ctx context.Context, f Fence, sb *Sandbox, key string) (*Sandbox, error) {
	var out *Sandbox
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if err := f.lock(ctx, tx); err != nil {
			return err
		}
		if !f.Matches(sb) || key == "" {
			return ErrNotFound
		}
		tag, err := tx.Exec(ctx, `INSERT INTO lifecycle_creates (client, scope, runtime, request_key, sandbox_id)
			VALUES ($1,$2,$3,$4,$5) ON CONFLICT DO NOTHING`, f.Client, f.Scope, f.Runtime, key, sb.ID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 1 {
			out = sb
			return insertSandbox(ctx, tx, sb)
		}
		out, err = scanSandbox(tx.QueryRow(ctx, `SELECT `+sandboxCols+` FROM sandboxes WHERE client=$1 AND runtime=$3
			AND id=(SELECT sandbox_id FROM lifecycle_creates WHERE client=$1 AND scope=$2 AND runtime=$3 AND request_key=$4)`, f.Client, f.Scope, f.Runtime, key))
		if errors.Is(err, ErrNotFound) || (err == nil && out.State == Terminated) {
			return ErrCreateGone
		}
		if err == nil && !f.Matches(out) {
			return ErrNotFound
		}
		return err
	})
	return out, err
}

// Lock in term, sandbox order. The source state and revision checked
// here cannot change before the mutation commits.
func (s *Store) mutate(ctx context.Context, f Fence, id string, fn func(pgx.Tx, *Sandbox) error) error {
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if err := f.lock(ctx, tx); err != nil {
			return err
		}
		sb, err := scanSandbox(tx.QueryRow(ctx, `SELECT `+sandboxCols+` FROM sandboxes WHERE client=$1 AND id=$2 FOR UPDATE`, f.Client, id))
		if err != nil {
			return err
		}
		if !f.Matches(sb) || sb.State == Terminated {
			return ErrNotFound
		}
		return fn(tx, sb)
	})
}

func (s *Store) FencedTransition(ctx context.Context, f Fence, id, to string) error {
	return s.mutate(ctx, f, id, func(tx pgx.Tx, sb *Sandbox) error {
		reason, message := "", ""
		switch to {
		case Pausing, Resuming:
			if sb.Revision != f.Revision || (to == Pausing && (sb.State != Running || sb.Reason == "POD_LOST")) || (to == Resuming && sb.State != Paused) {
				return ErrStaleRevision
			}
		case Stopping:
			if sb.State == Stopping {
				return nil
			}
			reason, message = "DELETED", "deleted by its client"
		default:
			return errors.New("unsupported fenced transition")
		}
		_, err := tx.Exec(ctx, `UPDATE sandboxes SET state=$2, reason=$3, message=$4, auto_pause=false,
			transition_at=now(), op_owner=NULL, op_until=NULL WHERE id=$1`, id, to, reason, message)
		return err
	})
}

// Invalidate revokes delayed requests without disturbing an engine lease.
func (s *Store) Invalidate(ctx context.Context, f Fence, id string) error {
	return s.mutate(ctx, f, id, func(tx pgx.Tx, sb *Sandbox) error {
		if sb.Revision != f.Revision {
			return ErrStaleRevision
		}
		_, err := tx.Exec(ctx, `UPDATE sandboxes SET revision=revision+1 WHERE id=$1`, id)
		return err
	})
}

func (s *Store) FencedExpiry(ctx context.Context, f Fence, id string, at time.Time) (time.Time, bool, error) {
	var updated bool
	err := s.mutate(ctx, f, id, func(tx pgx.Tx, sb *Sandbox) error {
		if sb.State == Stopping {
			return nil
		}
		updated = true
		return tx.QueryRow(ctx, `UPDATE sandboxes SET expires_at=greatest(expires_at,$2) WHERE id=$1 RETURNING expires_at`, id, at).Scan(&at)
	})
	return at, updated, err
}

func (s *Store) FencedMetadata(ctx context.Context, f Fence, id string, patch map[string]*string) (*Sandbox, error) {
	var out *Sandbox
	err := s.mutate(ctx, f, id, func(tx pgx.Tx, sb *Sandbox) error {
		if _, ok := patch[f.ScopeKey]; ok {
			return ErrNotFound
		}
		out = sb
		return patchMetadata(ctx, tx, sb, patch)
	})
	return out, err
}
