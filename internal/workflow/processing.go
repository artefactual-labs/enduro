// Package workflow contains an experimental workflow for Archivemica transfers.
//
// It's not generalized since it contains client-specific activities. However,
// the long-term goal is to build a system where workflows and activities are
// dynamically set up based on user input.
package workflow

import (
	"errors"
	"fmt"
	"math/rand"
	"os"
	"time"

	"github.com/artefactual-sdps/temporal-activities/archiveextract"
	"github.com/go-logr/logr"
	temporalsdk_temporal "go.temporal.io/sdk/temporal"
	temporalsdk_workflow "go.temporal.io/sdk/workflow"

	"github.com/artefactual-labs/enduro/internal/collection"
	"github.com/artefactual-labs/enduro/internal/metadata"
	"github.com/artefactual-labs/enduro/internal/nha"
	nha_activities "github.com/artefactual-labs/enduro/internal/nha/activities"
	"github.com/artefactual-labs/enduro/internal/pipeline"
	"github.com/artefactual-labs/enduro/internal/reconciliation"
	"github.com/artefactual-labs/enduro/internal/temporal"
	"github.com/artefactual-labs/enduro/internal/validation"
	"github.com/artefactual-labs/enduro/internal/workflow/activities"
	"github.com/artefactual-labs/enduro/internal/workflow/hooks"
)

type ProcessingWorkflow struct {
	hooks            *hooks.Hooks
	colsvc           collection.Service
	pipelineRegistry *pipeline.Registry
	logger           logr.Logger
	config           Config
}

type Config struct {
	ActivityHeartbeatTimeout time.Duration
	InitProcessingTimeout    time.Duration
}

const (
	postIngestReconciliationRetryWindow   = 5 * time.Minute
	postIngestReconciliationRetryInterval = 15 * time.Second
)

func NewProcessingWorkflow(h *hooks.Hooks, colsvc collection.Service, pipelineRegistry *pipeline.Registry, l logr.Logger, c Config) *ProcessingWorkflow {
	return &ProcessingWorkflow{hooks: h, colsvc: colsvc, pipelineRegistry: pipelineRegistry, logger: l, config: c}
}

// TransferInfo is shared state that is passed down to activities. It can be
// useful for hooks that may require quick access to processing state.
// TODO: clean this up, e.g.: it can embed a collection.Collection.
type TransferInfo struct {
	// TempFile is the temporary location where the blob is downloaded.
	//
	// It is populated by the workflow with the result of DownloadActivity.
	TempFile string

	// TransferID given by Archivematica.
	//
	// It is populated by TransferActivity.
	TransferID string

	// SIPID given by Archivematica.
	//
	// It is populated by PollTransferActivity.
	SIPID string

	// Enduro internal collection ID.
	// The zero value represents a new collection. It can be used to indicate
	// an existing collection in retries.
	//
	// It is populated via the workflow request or createPackageLocalActivity.
	CollectionID uint

	// Name of the watcher that received this blob.
	//
	// It is populated via the workflow request. Expect an empty string when
	// the workflow was started by a batch.
	WatcherName string

	// Name of the pipeline to be used for processing.
	//
	// It is populated by this workflow after the list provided by the user or
	// the list of configured pipelines in the system.
	PipelineName string

	// Retention period.
	// Period of time to schedule the deletion of the original blob from the
	// watched data source. nil means no deletion.
	//
	// It is populated via the workflow request.
	RetentionPeriod *time.Duration

	// Directory where the transfer is moved to once processing has completed
	// successfully.
	//
	// It is populated via the workflow request.
	CompletedDir string

	// Whether the top-level directory is meant to be stripped.
	//
	// It is populated via the workflow request.
	StripTopLevelDir bool

	// Whether hidden files are excluded from the transfer
	//
	// It is populated via the workflow request.
	ExcludeHiddenFiles bool

	// Key of the blob.
	//
	// It is populated via the workflow request.
	Key string

	// Whether the blob is a directory (fs watcher)
	//
	// It is populated via the workflow request.
	IsDir bool

	// Batch directory that contains the blob.
	//
	// It is populated via the workflow request.
	BatchDir string

	// StoredAt is the time when the AIP is stored.
	//
	// It is populated by PollIngestActivity as long as Ingest completes.
	StoredAt time.Time

	// PipelineConfig is the configuration of the pipeline that this workflow
	// uses to provide access to its activities.
	//
	// It is populated by loadConfigLocalActivity.
	PipelineConfig *pipeline.Config

	// Processing configuration name.
	//
	// It is populated via the workflow request.
	ProcessingConfig string

	// The configuration sent with TransferID. An empty string means Enduro
	// deferred to Archivematica's default.
	SubmittedProcessingConfig *string `json:",omitempty"`

	// PipelineID is the UUID of the Archivematica pipeline. Extracted from
	// the API response header when the transfer is submitted.
	//
	// It is populated by transferActivity.
	PipelineID string

	// Hooks is the hook config store.
	//
	// It is populated by loadConfigLocalActivity.
	Hooks map[string]map[string]any

	// Information about the bundle (transfer) that we submit to Archivematica.
	// Full path, relative path...
	//
	// It is populated by BundleActivity.
	Bundle activities.BundleActivityResult

	// Information about the published transfer path that Archivematica can
	// access when the pipeline uses a transfer publisher.
	//
	// It is populated by PublishTransferActivity.
	PublishedTransfer activities.PublishTransferActivityResult

	// Archivematica transfer type.
	//
	// It is populated via the workflow request.
	TransferType string

	MetadataConfig metadata.Config
}

func (tinfo TransferInfo) ProcessingConfiguration() string {
	if tinfo.ProcessingConfig != "" {
		return tinfo.ProcessingConfig
	}
	if tinfo.PipelineConfig == nil {
		return ""
	}
	return tinfo.PipelineConfig.ProcessingConfig
}

