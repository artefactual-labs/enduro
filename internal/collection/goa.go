package collection

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/otel/trace/noop"
	temporalapi_common "go.temporal.io/api/common/v1"
	temporalapi_enums "go.temporal.io/api/enums/v1"
	temporalapi_serviceerror "go.temporal.io/api/serviceerror"
	temporalsdk_client "go.temporal.io/sdk/client"
	temporalsdk_temporal "go.temporal.io/sdk/temporal"

	goacollection "github.com/artefactual-labs/enduro/internal/api/gen/collection"
	"github.com/artefactual-labs/enduro/internal/pipeline"
	"github.com/artefactual-labs/enduro/internal/temporal"
)

var ErrBulkStatusUnavailable = errors.New("bulk status unavailable")

// GoaWrapper returns a collectionImpl wrapper that implements
// goacollection.Service. It can handle types that are specific to the Goa API.
type goaWrapper struct {
	*collectionImpl
}

var _ goacollection.Service = (*goaWrapper)(nil)

var patternMatchingCharReplacer = strings.NewReplacer(
	"%", "\\%",
	"_", "\\_",
)

// Monitor collection activity. It implements goacollection.Service.
func (w *goaWrapper) Monitor(ctx context.Context, stream goacollection.MonitorServerStream) error {
	// Subscribe to the event service.
	sub, err := w.events.Subscribe(ctx)
	if err != nil {
		return err
	}
	defer sub.Close()

	// Flush headers immediately so clients can transition to "connected" fast.
	if err := stream.SendWithContext(ctx, &goacollection.EnduroMonitorUpdate{
		Timestamp: time.Now().UTC().Format(time.RFC3339),
		Type:      "hello",
	}); err != nil {
		return err
	}

	// We'll use this ticker to ping the client once in a while to detect stale
	// connections. I'm not entirely sure this is needed, it may depend on the
	// client or the various middlewares.
	ticker := time.NewTicker(time.Second * 10)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			event := &goacollection.EnduroMonitorUpdate{
				Timestamp: time.Now().UTC().Format(time.RFC3339),
				Type:      "ping",
			}
			if err := stream.SendWithContext(ctx, event); err != nil {
				return err
			}
		case event, ok := <-sub.C():
			if !ok {
				return nil
			}
			if err := stream.SendWithContext(ctx, event); err != nil {
				return err
			}
		}
	}
}

// List all stored collections. It implements goacollection.Service.
func (w *goaWrapper) List(ctx context.Context, payload *goacollection.ListPayload) (*goacollection.ListResult, error) {
	query := "SELECT id, name, workflow_id, run_id, transfer_id, aip_id, original_id, pipeline_id, status, CONVERT_TZ(created_at, @@session.time_zone, '+00:00') AS created_at, CONVERT_TZ(started_at, @@session.time_zone, '+00:00') AS started_at, CONVERT_TZ(completed_at, @@session.time_zone, '+00:00') AS completed_at, storage_phase, CONVERT_TZ(aip_stored_at, @@session.time_zone, '+00:00') AS aip_stored_at, reconciliation_status, CONVERT_TZ(reconciliation_checked_at, @@session.time_zone, '+00:00') AS reconciliation_checked_at, reconciliation_error FROM collection"
	args := []any{}

	// We extract one extra item so we can tell the next cursor.
	const limit = 20
	const limitSQL = "21"

	conds := [][2]string{}

	if payload.Name != nil {
		name := patternMatchingCharReplacer.Replace(*payload.Name) + "%"
		args = append(args, name)
		conds = append(conds, [2]string{"AND", "name LIKE (?)"})
	}
	if payload.OriginalID != nil {
		args = append(args, payload.OriginalID)
		conds = append(conds, [2]string{"AND", "original_id = (?)"})
	}
	if payload.TransferID != nil {
		args = append(args, payload.TransferID)
		conds = append(conds, [2]string{"AND", "transfer_id = (?)"})
	}
	if payload.AipID != nil {
		args = append(args, payload.AipID)
		conds = append(conds, [2]string{"AND", "aip_id = (?)"})
	}
	if payload.PipelineID != nil {
		args = append(args, payload.PipelineID)
		conds = append(conds, [2]string{"AND", "pipeline_id = (?)"})
	}
	if payload.Status != nil {
		args = append(args, NewStatus(*payload.Status))
		conds = append(conds, [2]string{"AND", "status = (?)"})
	}
	if payload.EarliestCreatedTime != nil {
		args = append(args, payload.EarliestCreatedTime)
		conds = append(conds, [2]string{"AND", "created_at >= (?)"})
	}
	if payload.LatestCreatedTime != nil {
		args = append(args, payload.LatestCreatedTime)
		conds = append(conds, [2]string{"AND", "created_at <= (?)"})
	}

	if payload.Cursor != nil {
		args = append(args, *payload.Cursor)
		conds = append(conds, [2]string{"AND", "id <= (?)"})
	}

	var where string
	for i, cond := range conds {
		if i == 0 {
			where = " WHERE " + cond[1]
			continue
		}
		where += fmt.Sprintf(" %s %s", cond[0], cond[1])
	}

	query += where + " ORDER BY id DESC LIMIT " + limitSQL

	query = w.db.Rebind(query)
	rows, err := w.db.QueryxContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("error querying the database: %w", err)
	}
	defer rows.Close()

	cols := []*goacollection.EnduroStoredCollection{}
	for rows.Next() {
		c := Collection{}
		if err := rows.StructScan(&c); err != nil {
			return nil, fmt.Errorf("error scanning database result: %w", err)
		}
		cols = append(cols, c.GoaSummary())
	}

	res := &goacollection.ListResult{
		Items: cols,
	}

	length := len(cols)
	if length > limit {
		last := cols[length-1]               // Capture last item.
		lastID := strconv.Itoa(int(last.ID)) // We also need its ID (cursor).
		res.Items = cols[:len(cols)-1]       // Remove it from the results.
		res.NextCursor = &lastID             // Populate cursor.
	}

	return res, nil
}

