package statedb

import (
	"database/sql"
	"fmt"
	"time"
)

// ArchiveGuard is the part of an instance row that a conditional archive of a
// gone worker (#3135) checked before deciding. ArchiveIfUnchanged writes the
// archive only while every one of these columns still holds the value read
// here, so a restart, a re-parent, a pin, an attach or a send that lands
// between the check and the write makes the archive a no-op instead of
// archiving a worker that is no longer the one that was judged gone.
//
// Tool and ToolData carry the worker's identity and report target (the
// ownership evidence), so a change to either also refuses. Times are the
// stored Unix seconds, compared exactly.
type ArchiveGuard struct {
	ID              string
	Tool            string
	ToolData        string
	Status          string
	TmuxSession     string
	TmuxSocketName  string
	ParentSessionID string
	Pin             string
	CreatedAt       int64
	LastAccessed    int64
	LastSentAt      int64
	ArchivedAt      int64
	Incarnation     string
	Generation      uint64
	StatusRevision  uint64
}

// ReadArchiveGuard reads the guarded columns of one row. found is false when
// the row does not exist.
func (s *StateDB) ReadArchiveGuard(id string) (ArchiveGuard, bool, error) {
	return readArchiveGuard(s.db, id)
}

func readArchiveGuard(q interface{ QueryRow(string, ...any) *sql.Row }, id string) (guard ArchiveGuard, found bool, err error) {
	guard.ID = id
	err = q.QueryRow(`
		SELECT i.tool, i.tool_data, r.status, r.tmux_session, r.tmux_socket_name, i.parent_session_id, i.pin,
		       i.created_at, i.last_accessed, i.last_sent_at, i.archived_at,
		       token.incarnation, r.runtime_generation, r.status_revision
		  FROM instances i
		  JOIN instance_incarnation token ON token.instance_id = i.id
		  JOIN instance_runtime_state r ON r.instance_id = i.id
		 WHERE i.id = ? AND i.status = r.status AND i.tmux_session = r.tmux_session
		   AND i.tmux_socket_name = r.tmux_socket_name`, id).Scan(
		&guard.Tool, &guard.ToolData, &guard.Status, &guard.TmuxSession, &guard.TmuxSocketName, &guard.ParentSessionID, &guard.Pin,
		&guard.CreatedAt, &guard.LastAccessed, &guard.LastSentAt, &guard.ArchivedAt,
		&guard.Incarnation, &guard.Generation, &guard.StatusRevision)
	if err == sql.ErrNoRows {
		return guard, false, nil
	}
	if err != nil {
		return guard, false, err
	}
	return guard, true, nil
}

// ArchiveIfUnchanged compares the observation under a SQLite writer reservation.
// Both the runtime status and its archived projection commit, or neither does.
// An error with archived true means only the post-commit notification failed.
func (s *StateDB) ArchiveIfUnchanged(guard ArchiveGuard, at time.Time, status string) (bool, error) {
	if err := rejectRuntimeDestructionStatus(status); err != nil {
		return false, err
	}
	var archived bool
	if err := withBusyRetry(func() error {
		return s.withImmediateTransaction(func(tx *immediateTransaction) error {
			current, found, err := readArchiveGuard(tx, guard.ID)
			if err != nil || !found || current != guard || current.Status == runtimeDestructionStatus {
				return err
			}
			if err := s.requireRuntimeWriterCompatibility(tx, time.Now()); err != nil {
				return err
			}
			if _, err := tx.Exec(`UPDATE instance_runtime_state SET status = ?, status_revision = status_revision + 1 WHERE instance_id = ?`, status, guard.ID); err != nil {
				return err
			}
			if _, err := tx.Exec(`UPDATE instances SET archived_at = ?, status = ? WHERE id = ?`, archivedAtUnix(at), status, guard.ID); err != nil {
				return err
			}
			if err := tx.Commit(); err != nil {
				return err
			}
			archived = true
			return nil
		})
	}); err != nil {
		return false, err
	}
	if !archived {
		return false, nil
	}
	if err := s.touchWithRetry(); err != nil {
		return true, fmt.Errorf("signal archive change: %w", err)
	}
	return true, nil
}

// RowArchived reports whether id's row is archived (archived_at non-zero).
// found is false when the row does not exist.
func (s *StateDB) RowArchived(id string) (archived, found bool, err error) {
	var at sql.NullInt64
	err = s.db.QueryRow(`SELECT archived_at FROM instances WHERE id = ?`, id).Scan(&at)
	if err == sql.ErrNoRows {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	return at.Valid && at.Int64 != 0, true, nil
}