// ProcessingWorkflow orchestrates all the activities related to the processing
// of a SIP in Archivematica, including is retrieval, creation of transfer,
// etc...
//
// Retrying this workflow would result in a new Archivematica transfer. We  do
// not have a retry policy in place. The user could trigger a new instance via
// the API.
func (w *ProcessingWorkflow) Execute(ctx temporalsdk_workflow.Context, req *collection.ProcessingWorkflowRequest) error {
	var (
		logger = temporalsdk_workflow.GetLogger(ctx)

		tinfo = &TransferInfo{
			CollectionID:       req.CollectionID,
			TransferID:         req.ExistingTransferID,
			SIPID:              req.ExistingAIPID,
			WatcherName:        req.WatcherName,
			RetentionPeriod:    req.RetentionPeriod,
			CompletedDir:       req.CompletedDir,
			StripTopLevelDir:   req.StripTopLevelDir,
			ExcludeHiddenFiles: req.ExcludeHiddenFiles,
			Key:                req.Key,
			IsDir:              req.IsDir,
			BatchDir:           req.BatchDir,
			ProcessingConfig:   req.ProcessingConfig,
			PipelineID:         req.ExistingPipelineID,
			TransferType:       req.TransferType,
			MetadataConfig:     req.MetadataConfig,
		}

		// Attributes inferred from the name of the transfer. Populated by parseNameLocalActivity.
		nameInfo nha.NameInfo

		// Collection status. All collections start in queued status.
		cleanup *collection.SourceCleanupResult
		status  = collection.StatusQueued
	)

	// Persist collection as early as possible.
	{
		activityOpts := withLocalActivityOpts(ctx)
		var err error

		if req.CollectionID == 0 {
			err = temporalsdk_workflow.ExecuteLocalActivity(activityOpts, createPackageLocalActivity, w.logger, w.colsvc, &createPackageLocalActivityParams{
				Key:    req.Key,
				Status: status,
			}).Get(activityOpts, &tinfo.CollectionID)
		} else {
			// A retry starts from the existing collection row, but the stored
			// Archivematica IDs only remain authoritative for reconciliation.
			params := &updatePackageLocalActivityParams{
				CollectionID: req.CollectionID,
				Key:          req.Key,
				StoredAt:     time.Time{},
				Status:       status,
			}
			if req.RetryMode == collection.RetryModeReconcileExistingAIP {
				params.PipelineID = req.ExistingPipelineID
				params.TransferID = req.ExistingTransferID
				params.SIPID = req.ExistingAIPID
				params.ProcessingConfig = req.ExistingProcessingConfig
				tinfo.SubmittedProcessingConfig = req.ExistingProcessingConfig
			} else {
				params.PipelineID = ""
				params.TransferID = ""
				params.SIPID = ""
				tinfo.PipelineID = ""
				tinfo.TransferID = ""
				tinfo.SIPID = ""
			}
			err = temporalsdk_workflow.ExecuteLocalActivity(activityOpts, updatePackageLocalActivity, w.logger, w.colsvc, params).Get(activityOpts, nil)
			if err == nil && req.RetryMode == collection.RetryModeFullReprocess {
				err = temporalsdk_workflow.ExecuteLocalActivity(activityOpts, updateReconciliationLocalActivity, w.logger, w.colsvc, &updateReconciliationLocalActivityParams{
					CollectionID: req.CollectionID,
				}).Get(activityOpts, nil)
			}
		}

		if err != nil {
			return fmt.Errorf("error persisting collection: %v", err)
		}
	}

	// Ensure that the status of the collection is always updated when this
	// workflow function returns.
	defer func() {
		status = finalCollectionStatus(status, ctx.Err() == temporalsdk_workflow.ErrCanceled)

		// Use disconnected context so it also runs after cancellation.
		dctx, _ := temporalsdk_workflow.NewDisconnectedContext(ctx)
		activityOpts := withLocalActivityOpts(dctx)
		err := temporalsdk_workflow.ExecuteLocalActivity(activityOpts, updatePackageLocalActivity, w.logger, w.colsvc, &updatePackageLocalActivityParams{
			CollectionID: tinfo.CollectionID,
			Key:          tinfo.Key,
			PipelineID:   tinfo.PipelineID,
			TransferID:   tinfo.TransferID,
			SIPID:        tinfo.SIPID,
			StoredAt:     tinfo.StoredAt,
			Status:       status,
			Cleanup:      cleanup,

			ProcessingConfig: tinfo.SubmittedProcessingConfig,
		}).Get(activityOpts, nil)
		if err != nil {
			logger.Error("Failed to persist final workflow status",
				"collectionID", tinfo.CollectionID,
				"status", status.String(),
				"error", err,
			)
		}
	}()

	decisions, err := newOperatorDecisionHandler(ctx)
	if err != nil {
		return err
	}

	// Reject duplicate collection if applicable.
	{
		if req.RejectDuplicates {
			var exists bool
			activityOpts := withLocalActivityOpts(ctx)
			err := temporalsdk_workflow.ExecuteLocalActivity(activityOpts, checkDuplicatePackageLocalActivity, w.logger, w.colsvc, tinfo.CollectionID).Get(activityOpts, &exists)
			if err != nil {
				return fmt.Errorf("error checking duplicate: %v", err)
			}
			if exists {
				return fmt.Errorf("duplicate detected: key: %s", tinfo.Key)
			}
		}
	}

	// Extract details from transfer name.
	{
		activityOpts := withLocalActivityWithoutRetriesOpts(ctx)
		err := temporalsdk_workflow.ExecuteLocalActivity(activityOpts, nha_activities.ParseNameLocalActivity, tinfo.Key).Get(activityOpts, &nameInfo)

		// An error should only stop the workflow if hari/prod activities are enabled.
		hariDisabled, _ := hooks.HookAttrBool(w.hooks.Hooks, "hari", "disabled")
		prodDisabled, _ := hooks.HookAttrBool(w.hooks.Hooks, "prod", "disabled")
		if err != nil && !hariDisabled && !prodDisabled {
			return fmt.Errorf("error parsing transfer name: %v", err)
		}

		if nameInfo.Identifier != "" {
			activityOpts = withLocalActivityOpts(ctx)
			_ = temporalsdk_workflow.ExecuteLocalActivity(activityOpts, setOriginalIDLocalActivity, w.colsvc, tinfo.CollectionID, nameInfo.Identifier).Get(activityOpts, nil)
		}
	}

	tinfo.PipelineName = req.PipelineName

	// Load pipeline configuration and hooks.
	{
		activityOpts := withLocalActivityWithoutRetriesOpts(ctx)
		err := temporalsdk_workflow.ExecuteLocalActivity(activityOpts, loadConfigLocalActivity, w.hooks, w.pipelineRegistry, w.logger, tinfo.PipelineName, tinfo).Get(activityOpts, &tinfo)
		if err != nil {
			return fmt.Errorf("error loading configuration: %v", err)
		}
	}

	// Activities running within a session.
	{
		var sessErr error
		maxAttempts := 5

		// The session pins local filesystem work to a single worker while the
		// transfer is staged, published, submitted, and tracked in Archivematica.
		for attempt := 1; attempt <= maxAttempts; attempt++ {
			activityOpts := temporalsdk_workflow.WithActivityOptions(ctx, temporalsdk_workflow.ActivityOptions{
				ScheduleToStartTimeout: forever,
				StartToCloseTimeout:    time.Minute,
			})
			sessCtx, err := temporalsdk_workflow.CreateSession(activityOpts, &temporalsdk_workflow.SessionOptions{
				CreationTimeout:  forever,
				ExecutionTimeout: forever,
				HeartbeatTimeout: w.config.ActivityHeartbeatTimeout,
			})
			if err != nil {
				return fmt.Errorf("error creating session: %v", err)
			}

			// We use this timer to identify transfers that exceeded a deadline.
			// We can't rely on workflow.ErrCanceled because the same context
			// error is seen when the session worker dies.
			timer := NewTimer()

			sessErr = w.SessionHandler(sessCtx, attempt, tinfo, nameInfo, req.ValidationConfig, timer, decisions, req)

			// We want to retry the session if it has been canceled as a result
			// of losing the worker but not otherwise. This scenario seems to be
			// identifiable when we have an error but the root context has not
			// been canceled.
			if isSessionInterrupted(sessErr) {
				// Root context canceled, hence workflow canceled.
				if ctx.Err() == temporalsdk_workflow.ErrCanceled {
					return nil
				}

				// We're done if the transfer deadline was exceeded.
				if temporalsdk_temporal.IsCanceledError(sessErr) && timer.Exceeded() {
					return fmt.Errorf("transfer deadline (%s) exceeded", tinfo.PipelineConfig.TransferDeadline)
				}

				logger.Error("Session failed, will retry shortly (10s)...",
					"rootCtx", ctx.Err(),
					"attemptFailed", attempt,
					"attemptsLeft", maxAttempts-attempt)

				_ = temporalsdk_workflow.Sleep(ctx, time.Second*10)

				continue
			}
			break
		}

		if sessErr != nil {
			status = collection.StatusError

			if errors.Is(sessErr, ErrOperatorDecisionAbandoned) {
				status = collection.StatusAbandoned
			}

			return sessErr
		}

		status = collection.StatusDone
	}

	// Hide packages from Archivematica Dashboard.
	{
		if status == collection.StatusDone {
			futures := []temporalsdk_workflow.Future{}
			activityOpts := withActivityOptsForRequest(ctx)
			ignoreHideConflict := req.RetryMode == collection.RetryModeReconcileExistingAIP
			if tinfo.TransferID != "" {
				futures = append(futures, temporalsdk_workflow.ExecuteActivity(activityOpts, activities.HidePackageActivityName, tinfo.TransferID, "transfer", tinfo.PipelineName, ignoreHideConflict))
			}
			if tinfo.SIPID != "" {
				futures = append(futures, temporalsdk_workflow.ExecuteActivity(activityOpts, activities.HidePackageActivityName, tinfo.SIPID, "ingest", tinfo.PipelineName, ignoreHideConflict))
			}
			for _, f := range futures {
				_ = f.Get(activityOpts, nil)
			}
		}
	}

	// After successful processing, a retention period schedules deletion of the
	// original (immediately for zero). Without a retention period, move the
	// original to CompletedDir if configured, or leave it in place.
	if status == collection.StatusDone {
		if tinfo.RetentionPeriod != nil {
			cleanup = w.deleteSourceAfterRetention(ctx, tinfo)
		} else if tinfo.CompletedDir != "" {
			activityOpts := withActivityOptsForLocalAction(ctx)
			err := temporalsdk_workflow.ExecuteActivity(activityOpts, activities.DisposeOriginalActivityName, tinfo.WatcherName, tinfo.CompletedDir, tinfo.BatchDir, tinfo.Key).Get(activityOpts, nil)
			if err != nil {
				return err
			}
		}
	}

	logger.Info(
		"Workflow completed successfully!",
		"collectionID", tinfo.CollectionID,
		"pipeline", tinfo.PipelineName,
		"watcher", tinfo.WatcherName,
		"batchDir", tinfo.BatchDir,
		"key", tinfo.Key,
		"status", status.String(),
	)

	return nil
}