// Show collection by ID. It implements goacollection.Service.
func (w *goaWrapper) Show(ctx context.Context, payload *goacollection.ShowPayload) (*goacollection.EnduroDetailedStoredCollection, error) {
	c, err := w.read(ctx, payload.ID)
	if err == sql.ErrNoRows {
		return nil, &goacollection.CollectionNotfound{ID: payload.ID, Message: "not_found"}
	} else if err != nil {
		return nil, err
	}

	return c.GoaDetail(), nil
}

// Delete collection by ID. It implements goacollection.Service.
//
// TODO: return error if it's still running?
func (w *goaWrapper) Delete(ctx context.Context, payload *goacollection.DeletePayload) error {
	query := "DELETE FROM collection WHERE id = (?)"

	query = w.db.Rebind(query)
	res, err := w.db.ExecContext(ctx, query, payload.ID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return &goacollection.CollectionNotfound{ID: payload.ID, Message: "not_found"}
	}

	publishEvent(ctx, w.events, EventTypeCollectionDeleted, payload.ID)

	return nil
}

// Cancel collection processing by ID. It implements goacollection.Service.
func (w *goaWrapper) Cancel(ctx context.Context, payload *goacollection.CancelPayload) error {
	var err error
	var goacol *goacollection.EnduroDetailedStoredCollection
	if goacol, err = w.Show(ctx, &goacollection.ShowPayload{ID: payload.ID}); err != nil {
		return err
	}

	if err := w.cc.CancelWorkflow(ctx, *goacol.WorkflowID, *goacol.RunID); err != nil {
		// TODO: return custom errors
		return err
	}

	publishEvent(ctx, w.events, EventTypeCollectionUpdated, payload.ID)

	return nil
}

