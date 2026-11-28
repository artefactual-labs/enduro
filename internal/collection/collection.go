package collection

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	"github.com/jmoiron/sqlx"
	temporalsdk_client "go.temporal.io/sdk/client"

	goacollection "github.com/artefactual-labs/enduro/internal/api/gen/collection"
	"github.com/artefactual-labs/enduro/internal/pipeline"
	"github.com/artefactual-labs/enduro/internal/validation"
)

type Service interface {
	// Goa returns an implementation of the goacollection Service.
	Goa() goacollection.Service
	Create(context.Context, *Collection) error
	CheckDuplicate(ctx context.Context, id uint) (bool, error)
	UpdateWorkflowStatus(ctx context.Context, ID uint, name, workflowID, runID, transferID, aipID, pipelineID string, processingConfig *string, status Status, storedAt time.Time, cleanup *SourceCleanupResult) error
	// UpdateReconciliationState replaces the stored reconciliation columns. Nil
	// values clear the corresponding database fields.
	UpdateReconciliationState(ctx context.Context, ID uint, aipStoredAt, checkedAt *time.Time, status, errMsg *string) error
	SetStatus(ctx context.Context, ID uint, status Status) error
	SetStorageProgress(ctx context.Context, id uint, runID string, storedAt time.Time, phase StoragePhase) error
	SetStatusInProgress(ctx context.Context, ID uint, startedAt time.Time) error
	SetOriginalID(ctx context.Context, ID uint, originalID string) error
}

type collectionImpl struct {
	logger    logr.Logger
	db        *sqlx.DB
	cc        temporalsdk_client.Client
	taskQueue string

	registry *pipeline.Registry

	// Destination for events to be published.
	events EventService
}

var _ Service = (*collectionImpl)(nil)

func NewService(logger logr.Logger, db *sql.DB, cc temporalsdk_client.Client, taskQueue string, registry *pipeline.Registry) *collectionImpl {
	return &collectionImpl{
		logger:    logger,
		db:        sqlx.NewDb(db, "mysql"),
		cc:        cc,
		taskQueue: taskQueue,
		registry:  registry,
		events:    NewEventService(),
	}
}

func (svc *collectionImpl) Goa() goacollection.Service {
	return &goaWrapper{
		collectionImpl: svc,
	}
}

func (svc *collectionImpl) Create(ctx context.Context, col *Collection) error {
	tx, err := svc.db.BeginTxx(ctx, nil)
	if err != nil {
		return fmt.Errorf("error beginning collection creation: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	query := `INSERT INTO collection (name, workflow_id, run_id, transfer_id, aip_id, original_id, pipeline_id, status) VALUES ((?), (?), (?), (?), (?), (?), (?), (?))`
	args := []any{
		col.Name,
		col.WorkflowID,
		col.RunID,
		col.TransferID,
		col.AIPID,
		col.OriginalID,
		col.PipelineID,
		col.Status,
	}

	query = tx.Rebind(query)
	res, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("error inserting collection: %w", err)
	}

	var id int64
	if id, err = res.LastInsertId(); err != nil {
		return fmt.Errorf("error retrieving insert ID: %w", err)
	}

	col.ID = uint(id)
	if err := insertStatusTransition(ctx, tx, col.ID, nil, collectionStatusState{
		WorkflowID: col.WorkflowID,
		RunID:      col.RunID,
		Status:     col.Status,
	}, true, "collection_created"); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("error committing collection creation: %w", err)
	}

	publishEvent(ctx, svc.events, EventTypeCollectionCreated, col.ID)

	return nil
}

func (svc *collectionImpl) CheckDuplicate(ctx context.Context, id uint) (bool, error) {
	query := `SELECT EXISTS(SELECT 1 FROM collection c1 WHERE c1.name = (SELECT name FROM collection WHERE id = ?) AND c1.id <> ? AND c1.status NOT IN (?, ?))`
	var exists bool
	err := svc.db.GetContext(ctx, &exists, query, id, id, StatusError, StatusAbandoned)
	if err != nil {
		return false, fmt.Errorf("sql error: %w", err)
	}
	return exists, nil
}

func publishEvent(ctx context.Context, events EventService, eventType string, id uint) {
	// TODO: publish updated collection?
	var item *goacollection.EnduroStoredCollection

	events.PublishEvent(&goacollection.EnduroMonitorUpdate{
		Timestamp: time.Now().UTC().Format(time.RFC3339),
		ID:        id,
		Type:      eventType,
		Item:      item,
	})
}

func (svc *collectionImpl) UpdateWorkflowStatus(ctx context.Context, ID uint, name, workflowID, runID, transferID, aipID, pipelineID string, processingConfig *string, status Status, storedAt time.Time, cleanup *SourceCleanupResult) error {
	// Ensure that storedAt is reset during retries.
	completedAt := &storedAt
	if status == StatusInProgress {
		completedAt = nil
	}
	if completedAt != nil && completedAt.IsZero() {
		completedAt = nil
	}

	// An older worker may already have submitted a name too long to record.
	// Leave it unknown so the transfer IDs and status can still be saved.
	if processingConfig != nil && validation.ValidateProcessingConfigName(*processingConfig) != nil {
		processingConfig = nil
	}

	query := `UPDATE collection SET name = (?), workflow_id = (?), run_id = (?), transfer_id = (?), aip_id = (?), pipeline_id = (?), processing_config = (?), status = (?), completed_at = (?)`
	args := []any{
		name,
		workflowID,
		runID,
		transferID,
		aipID,
		pipelineID,
		processingConfig,
		status,
		completedAt,
	}
	switch {
	case status == StatusQueued || status == StatusInProgress:
		query += ", storage_phase = NULL, source_cleanup_error = NULL"
	case cleanup != nil:
		query += ", storage_phase = ?, source_cleanup_error = ?"
		args = append(args, cleanup.Phase, formatOptionalString(cleanup.Error))
	}
	query += " WHERE id = (?)"
	args = append(args, ID)

	if err := svc.updateWithStatusTransition(ctx, ID, collectionStatusState{
		WorkflowID: workflowID,
		RunID:      runID,
		Status:     status,
	}, func(tx *sqlx.Tx) error {
		return updateRowTx(ctx, tx, query, args)
	}); err != nil {
		return err
	}

	publishEvent(ctx, svc.events, EventTypeCollectionUpdated, ID)

	return nil
}