// deleteSourceAfterRetention waits for the configured retention period after
// AIP storage, then attempts to remove the original source. The caller must
// supply a non-nil RetentionPeriod. An interrupted timer skips deletion.
// Once deletion is scheduled, a cancellation or timeout leaves its outcome
// unknown because the worker may already have removed the source.
func (w *ProcessingWorkflow) deleteSourceAfterRetention(ctx temporalsdk_workflow.Context, info *TransferInfo) *collection.SourceCleanupResult {
	w.recordStorageProgress(ctx, info, collection.StoragePhaseAwaitingDeletion)
	if err := temporalsdk_workflow.NewTimer(ctx, *info.RetentionPeriod).Get(ctx, nil); err != nil {
		temporalsdk_workflow.GetLogger(ctx).Warn("Retention policy timer failed", "error", err)
		return &collection.SourceCleanupResult{Phase: collection.StoragePhaseDeletionSkipped}
	}
	// A zero-duration timer succeeds even if the workflow is already canceled.
	if ctx.Err() != nil {
		return &collection.SourceCleanupResult{Phase: collection.StoragePhaseDeletionSkipped}
	}

	activityOpts := withActivityOptsForRequest(ctx)
	err := temporalsdk_workflow.ExecuteActivity(activityOpts, activities.DeleteOriginalActivityName, info.WatcherName, info.BatchDir, info.Key).Get(activityOpts, nil)
	if err == nil {
		return &collection.SourceCleanupResult{Phase: collection.StoragePhaseSourceDeleted}
	}
	if temporalsdk_temporal.IsCanceledError(err) || temporalsdk_temporal.IsTimeoutError(err) {
		return &collection.SourceCleanupResult{Phase: collection.StoragePhaseDeletionUnknown}
	}

	reason := err.Error()
	if failure, ok := errors.AsType[*temporalsdk_temporal.ApplicationError](err); ok {
		reason = failure.Message()
	}
	return &collection.SourceCleanupResult{Phase: collection.StoragePhaseDeletionFailed, Error: reason}
}