// Retry collection processing by ID. It implements goacollection.Service.
//
// TODO: conceptually Temporal workflows should handle retries, i.e. retry could be part of workflow code too (e.g. signals, children, etc).
func (w *goaWrapper) Retry(ctx context.Context, payload *goacollection.RetryPayload) (*goacollection.RetryResult, error) {
	var err error
	var col *Collection
	if col, err = w.read(ctx, payload.ID); err == sql.ErrNoRows {
		return nil, &goacollection.CollectionNotfound{ID: payload.ID, Message: "not_found"}
	} else if err != nil {
		return nil, err
	}

	var goacol *goacollection.EnduroDetailedStoredCollection
	if goacol, err = w.Show(ctx, &goacollection.ShowPayload{ID: payload.ID}); err != nil {
		return nil, err
	}

	execution := &temporalapi_common.WorkflowExecution{
		WorkflowId: *goacol.WorkflowID,
		RunId:      *goacol.RunID,
	}

	historyEvent, err := temporal.FirstHistoryEvent(ctx, w.cc, execution)
	if err != nil {
		return nil, fmt.Errorf("error loading history of the previous workflow run: %w", err)
	}

	if historyEvent.GetEventType() != temporalapi_enums.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED {
		return nil, fmt.Errorf("error loading history of the previous workflow run: initiator state not found")
	}

	input := historyEvent.GetWorkflowExecutionStartedEventAttributes().Input
	if len(input.Payloads) == 0 {
		return nil, errors.New("error loading state of the previous workflow run")
	}
	eventPayload := input.Payloads[0]
	eventAttrs := eventPayload.GetData()

	req := &ProcessingWorkflowRequest{}
	if err := json.Unmarshal(eventAttrs, req); err != nil {
		return nil, fmt.Errorf("error loading state of the previous workflow run: %w", err)
	}

	req.WorkflowID = *goacol.WorkflowID
	req.CollectionID = goacol.ID
	retryMode := retryModeForCollection(w.registry, req.PipelineName, col)
	req.RetryMode = retryMode
	req.ExistingTransferID = col.TransferID
	req.ExistingAIPID = col.AIPID
	req.ExistingPipelineID = col.PipelineID
	req.ExistingProcessingConfig = formatOptionalNullString(col.ProcessingConfig)
	tr := noop.NewTracerProvider().Tracer("")
	if err := InitProcessingWorkflow(ctx, tr, w.cc, req); err != nil {
		return nil, fmt.Errorf("error starting the new workflow instance: %w", err)
	}

	publishEvent(ctx, w.events, EventTypeCollectionUpdated, payload.ID)

	return newRetryResult(retryMode), nil
}

func newRetryResult(mode RetryMode) *goacollection.RetryResult {
	return &goacollection.RetryResult{Mode: string(mode)}
}

func retryModeForCollection(registry *pipeline.Registry, pipelineName string, col *Collection) RetryMode {
	if col == nil || col.AIPID == "" {
		return RetryModeFullReprocess
	}

	if col.PipelineID != "" {
		if p, err := registry.ByID(col.PipelineID); err == nil && p.Config().Recovery.ReconcileExistingAIP {
			return RetryModeReconcileExistingAIP
		}
	}

	if pipelineName != "" {
		if p, err := registry.ByName(pipelineName); err == nil && p.Config().Recovery.ReconcileExistingAIP {
			return RetryModeReconcileExistingAIP
		}
	}

	return RetryModeFullReprocess
}

// StatusHistory retrieves recorded collection status transitions. It
// implements goacollection.Service.
func (w *goaWrapper) StatusHistory(ctx context.Context, payload *goacollection.StatusHistoryPayload) (*goacollection.EnduroCollectionStatusHistory, error) {
	col, err := w.read(ctx, payload.ID)
	if err == sql.ErrNoRows {
		return nil, &goacollection.CollectionNotfound{ID: payload.ID, Message: "not_found"}
	} else if err != nil {
		return nil, err
	}

	transitions, err := w.readStatusTransitions(ctx, payload.ID)
	if err != nil {
		return nil, err
	}

	result := &goacollection.EnduroCollectionStatusHistory{
		Availability: statusHistoryAvailability(transitions, col.RunID),
		Transitions:  make(goacollection.EnduroCollectionStatusTransitionCollection, 0, len(transitions)),
	}
	for _, transition := range transitions {
		item := &goacollection.EnduroCollectionStatusTransition{
			ID:         transition.ID,
			WorkflowID: transition.WorkflowID,
			RunID:      transition.RunID,
			Status:     transition.Status.String(),
			OccurredAt: transition.OccurredAt.UTC().Format(time.RFC3339Nano),
			IsRunStart: transition.IsRunStart,
		}
		if transition.PreviousStatus.Valid {
			item.PreviousStatus = new(Status(transition.PreviousStatus.Int64).String())
		}
		if transition.Reason.Valid {
			item.Reason = new(transition.Reason.String)
		}
		result.Transitions = append(result.Transitions, item)
	}

	return result, nil
}

