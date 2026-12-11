package booking

import (
	"encoding/hex"
	"errors"
	"regexp"
	"time"
)

var (
	ErrNotFound        = errors.New("booking job not found")
	ErrLeaseLost       = errors.New("booking worker lease lost")
	ErrInput           = errors.New("invalid booking job input")
	ErrContention      = errors.New("booking queue contention")
	ErrVersionConflict = errors.New("booking review version conflict")
)

type Status string

const (
	StatusQueued      Status = "queued"
	StatusRunning     Status = "running"
	StatusRetryWait   Status = "retry_wait"
	StatusNeedsAction Status = "needs_action"
	StatusCancelled   Status = "cancelled"
	StatusCompleted   Status = "completed"
)

type Stage string

const (
	StageEvidence Stage = "read_document"
	StageDraft    Stage = "draft_booking"
)

type Source struct {
	ShopID  string `bson:"shopid" json:"-"`
	GroupID string `bson:"group_id" json:"group_id"`
	Version string `bson:"source_version" json:"source_version"`
}

var identifier = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

func (s Source) valid() bool {
	if !identifier.MatchString(s.ShopID) || !identifier.MatchString(s.GroupID) || len(s.Version) != 64 {
		return false
	}
	_, err := hex.DecodeString(s.Version)
	return err == nil
}

type Event struct {
	Sequence     int64     `bson:"sequence" json:"sequence"`
	Stage        Stage     `bson:"stage" json:"stage"`
	Status       Status    `bson:"status" json:"status"`
	Attempt      int64     `bson:"attempt" json:"attempt"`
	At           time.Time `bson:"at" json:"at"`
	Reason       string    `bson:"reason,omitempty" json:"reason,omitempty"`
	ResultID     string    `bson:"result_id,omitempty" json:"result_id,omitempty"`
	DocumentID   string    `bson:"document_id,omitempty" json:"document_id,omitempty"`
	DraftVersion int64     `bson:"draft_version,omitempty" json:"draft_version,omitempty"`
	Actor        string    `bson:"actor,omitempty" json:"actor,omitempty"`
}

type Job struct {
	ID          string     `bson:"job_id" json:"job_id"`
	Source      Source     `bson:",inline" json:"source"`
	Status      Status     `bson:"status" json:"status"`
	Stage       Stage      `bson:"stage" json:"stage"`
	Origin      *JobOrigin `bson:"origin,omitempty" json:"-"`
	Interactive bool       `bson:"interactive,omitempty" json:"interactive"`

	Attempt      int64     `bson:"attempt" json:"attempt"`
	StageAttempt int64     `bson:"stage_attempt" json:"stage_attempt"`
	Revision     int64     `bson:"revision" json:"revision"`
	CreatedAt    time.Time `bson:"created_at" json:"created_at"`
	UpdatedAt    time.Time `bson:"updated_at" json:"updated_at"`

	NextAttemptAt    *time.Time                     `bson:"next_attempt_at,omitempty" json:"next_attempt_at,omitempty"`
	LeaseUntil       *time.Time                     `bson:"lease_until,omitempty" json:"-"`
	EvidenceID       string                         `bson:"evidence_id,omitempty" json:"evidence_id,omitempty"`
	DraftID          string                         `bson:"draft_id,omitempty" json:"draft_id,omitempty"`
	Grouping         *Grouping                      `bson:"grouping,omitempty" json:"grouping,omitempty"`
	DraftHeads       map[string]string              `bson:"draft_heads,omitempty" json:"-"`
	ReviewHeads      map[string]string              `bson:"review_heads,omitempty" json:"-"`
	Recalculation    *DraftRecalculation            `bson:"recalculation,omitempty" json:"recalculation,omitempty"`
	OriginalJournals map[string]OriginalJournalLink `bson:"original_journals,omitempty" json:"-"`
	SourceReview     *SourceReview                  `bson:"source_review,omitempty" json:"source_review,omitempty"`
	SaveAttempts     []SaveAttempt                  `bson:"save_attempts,omitempty" json:"save_attempts,omitempty"`
	Events           []Event                        `bson:"events" json:"events"`
}

type JobOrigin struct {
	BatchID     string `bson:"batch_id"`
	RequestID   string `bson:"request_id"`
	TraceParent string `bson:"traceparent,omitempty"`
}

// Lease carries the attempt that may advance this job. Each successful
// claim increments the attempt, fencing off older workers after recovery.
type Lease struct {
	Job Job
}