func (w *ProcessingWorkflow) recordStorageProgress(ctx temporalsdk_workflow.Context, info *TransferInfo, phase collection.StoragePhase) {
	if info.StoredAt.IsZero() {
		return
	}
	ctx, _ = temporalsdk_workflow.NewDisconnectedContext(ctx)
	ctx = withLocalActivityOpts(ctx)
	if err := temporalsdk_workflow.ExecuteLocalActivity(ctx, setStorageProgressLocalActivity, w.colsvc, info.CollectionID, info.StoredAt, phase).Get(ctx, nil); err != nil {
		temporalsdk_workflow.GetLogger(ctx).Error("Failed to record storage progress", "collectionID", info.CollectionID, "phase", phase, "error", err)
	}
}

func finalCollectionStatus(status collection.Status, canceled bool) collection.Status {
	if status == collection.StatusDone || status == collection.StatusAbandoned {
		return status
	}
	if canceled {
		return collection.StatusAbandoned
	}
	return collection.StatusError
}

// SessionHandler runs activities that belong to the same session.
func (w *ProcessingWorkflow) SessionHandler(sessCtx temporalsdk_workflow.Context, attempt int, tinfo *TransferInfo, nameInfo nha.NameInfo, validationConfig validation.Config, timer *Timer, decisions *operatorDecisionHandler, req *collection.ProcessingWorkflowRequest) error {
	defer temporalsdk_workflow.CompleteSession(sessCtx)

	var release releaser

	// Block until pipeline semaphore is acquired. The collection status is set
	// to in-progress as soon as the operation succeeds.
	{
		var acquired bool
		var err error
		acquired, release, err = acquirePipeline(sessCtx, w.colsvc, w.pipelineRegistry, tinfo.PipelineName, tinfo.CollectionID, w.config.ActivityHeartbeatTimeout)
		if acquired {
			defer func() {
				_ = release(sessCtx)
			}()
		}
		if err != nil {
			return err
		}
	}

	if req.RetryMode == collection.RetryModeReconcileExistingAIP {
		// Reconciliation retries first ask Storage Service whether the known AIP
		// already satisfies the pipeline's recovery policy. Only a missing AIP
		// falls through to the normal full processing path.
		fullReprocess, err := w.reconcile(sessCtx, tinfo)
		if err != nil {
			return err
		}
		if fullReprocess {
			if err := w.resetForFullReprocess(sessCtx, tinfo); err != nil {
				return err
			}
		} else {
			_ = release(sessCtx)
			w.recordStorageProgress(sessCtx, tinfo, collection.StoragePhaseStored)
			if !w.receiptsEnabled() {
				return nil
			}

			// A reconciliation-only retry still needs the bundle contents to
			// deliver receipts, but it no longer needs exclusive pipeline access.
			cleanupPreparedFiles, err := w.prepareBundle(sessCtx, tinfo, nil)
			if err != nil {
				return err
			}
			defer cleanupPreparedFiles()

			err = w.sendReceipts(sessCtx, decisions, &sendReceiptsParams{
				ConvertedLayout: tinfo.Bundle.Layout,
				SIPID:           tinfo.SIPID,
				StoredAt:        tinfo.StoredAt,
				FullPath:        tinfo.Bundle.FullPath,
				PipelineName:    tinfo.PipelineName,
				NameInfo:        nameInfo,
				CollectionID:    tinfo.CollectionID,
			})
			if err != nil {
				return fmt.Errorf("error delivering receipt(s): %w", err)
			}

			return nil
		}
	}

	// Existing runs keep their activity scheduling. Check bags only while
	// preparing a new submission that has not yet been published.
	version := temporalsdk_workflow.GetVersion(sessCtx, "reject-incomplete-bags", temporalsdk_workflow.DefaultVersion, 1)
	checkBag := version >= 1 && tinfo.TransferID == "" && tinfo.PublishedTransfer == (activities.PublishTransferActivityResult{})
	requireBag := checkBag && tinfo.TransferType == "unzipped bag"
	var bundleOptions *bundlePreparationOptions
	if version >= 1 {
		bundleOptions = &bundlePreparationOptions{
			checkBagBeforeUnbag: checkBag && tinfo.PipelineConfig.Unbag,
			requireBag:          requireBag && tinfo.PipelineConfig.Unbag,
		}
	}

	cleanupPreparedFiles, err := w.prepareBundle(sessCtx, tinfo, bundleOptions)
	if err != nil {
		return err
	}
	// On a session retry, tinfo.Bundle may point at files created on a worker
	// that is no longer running this workflow. Rebuild before publishing when
	// the publisher still needs that local source path.
	if cleanupRebuiltFiles, err := w.rebuildBundleWhenPublishedSourceMissing(sessCtx, tinfo, req, bundleOptions); err != nil {
		if bundleOptions != nil && !isSessionInterrupted(err) {
			cleanupPreparedFiles()
		}
		return err
	} else if cleanupRebuiltFiles != nil {
		cleanupOriginalFiles := cleanupPreparedFiles
		cleanupPreparedFiles = func() {
			cleanupRebuiltFiles()
			cleanupOriginalFiles()
		}
	}
	defer cleanupPreparedFiles()

	// Validate transfer.
	{
		// Unbagging validates the original layout during preparation.
		checkBagCompleteness := checkBag && !tinfo.PipelineConfig.Unbag
		if (validationConfig.IsEnabled() || checkBagCompleteness) && tinfo.Bundle != (activities.BundleActivityResult{}) {
			activityOpts := temporalsdk_workflow.WithActivityOptions(sessCtx, temporalsdk_workflow.ActivityOptions{
				ScheduleToStartTimeout: forever,
				StartToCloseTimeout:    time.Minute * 5,
			})
			if checkBagCompleteness {
				activityOpts = withActivityOptsForLongLivedRequest(sessCtx)
			}
			err := temporalsdk_workflow.ExecuteActivity(activityOpts, activities.ValidateTransferActivityName, &activities.ValidateTransferActivityParams{
				Config:               validationConfig,
				Path:                 tinfo.Bundle.FullPath,
				CheckBagCompleteness: checkBagCompleteness,
				RequireBag:           checkBagCompleteness && requireBag,
			}).Get(activityOpts, nil)
			if err != nil {
				return err
			}
		}
	}

	nameMetadata := metadata.TransferName{}
	if tinfo.MetadataConfig.IsEnabled() {
		nameMetadata = metadata.FromTransferName(tinfo.Key, tinfo.IsDir)
	}

	// Populate metadata file with DC identifier.
	{
		if nameMetadata.DCIdentifier != "" {
			activityOpts := temporalsdk_workflow.WithActivityOptions(sessCtx, temporalsdk_workflow.ActivityOptions{
				ScheduleToStartTimeout: forever,
				StartToCloseTimeout:    time.Minute,
			})
			params := activities.PopulateMetadataActivityParams{
				Path:       tinfo.Bundle.FullPath,
				Identifier: nameMetadata.DCIdentifier,
			}
			err := temporalsdk_workflow.ExecuteActivity(activityOpts, activities.PopulateMetadataActivityName, params).Get(activityOpts, nil)
			if err != nil {
				return err
			}
		}
	}

	// Publish transfer.
	{
		if tinfo.PipelineConfig.TransferPublisher.Enabled() && tinfo.PublishedTransfer == (activities.PublishTransferActivityResult{}) {
			// Pipelines with a publisher hand Archivematica a reachable remote
			// path instead of the worker-local path produced by BundleActivity.
			heartbeatTimeout := w.config.ActivityHeartbeatTimeout
			if heartbeatTimeout == 0 {
				heartbeatTimeout = time.Minute
			}
			activityOpts := withActivityOptsForHeartbeatedRequest(sessCtx, heartbeatTimeout)
			err := temporalsdk_workflow.ExecuteActivity(activityOpts, activities.PublishTransferActivityName, &activities.PublishTransferActivityParams{
				PipelineName: tinfo.PipelineName,
				FullPath:     tinfo.Bundle.FullPath,
				RelPath:      tinfo.Bundle.RelPath,
			}).Get(activityOpts, &tinfo.PublishedTransfer)
			if err != nil {
				return err
			}
		}
		if tinfo.PublishedTransfer.RelPath != "" {
			// From this point on, the workflow talks to Archivematica using the
			// publisher path, while cleanup still remembers the local bundle.
			tinfo.Bundle.RelPath = tinfo.PublishedTransfer.RelPath
		}
	}

	// Transfer process which is made of multiple activities
	{
		// Use our timed context if this transfer has a deadline set.
		duration := tinfo.PipelineConfig.TransferDeadline
		if duration != nil {
			var cancel temporalsdk_workflow.CancelFunc
			sessCtx, cancel = timer.WithTimeout(sessCtx, *duration)
			defer cancel()
		}

		err := w.transfer(sessCtx, tinfo, nameMetadata)
		if err != nil {
			return err
		}
	}

	// We can release now. Other activities will re-use the session but will not
	// need the pipeline.
	_ = release(sessCtx)
	w.recordStorageProgress(sessCtx, tinfo, collection.StoragePhaseStored)

	// Deliver receipts.
	{
		err := w.sendReceipts(sessCtx, decisions, &sendReceiptsParams{
			ConvertedLayout: tinfo.Bundle.Layout,
			SIPID:           tinfo.SIPID,
			StoredAt:        tinfo.StoredAt,
			FullPath:        tinfo.Bundle.FullPath,
			PipelineName:    tinfo.PipelineName,
			NameInfo:        nameInfo,
			CollectionID:    tinfo.CollectionID,
		})
		if err != nil {
			return fmt.Errorf("error delivering receipt(s): %w", err)
		}
	}

	return nil
}