func (w *goaWrapper) Workflow(ctx context.Context, payload *goacollection.WorkflowPayload) (res *goacollection.EnduroCollectionWorkflowStatus, err error) {
	var goacol *goacollection.EnduroDetailedStoredCollection
	if goacol, err = w.Show(ctx, &goacollection.ShowPayload{ID: payload.ID}); err != nil {
		return nil, err
	}

	resp := &goacollection.EnduroCollectionWorkflowStatus{
		History: []*goacollection.EnduroCollectionWorkflowHistory{},
	}

	description, err := w.cc.DescribeWorkflow(ctx, *goacol.WorkflowID, *goacol.RunID)
	if err != nil {
		switch err.(type) {
		case *temporalapi_serviceerror.NotFound:
			return nil, &goacollection.CollectionNotfound{Message: "not_found"}
		default:
			return nil, fmt.Errorf("error looking up history: %v", err)
		}
	}

	we := description.RawResponse
	status := "ACTIVE"
	if we.WorkflowExecutionInfo.Status != temporalapi_enums.WORKFLOW_EXECUTION_STATUS_RUNNING {
		status = we.WorkflowExecutionInfo.Status.String()
	}
	resp.Status = &status

	iter := w.cc.GetWorkflowHistory(ctx, *goacol.WorkflowID, *goacol.RunID, false, temporalapi_enums.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
	for iter.HasNext() {
		event, err := iter.Next()
		if err != nil {
			return nil, fmt.Errorf("error looking up history events: %v", err)
		}

		eventID := uint(event.EventId)
		eventType := event.EventType.String()
		resp.History = append(resp.History, &goacollection.EnduroCollectionWorkflowHistory{
			ID:      &eventID,
			Type:    &eventType,
			Details: event,
		})
	}

	return resp, nil
}

func (w *goaWrapper) Download(ctx context.Context, p *goacollection.DownloadPayload) (*goacollection.DownloadResult, io.ReadCloser, error) {
	c, err := w.read(ctx, p.ID)
	if err == sql.ErrNoRows {
		return nil, nil, &goacollection.CollectionNotfound{ID: p.ID, Message: "not_found"}
	} else if err != nil {
		w.logger.Error(err, "Cannot read collection.", "id", p.ID)
		return nil, nil, errors.New("cannot read collection")
	}

	if c.PipelineID == "" || c.AIPID == "" {
		return nil, nil, &goacollection.CollectionNotfound{ID: p.ID, Message: "not_found"}
	}

	pipeline, err := w.registry.ByID(c.PipelineID)
	if err != nil {
		return nil, nil, &goacollection.CollectionNotfound{ID: p.ID, Message: "not_found"}
	}

	resp, err := pipeline.DownloadStoragePackage(ctx, c.AIPID)
	if err != nil {
		return nil, nil, &goacollection.CollectionNotfound{ID: p.ID, Message: "not_found"}
	}

	if resp.ContentLength <= 0 {
		resp.Body.Close()
		return nil, nil, errors.New("content length is unavailable")
	}

	res := &goacollection.DownloadResult{
		ContentType:        resp.ContentType,
		ContentDisposition: resp.ContentDisposition,
		ContentLength:      resp.ContentLength,
	}

	return res, resp.Body, nil
}

// Make decision for a pending collection by ID.
func (w *goaWrapper) Decide(ctx context.Context, payload *goacollection.DecidePayload) (err error) {
	c, err := w.read(ctx, payload.ID)

	if err == sql.ErrNoRows {
		return &goacollection.CollectionNotfound{ID: payload.ID, Message: "not_found"}
	} else if err != nil {
		return err
	}

	if c.Status != StatusPending {
		return goacollection.MakeNotValid(errors.New("collection is not awaiting decision"))
	}

	decision, err := ParseProcessingWorkflowDecision(payload.Option)
	if err != nil {
		return goacollection.MakeNotValid(err)
	}

	handle, err := w.cc.UpdateWorkflow(ctx, temporalsdk_client.UpdateWorkflowOptions{
		WorkflowID:   c.WorkflowID,
		RunID:        c.RunID,
		UpdateName:   ProcessingWorkflowDecisionUpdateName,
		Args:         []any{decision},
		WaitForStage: temporalsdk_client.WorkflowUpdateStageCompleted,
	})
	if err != nil {
		return err
	}
	if err := handle.Get(ctx, nil); err != nil {
		if _, ok := errors.AsType[*temporalsdk_temporal.ApplicationError](err); ok {
			return goacollection.MakeNotValid(err)
		}
		return err
	}

	publishEvent(ctx, w.events, EventTypeCollectionUpdated, payload.ID)

	return nil
}

func (w *goaWrapper) Bulk(ctx context.Context, payload *goacollection.BulkPayload) (*goacollection.BulkResult, error) {
	if payload.Size == 0 {
		return nil, goacollection.MakeNotValid(errors.New("size is zero"))
	}
	input := BulkWorkflowInput{
		Operation: BulkWorkflowOperation(payload.Operation),
		Status:    NewStatus(payload.Status),
		Size:      payload.Size,
	}
	if _, _, err := bulkWorkflowInputAction(input); err != nil {
		return nil, goacollection.MakeNotValid(err)
	}

	opts := temporalsdk_client.StartWorkflowOptions{
		ID:                       BulkWorkflowID,
		WorkflowIDReusePolicy:    temporalapi_enums.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE,
		TaskQueue:                w.taskQueue,
		WorkflowExecutionTimeout: time.Hour,
	}
	exec, err := w.cc.ExecuteWorkflow(ctx, opts, BulkWorkflowName, input)
	if err != nil {
		switch err := err.(type) {
		case *temporalapi_serviceerror.NotFound:
			return nil, goacollection.MakeNotAvailable(
				fmt.Errorf("error starting bulk - operation is already in progress (workflowID=%s)", BulkWorkflowID),
			)
		default:
			w.logger.Info("error starting bulk", "err", err)
			return nil, fmt.Errorf("error starting bulk")
		}
	}

	return &goacollection.BulkResult{
		WorkflowID: exec.GetID(),
		RunID:      exec.GetRunID(),
	}, nil
}

func (w *goaWrapper) BulkStatus(ctx context.Context) (*goacollection.BulkStatusResult, error) {
	result := &goacollection.BulkStatusResult{}

	description, err := w.cc.DescribeWorkflow(ctx, BulkWorkflowID, "")
	if err != nil {
		switch err := err.(type) {
		case *temporalapi_serviceerror.NotFound:
			// We've never seen a workflow run before.
			return result, nil
		default:
			w.logger.Info("error retrieving workflow", "err", err)
			return nil, ErrBulkStatusUnavailable
		}
	}

	resp := description.RawResponse
	if resp.WorkflowExecutionInfo == nil {
		w.logger.Info("error retrieving workflow execution details")
		return nil, ErrBulkStatusUnavailable
	}

	result.WorkflowID = &resp.WorkflowExecutionInfo.Execution.WorkflowId
	result.RunID = &resp.WorkflowExecutionInfo.Execution.RunId

	if resp.WorkflowExecutionInfo.StartTime != nil {
		t := resp.WorkflowExecutionInfo.StartTime.AsTime().Format(time.RFC3339)
		result.StartedAt = &t
	}

	if resp.WorkflowExecutionInfo.CloseTime != nil {
		t := resp.WorkflowExecutionInfo.CloseTime.AsTime().Format(time.RFC3339)
		result.ClosedAt = &t
	}

	// Workflow is not running!
	if resp.WorkflowExecutionInfo.Status != temporalapi_enums.WORKFLOW_EXECUTION_STATUS_RUNNING {
		st := strings.ToLower(resp.WorkflowExecutionInfo.Status.String())
		result.Status = &st

		return result, nil
	}

	result.Running = true

	// We can use the status property to communicate progress from heartbeats.
	length := len(resp.PendingActivities)
	if length > 0 {
		latest := resp.PendingActivities[length-1]
		progress := &BulkProgress{}
		details := latest.HeartbeatDetails.String()
		if err := json.Unmarshal([]byte(details), progress); err == nil {
			status := fmt.Sprintf("Processing collection %d (done: %d)", progress.CurrentID, progress.Count)
			result.Status = &status
		}
	}

	return result, nil
}
