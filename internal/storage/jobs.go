package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"telegram-pc-ai/internal/jobs"
)

// The jobs table is the source of truth for background work. The message queue
// only carries IDs, so a job's state is never split across two systems.

const jobColumns = `id, number, telegram_user_id, chat_id, agent_id, agent_name,
	parent_conversation_id, conversation_id, request, description, tool, arguments,
	timeout_ms, status, approval_id, result, error_code, error_text, summary,
	created_at, started_at, finished_at`

// CreateJob stores a new job, assigning the next per-user job number.
func (s *Store) CreateJob(ctx context.Context, job *jobs.Job) error {
	if job.Number == 0 {
		// Numbers are per user and start at 1, so "/cancel 3" means the same
		// thing to the user as it does in the database.
		if err := s.db.QueryRowContext(ctx,
			`SELECT COALESCE(MAX(number), 0) + 1 FROM jobs WHERE telegram_user_id = ?`,
			job.UserID).Scan(&job.Number); err != nil {
			return err
		}
	}
	if job.CreatedAt.IsZero() {
		job.CreatedAt = time.Now()
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO jobs (`+jobColumns+`)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		job.ID, job.Number, job.UserID, job.ChatID, job.AgentID, job.AgentName,
		job.ParentConversationID, job.ConversationID, job.Request, job.Description,
		job.Tool, string(job.Arguments), job.TimeoutMS, job.Status, job.ApprovalID,
		job.Result, job.ErrorCode, job.ErrorText, job.Summary,
		formatTime(job.CreatedAt), formatTime(job.StartedAt), formatTime(job.FinishedAt))
	return err
}

// UpdateJob writes back the mutable fields.
func (s *Store) UpdateJob(ctx context.Context, job *jobs.Job) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE jobs SET status = ?, approval_id = ?, result = ?, error_code = ?,
			error_text = ?, summary = ?, started_at = ?, finished_at = ?,
			conversation_id = ?
		WHERE id = ?`,
		job.Status, job.ApprovalID, job.Result, job.ErrorCode, job.ErrorText,
		job.Summary, formatTime(job.StartedAt), formatTime(job.FinishedAt),
		job.ConversationID, job.ID)
	return err
}

// LoadJob fetches one job by ID.
func (s *Store) LoadJob(ctx context.Context, id string) (*jobs.Job, error) {
	return scanJob(s.db.QueryRowContext(ctx, `SELECT `+jobColumns+` FROM jobs WHERE id = ?`, id))
}

// LoadJobByNumber fetches a job by the short number the user types.
func (s *Store) LoadJobByNumber(ctx context.Context, userID, number int64) (*jobs.Job, error) {
	return scanJob(s.db.QueryRowContext(ctx,
		`SELECT `+jobColumns+` FROM jobs WHERE telegram_user_id = ? AND number = ?`, userID, number))
}

// ListJobs returns a user's jobs, newest first.
func (s *Store) ListJobs(ctx context.Context, userID int64, includeFinished bool, limit int) ([]*jobs.Job, error) {
	if limit <= 0 {
		limit = 20
	}
	query := `SELECT ` + jobColumns + ` FROM jobs WHERE telegram_user_id = ?`
	if !includeFinished {
		query += ` AND status IN ('pending_approval','queued','running')`
	}
	query += ` ORDER BY number DESC LIMIT ?`

	rows, err := s.db.QueryContext(ctx, query, userID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []*jobs.Job
	for rows.Next() {
		job, err := scanJobRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, job)
	}
	return out, rows.Err()
}

// ResetRunningJobs marks jobs that were mid-flight when the process stopped.
//
// Delivery is at-most-once by design, so these are reported as interrupted
// rather than retried: re-running a half-finished command could do real damage.
func (s *Store) ResetRunningJobs(ctx context.Context) ([]*jobs.Job, error) {
	stranded, err := s.jobsWithStatus(ctx, jobs.StatusRunning)
	if err != nil {
		return nil, err
	}
	if len(stranded) == 0 {
		return nil, nil
	}
	for _, job := range stranded {
		job.Status = jobs.StatusInterrupted
		job.ErrorCode = "INTERRUPTED"
		job.ErrorText = "The bot restarted while this job was running. It was not retried, because re-running it could repeat work that already happened."
		job.FinishedAt = time.Now()
		if err := s.UpdateJob(ctx, job); err != nil {
			return nil, err
		}
	}
	return stranded, nil
}

func (s *Store) jobsWithStatus(ctx context.Context, status string) ([]*jobs.Job, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+jobColumns+` FROM jobs WHERE status = ?`, status)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []*jobs.Job
	for rows.Next() {
		job, err := scanJobRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, job)
	}
	return out, rows.Err()
}

type scanner interface {
	Scan(dest ...any) error
}

func scanJob(row *sql.Row) (*jobs.Job, error) {
	job, err := scanJobRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, jobs.ErrNotFound
	}
	return job, err
}

func scanJobRow(row scanner) (*jobs.Job, error) {
	var job jobs.Job
	var agentID, agentName, parentConv, conv, request, description sql.NullString
	var arguments, approvalID, result, errorCode, errorText, summary sql.NullString
	var createdAt, startedAt, finishedAt sql.NullString
	var timeoutMS sql.NullInt64

	err := row.Scan(&job.ID, &job.Number, &job.UserID, &job.ChatID, &agentID, &agentName,
		&parentConv, &conv, &request, &description, &job.Tool, &arguments,
		&timeoutMS, &job.Status, &approvalID, &result, &errorCode, &errorText, &summary,
		&createdAt, &startedAt, &finishedAt)
	if err != nil {
		return nil, err
	}
	job.AgentID, job.AgentName = agentID.String, agentName.String
	job.ParentConversationID, job.ConversationID = parentConv.String, conv.String
	job.Request, job.Description = request.String, description.String
	job.Arguments = json.RawMessage(arguments.String)
	job.TimeoutMS = timeoutMS.Int64
	job.ApprovalID, job.Result = approvalID.String, result.String
	job.ErrorCode, job.ErrorText, job.Summary = errorCode.String, errorText.String, summary.String
	job.CreatedAt = parseTime(createdAt.String)
	job.StartedAt = parseTime(startedAt.String)
	job.FinishedAt = parseTime(finishedAt.String)
	return &job, nil
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}