type bundlePreparationOptions struct {
	checkBagBeforeUnbag bool
	requireBag          bool
}

func (w *ProcessingWorkflow) prepareBundle(sessCtx temporalsdk_workflow.Context, tinfo *TransferInfo, options *bundlePreparationOptions) (func(), error) {
	// These paths live in Enduro's processing area and must be cleaned up even
	// when the workflow later short-circuits into receipt delivery only.
	tempBlob := tinfo.TempFile
	tempExtracted := ""

	if tinfo.WatcherName != "" && !tinfo.IsDir {
		// TODO: even if TempFile is defined, we should confirm that the file is
		// locally available in disk, just in case we're in the context of a
		// session retry where a different worker is doing the work. In that
		// case, the activity would be executed again.
		if tinfo.TempFile == "" {
			activityOpts := withActivityOptsForLongLivedRequest(sessCtx)
			err := temporalsdk_workflow.ExecuteActivity(
				activityOpts,
				activities.DownloadActivityName,
				tinfo.PipelineName,
				tinfo.WatcherName,
				tinfo.Key,
			).Get(activityOpts, &tinfo.TempFile)
			if err != nil {
				return nil, err
			}
			tempBlob = tinfo.TempFile
		}
	}

	if tinfo.WatcherName != "" && !tinfo.IsDir {
		activityOpts := withActivityOptsForLocalAction(sessCtx)
		var result archiveextract.Result
		err := temporalsdk_workflow.ExecuteActivity(
			activityOpts,
			archiveextract.Name,
			&archiveextract.Params{SourcePath: tinfo.TempFile},
		).Get(activityOpts, &result)
		if err != nil {
			switch err {
			case archiveextract.ErrInvalidArchive:
				// Not an archive file, bundle it as-is (no error).
			default:
				return nil, temporal.NewNonRetryableError(err)
			}
		} else {
			// Continue with the extracted archive contents.
			tinfo.TempFile = result.ExtractPath
			tinfo.StripTopLevelDir = false
			tinfo.IsDir = true
			tempExtracted = result.ExtractPath
		}
	}

	cleanup := func(bundleFullPathBeforeStrip, publishedRemotePath string) {
		// We need disconnected context here because when session gets released the
		// cleanup activities get scheduled and then immediately canceled.
		var filesToRemove []string
		if bundleFullPathBeforeStrip != "" {
			filesToRemove = append(filesToRemove, bundleFullPathBeforeStrip)
		}
		if tempBlob != "" {
			filesToRemove = append(filesToRemove, tempBlob)
		}
		if tempExtracted != "" {
			filesToRemove = append(filesToRemove, tempExtracted)
		}
		cleanUpCtx, cancel := temporalsdk_workflow.NewDisconnectedContext(sessCtx)
		defer cancel()
		activityOpts := withActivityOptsForLocalAction(cleanUpCtx)
		if publishedRemotePath != "" {
			// Published transfer cleanup is best-effort: failures should be
			// visible in logs but must not mask the workflow's real outcome.
			if err := temporalsdk_workflow.ExecuteActivity(activityOpts, activities.CleanUpPublishedActivityName, &activities.CleanUpPublishedTransferActivityParams{
				PipelineName: tinfo.PipelineName,
				RemotePath:   publishedRemotePath,
			}).Get(activityOpts, nil); err != nil {
				w.logger.Error(err, "failed to clean up published transfer", "path", publishedRemotePath)
			}
		}
		if err := temporalsdk_workflow.ExecuteActivity(activityOpts, activities.CleanUpActivityName, &activities.CleanUpActivityParams{
			Paths: filesToRemove,
		}).Get(activityOpts, nil); err != nil {
			w.logger.Error(err, "failed to clean up temporary files", "path", tempExtracted)
		}
	}

	if tinfo.Bundle == (activities.BundleActivityResult{}) {
		// BundleActivity normalizes watcher and batch inputs into a transfer
		// directory layout that the rest of the workflow can treat uniformly.
		activityOpts := withActivityOptsForLongLivedRequest(sessCtx)
		params := &activities.BundleActivityParams{
			TransferDir:        tinfo.PipelineConfig.TransferDir,
			Key:                tinfo.Key,
			IsDir:              tinfo.IsDir,
			TempFile:           tinfo.TempFile,
			StripTopLevelDir:   tinfo.StripTopLevelDir,
			ExcludeHiddenFiles: tinfo.ExcludeHiddenFiles,
			BatchDir:           tinfo.BatchDir,
			Unbag:              tinfo.PipelineConfig.Unbag,
		}
		if tinfo.IsDir && tinfo.BatchDir == "" && tinfo.TempFile == "" {
			params.WatcherName = tinfo.WatcherName
		}
		if options != nil {
			params.CheckBagBeforeUnbag = options.checkBagBeforeUnbag
			params.RequireBag = options.requireBag

		}
		if err := temporalsdk_workflow.ExecuteActivity(activityOpts, activities.BundleActivityName, params).Get(activityOpts, &tinfo.Bundle); err != nil {
			if options != nil && (tempBlob != "" || tempExtracted != "") && !isSessionInterrupted(err) {
				cleanup("", "")
			}
			return nil, err
		}
	}

	bundleFullPathBeforeStrip := tinfo.Bundle.FullPathBeforeStrip
	return func() { cleanup(bundleFullPathBeforeStrip, tinfo.PublishedTransfer.RemotePath) }, nil
}