// SetStorageProgress leaves the collection lifecycle and operator actions intact.
func (svc *collectionImpl) SetStorageProgress(ctx context.Context, id uint, runID string, storedAt time.Time, phase StoragePhase) error {
	const query = `UPDATE collection SET completed_at = ?, storage_phase = ?, source_cleanup_error = NULL WHERE id = ? AND run_id = ?`
	if _, err := svc.updateRow(ctx, query, []any{storedAt, phase, id, runID}); err != nil {
		return err
	}
	publishEvent(ctx, svc.events, EventTypeCollectionUpdated, id)
	return nil
}

func (svc *collectionImpl) SetStatus(ctx context.Context, ID uint, status Status) error {
	query := `UPDATE collection SET status = (?) WHERE id = (?)`
	args := []any{
		status,
		ID,
	}

	if err := svc.updateCurrentRunStatus(ctx, ID, status, query, args); err != nil {
		return err
	}

	publishEvent(ctx, svc.events, EventTypeCollectionUpdated, ID)

	return nil
}

func (svc *collectionImpl) UpdateReconciliationState(ctx context.Context, ID uint, aipStoredAt, checkedAt *time.Time, status, errMsg *string) error {
	query := `UPDATE collection SET aip_stored_at = (?), reconciliation_checked_at = (?), reconciliation_status = (?), reconciliation_error = (?) WHERE id = (?)`
	args := []any{
		aipStoredAt,
		checkedAt,
		status,
		errMsg,
		ID,
	}

	if _, err := svc.updateRow(ctx, query, args); err != nil {
		return err
	}

	publishEvent(ctx, svc.events, EventTypeCollectionUpdated, ID)

	return nil
}

func (svc *collectionImpl) SetStatusInProgress(ctx context.Context, ID uint, startedAt time.Time) error {
	var query string
	args := []any{StatusInProgress}

	if !startedAt.IsZero() {
		query = `UPDATE collection SET status = (?), started_at = COALESCE(started_at, (?)) WHERE id = (?)`
		args = append(args, startedAt, ID)
	} else {
		query = `UPDATE collection SET status = (?) WHERE id = (?)`
		args = append(args, ID)
	}

	if err := svc.updateCurrentRunStatus(ctx, ID, StatusInProgress, query, args); err != nil {
		return err
	}

	publishEvent(ctx, svc.events, EventTypeCollectionUpdated, ID)

	return nil
}

func (svc *collectionImpl) SetOriginalID(ctx context.Context, ID uint, originalID string) error {
	query := `UPDATE collection SET original_id = (?) WHERE id = (?)`
	args := []any{
		originalID,
		ID,
	}

	if _, err := svc.updateRow(ctx, query, args); err != nil {
		return err
	}

	publishEvent(ctx, svc.events, EventTypeCollectionUpdated, ID)

	return nil
}

func (svc *collectionImpl) updateRow(ctx context.Context, query string, args []any) (int64, error) {
	query = svc.db.Rebind(query)
	res, err := svc.db.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, fmt.Errorf("error updating collection: %v", err)
	}

	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("error retrieving rows affected: %v", err)
	}

	return n, nil
}

func (svc *collectionImpl) updateCurrentRunStatus(ctx context.Context, ID uint, status Status, query string, args []any) error {
	return svc.updateWithStatusTransition(ctx, ID, collectionStatusState{Status: status}, func(tx *sqlx.Tx) error {
		return updateRowTx(ctx, tx, query, args)
	})
}

func updateRowTx(ctx context.Context, tx *sqlx.Tx, query string, args []any) error {
	if _, err := tx.ExecContext(ctx, tx.Rebind(query), args...); err != nil {
		return fmt.Errorf("error updating collection: %v", err)
	}

	return nil
}

func (svc *collectionImpl) read(ctx context.Context, ID uint) (*Collection, error) {
	query := "SELECT id, name, workflow_id, run_id, transfer_id, aip_id, original_id, pipeline_id, processing_config, status, CONVERT_TZ(created_at, @@session.time_zone, '+00:00') AS created_at, CONVERT_TZ(started_at, @@session.time_zone, '+00:00') AS started_at, CONVERT_TZ(completed_at, @@session.time_zone, '+00:00') AS completed_at, storage_phase, source_cleanup_error, CONVERT_TZ(aip_stored_at, @@session.time_zone, '+00:00') AS aip_stored_at, reconciliation_status, CONVERT_TZ(reconciliation_checked_at, @@session.time_zone, '+00:00') AS reconciliation_checked_at, reconciliation_error FROM collection WHERE id = (?)"
	args := []any{ID}
	c := Collection{}

	query = svc.db.Rebind(query)
	if err := svc.db.GetContext(ctx, &c, query, args...); err != nil {
		return nil, err
	}

	return &c, nil
}