// rebuildBundleWhenPublishedSourceMissing repairs stale session-local bundle
// paths before the transfer publisher needs to read them.
func (w *ProcessingWorkflow) rebuildBundleWhenPublishedSourceMissing(
	sessCtx temporalsdk_workflow.Context,
	tinfo *TransferInfo,
	req *collection.ProcessingWorkflowRequest,
	options *bundlePreparationOptions,
) (func(), error) {
	if !tinfo.PipelineConfig.TransferPublisher.Enabled() ||
		tinfo.PublishedTransfer != (activities.PublishTransferActivityResult{}) ||
		tinfo.Bundle.FullPath == "" {
		return nil, nil
	}

	activityOpts := withLocalActivityWithoutRetriesOpts(sessCtx)
	var exists bool
	err := temporalsdk_workflow.ExecuteLocalActivity(
		activityOpts,
		localTransferPathExistsLocalActivity,
		tinfo.Bundle.FullPath,
	).Get(activityOpts, &exists)
	if err != nil {
		return nil, temporal.NewNonRetryableError(err)
	}
	if exists {
		return nil, nil
	}

	resetPreparedTransferForPublisherRetry(tinfo, req)
	return w.prepareBundle(sessCtx, tinfo, options)
}

func isSessionInterrupted(err error) bool {
	return errors.Is(err, temporalsdk_workflow.ErrSessionFailed) || temporalsdk_temporal.IsCanceledError(err)
}

// resetPreparedTransferForPublisherRetry rewinds only derived staging state.
func resetPreparedTransferForPublisherRetry(tinfo *TransferInfo, req *collection.ProcessingWorkflowRequest) {
	tinfo.Bundle = activities.BundleActivityResult{}
	tinfo.PublishedTransfer = activities.PublishTransferActivityResult{}
	tinfo.IsDir = req.IsDir
	tinfo.StripTopLevelDir = req.StripTopLevelDir

	if tinfo.WatcherName != "" && !req.IsDir {
		tinfo.TempFile = ""
	}
}

func localTransferPathExistsLocalActivity(path string) (bool, error) {
	_, err := os.Stat(path)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, err
}

func (w *ProcessingWorkflow) transfer(sessCtx temporalsdk_workflow.Context, tinfo *TransferInfo, nameMetadata metadata.TransferName) error {
	// Transfer.
	{
		if tinfo.TransferID == "" {
			transferType := tinfo.TransferType
			if tinfo.Bundle.Unbagged && transferType == "unzipped bag" {
				transferType = "standard"
			}
			transferResponse := activities.TransferActivityResponse{}
			processingConfig := tinfo.ProcessingConfiguration()
			activityOpts := withActivityOptsForRequest(sessCtx)
			err := temporalsdk_workflow.ExecuteActivity(activityOpts, activities.TransferActivityName, &activities.TransferActivityParams{
				PipelineName:       tinfo.PipelineName,
				TransferLocationID: tinfo.PipelineConfig.TransferLocationID,
				RelPath:            tinfo.Bundle.RelPath,
				Name:               tinfo.Key,
				ProcessingConfig:   processingConfig,
				TransferType:       transferType,
				Accession:          nameMetadata.Accession,
			}).Get(activityOpts, &transferResponse)
			if err != nil {
				return err
			}

			tinfo.TransferID = transferResponse.TransferID
			tinfo.PipelineID = transferResponse.PipelineID
			tinfo.SubmittedProcessingConfig = &processingConfig
		}
	}

	// Persist the transfer ID, pipeline ID and submitted configuration together.
	{
		activityOpts := withLocalActivityOpts(sessCtx)
		_ = temporalsdk_workflow.ExecuteLocalActivity(activityOpts, updatePackageLocalActivity, w.logger, w.colsvc, &updatePackageLocalActivityParams{
			CollectionID: tinfo.CollectionID,
			Key:          tinfo.Key,
			Status:       collection.StatusInProgress,
			TransferID:   tinfo.TransferID,
			PipelineID:   tinfo.PipelineID,

			ProcessingConfig: tinfo.SubmittedProcessingConfig,
		}).Get(activityOpts, nil)
	}

	// Poll transfer.
	{
		if tinfo.SIPID == "" {
			activityOpts := withActivityOptsForHeartbeatedRequest(sessCtx, w.config.ActivityHeartbeatTimeout)
			err := temporalsdk_workflow.ExecuteActivity(activityOpts, activities.PollTransferActivityName, &activities.PollTransferActivityParams{
				PipelineName: tinfo.PipelineName,
				TransferID:   tinfo.TransferID,
			}).Get(activityOpts, &tinfo.SIPID)
			if err != nil {
				return err
			}
		}
	}

	// Persist SIPID.
	{
		activityOpts := withLocalActivityOpts(sessCtx)
		_ = temporalsdk_workflow.ExecuteLocalActivity(activityOpts, updatePackageLocalActivity, w.logger, w.colsvc, &updatePackageLocalActivityParams{
			CollectionID: tinfo.CollectionID,
			Key:          tinfo.Key,
			TransferID:   tinfo.TransferID,
			PipelineID:   tinfo.PipelineID,
			Status:       collection.StatusInProgress,
			SIPID:        tinfo.SIPID,

			ProcessingConfig: tinfo.SubmittedProcessingConfig,
		}).Get(activityOpts, nil)
	}

	// Poll ingest.
	{
		var ingestErr error
		if tinfo.StoredAt.IsZero() {
			activityOpts := withActivityOptsForHeartbeatedRequest(sessCtx, w.config.ActivityHeartbeatTimeout)
			ingestErr = temporalsdk_workflow.ExecuteActivity(activityOpts, activities.PollIngestActivityName, &activities.PollIngestActivityParams{
				PipelineName: tinfo.PipelineName,
				SIPID:        tinfo.SIPID,
			}).Get(activityOpts, &tinfo.StoredAt)
		}

		if tinfo.PipelineConfig != nil && tinfo.PipelineConfig.Recovery.ReconcileExistingAIP && tinfo.SIPID != "" {
			return w.reconcileAfterIngest(sessCtx, tinfo, ingestErr)
		}

		if ingestErr != nil {
			return ingestErr
		}
	}

	return nil
}

func (w *ProcessingWorkflow) resetForFullReprocess(sessCtx temporalsdk_workflow.Context, tinfo *TransferInfo) error {
	tinfo.TempFile = ""
	tinfo.TransferID = ""
	tinfo.SubmittedProcessingConfig = nil
	tinfo.SIPID = ""
	tinfo.PipelineID = ""
	tinfo.StoredAt = time.Time{}
	tinfo.Bundle = activities.BundleActivityResult{}
	tinfo.PublishedTransfer = activities.PublishTransferActivityResult{}

	activityOpts := withLocalActivityOpts(sessCtx)
	// The zero-value identifiers in these params intentionally clear the
	// persisted workflow state before a fresh transfer starts.
	if err := temporalsdk_workflow.ExecuteLocalActivity(activityOpts, updatePackageLocalActivity, w.logger, w.colsvc, &updatePackageLocalActivityParams{
		CollectionID: tinfo.CollectionID,
		Key:          tinfo.Key,
		Status:       collection.StatusInProgress,
	}).Get(activityOpts, nil); err != nil {
		return err
	}

	return temporalsdk_workflow.ExecuteLocalActivity(activityOpts, updateReconciliationLocalActivity, w.logger, w.colsvc, &updateReconciliationLocalActivityParams{
		CollectionID: tinfo.CollectionID,
	}).Get(activityOpts, nil)
}

func (w *ProcessingWorkflow) reconcile(sessCtx temporalsdk_workflow.Context, tinfo *TransferInfo) (bool, error) {
	if tinfo.SIPID == "" {
		return false, temporal.NewNonRetryableError(fmt.Errorf("reconciliation retry requires an existing AIP identifier"))
	}

	response, err := w.reconcileStorage(sessCtx, tinfo)
	if persistErr := w.persistReconciliationState(sessCtx, tinfo, response, nil, err); persistErr != nil {
		return false, persistErr
	}
	if err != nil {
		return false, err
	}

	switch response.Classification {
	case reconciliation.ClassificationLocalComplete, reconciliation.ClassificationReplicatedComplete:
		if err := setStoredAtFromReconciliation(tinfo, response); err != nil {
			return false, err
		}
		return false, nil
	case reconciliation.ClassificationNotFound:
		return true, nil
	default:
		return false, temporal.NewNonRetryableError(fmt.Errorf("storage reconciliation incomplete: %s", response.Classification))
	}
}

func (w *ProcessingWorkflow) reconcileStorage(sessCtx temporalsdk_workflow.Context, tinfo *TransferInfo) (*activities.ReconcileStorageActivityResponse, error) {
	var response activities.ReconcileStorageActivityResponse
	activityOpts := withActivityOptsForRequest(sessCtx)
	err := temporalsdk_workflow.ExecuteActivity(activityOpts, activities.ReconcileStorageActivityName, &activities.ReconcileStorageActivityParams{
		PipelineName: tinfo.PipelineName,
		AIPID:        tinfo.SIPID,
	}).Get(activityOpts, &response)
	if err != nil {
		return nil, err
	}

	return &response, nil
}

func (w *ProcessingWorkflow) persistReconciliationState(sessCtx temporalsdk_workflow.Context, tinfo *TransferInfo, response *activities.ReconcileStorageActivityResponse, ingestErr, recErr error) error {
	checkedAt := temporalsdk_workflow.Now(sessCtx).UTC()
	params := &updateReconciliationLocalActivityParams{
		CollectionID: tinfo.CollectionID,
		CheckedAt:    &checkedAt,
	}

	if response != nil {
		aipStoredAt, err := parseOptionalRFC3339Time(response.AIPStoredAt)
		if err != nil {
			return err
		}
		params.AIPStoredAt = aipStoredAt
		status := string(response.Status)
		params.Status = &status
		if message := reconciliationMessage(response.Classification, ingestErr); message != nil {
			params.Error = message
		}
	}

	if recErr != nil {
		status := string(reconciliation.StatusUnknown)
		params.Status = &status
		message := recErr.Error()
		params.Error = &message
	}

	activityOpts := withLocalActivityOpts(sessCtx)
	return temporalsdk_workflow.ExecuteLocalActivity(activityOpts, updateReconciliationLocalActivity, w.logger, w.colsvc, params).Get(activityOpts, nil)
}

// reconcileAfterIngest runs once Archivematica ingest has reached a terminal
// outcome and Enduro already knows the AIP UUID.
//
// This is a distinct post-ingest path because Archivematica and Storage
// Service do not always converge at the same moment. Archivematica may report
// failure while Storage Service is still exposing a new package, and
// Archivematica success does not by itself prove that Storage Service now
// satisfies the pipeline's storage rule.
//
// For that reason, the workflow performs a short reconciliation loop here. It
// persists each reconciliation result, accepts storage-complete outcomes even
// after an ingest error, and gives only the states that may still settle on
// their own after a successful ingest, such as not_found and indeterminate, a
// brief window to resolve before failing the workflow. A failed ingest is
// already terminal in Archivematica, so non-complete reconciliation outcomes
// stop immediately. A replicated_partial result already proves that a required
// location is still missing, so the workflow stops immediately instead of
// waiting for replica repair to happen implicitly.
func (w *ProcessingWorkflow) reconcileAfterIngest(sessCtx temporalsdk_workflow.Context, tinfo *TransferInfo, ingestErr error) error {
	deadline := temporalsdk_workflow.Now(sessCtx).UTC().Add(postIngestReconciliationRetryWindow)

	for {
		response, recErr := w.reconcileStorage(sessCtx, tinfo)
		if persistErr := w.persistReconciliationState(sessCtx, tinfo, response, ingestErr, recErr); persistErr != nil {
			return persistErr
		}
		if recErr != nil {
			tinfo.StoredAt = time.Time{}
			if ingestErr != nil {
				return fmt.Errorf("ingest failed and storage reconciliation failed: %w", recErr)
			}
			return recErr
		}

		switch response.Classification {
		case reconciliation.ClassificationLocalComplete, reconciliation.ClassificationReplicatedComplete:
			return setStoredAtFromReconciliation(tinfo, response)
		default:
			// not_found and indeterminate can still reflect a short visibility
			// gap after a successful Archivematica ingest, so give only those
			// states a brief retry window. Once ingest has failed, Archivematica
			// will not make further progress on its own.
			if shouldRetryPostIngestReconciliation(response.Classification, ingestErr) && temporalsdk_workflow.Now(sessCtx).UTC().Before(deadline) {
				if err := temporalsdk_workflow.Sleep(sessCtx, postIngestReconciliationRetryInterval); err != nil {
					return err
				}
				continue
			}
			tinfo.StoredAt = time.Time{}
			return temporal.NewNonRetryableError(reconciliationOutcomeError(response.Classification, ingestErr))
		}
	}
}

func shouldRetryPostIngestReconciliation(classification reconciliation.Classification, ingestErr error) bool {
	if ingestErr != nil {
		return false
	}

	switch classification {
	case reconciliation.ClassificationNotFound, reconciliation.ClassificationIndeterminate:
		return true
	default:
		return false
	}
}

func reconciliationOutcomeError(classification reconciliation.Classification, ingestErr error) error {
	if ingestErr != nil {
		return fmt.Errorf("ingest failed and storage reconciliation returned %s: %w", classification, ingestErr)
	}

	return fmt.Errorf("storage reconciliation returned %s", classification)
}

func reconciliationMessage(classification reconciliation.Classification, ingestErr error) *string {
	switch classification {
	case reconciliation.ClassificationLocalComplete, reconciliation.ClassificationReplicatedComplete:
		return nil
	default:
		msg := reconciliationOutcomeError(classification, ingestErr).Error()
		return &msg
	}
}

func (w *ProcessingWorkflow) receiptsEnabled() bool {
	hariDisabled, _ := hooks.HookAttrBool(w.hooks.Hooks, "hari", "disabled")
	prodDisabled, _ := hooks.HookAttrBool(w.hooks.Hooks, "prod", "disabled")

	return !hariDisabled || !prodDisabled
}

func setStoredAtFromReconciliation(tinfo *TransferInfo, response *activities.ReconcileStorageActivityResponse) error {
	completedAt, err := parseOptionalRFC3339Time(response.CompletedAt)
	if err != nil {
		return err
	}
	if completedAt == nil {
		return fmt.Errorf("storage reconciliation completed without a completion timestamp")
	}

	tinfo.StoredAt = *completedAt

	return nil
}

func parseOptionalRFC3339Time(value *string) (*time.Time, error) {
	if value == nil {
		return nil, nil
	}

	parsed, err := time.Parse(time.RFC3339, *value)
	if err != nil {
		return nil, fmt.Errorf("error parsing reconciliation time %q: %w", *value, err)
	}

	return &parsed, nil
}

// RandomPipeline will randomly choose the pipeline from the list of names provided. If the
// list is empty then choose one from the list of all configured pipelines.
func RandomPipeline(pipelineNames []string, registry *pipeline.Registry) string {
	names := pipelineNames
	if len(names) < 1 {
		names = registry.Names()
		if len(names) < 1 {
			return ""
		}
	}
	src := rand.NewSource(time.Now().UnixNano())
	rnd := rand.New(src) // #nosec G404 -- not security sensitive.
	return names[rnd.Intn(len(names))]
}
