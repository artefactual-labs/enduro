package design

import (
	. "goa.design/goa/v3/dsl"
)

var _ = Service("collection", func() {
	Description("The collection service manages packages being transferred to Archivematica.")
	HTTP(func() {
		Path("/collection")
	})
	Method("monitor", func() {
		StreamingResult(MonitorUpdate)
		HTTP(func() {
			GET("/monitor")
			ServerSentEvents()
		})
	})
	Method("list", func() {
		Description("List all stored collections")
		Payload(func() {
			Attribute("name", String)
			Attribute("original_id", String)
			AttributeUUID("transfer_id", "Identifier of Archivematica tranfser")
			AttributeUUID("aip_id", "Identifier of Archivematica AIP")
			AttributeUUID("pipeline_id", "Identifier of Archivematica pipeline")
			Attribute("earliest_created_time", String, func() {
				Format(FormatDateTime)
				Example("e1d563b0-1474-4155-beed-f2d3a12e1529")
			})
			Attribute("latest_created_time", String, func() {
				Format(FormatDateTime)
				Example("e1d563b0-1474-4155-beed-f2d3a12e1529")
			})
			Attribute("status", String, func() {
				EnumCollectionStatus()
			})
			Attribute("cursor", String, "Pagination cursor")
		})
		Result(PaginatedCollectionOf(StoredCollection))
		HTTP(func() {
			GET("/")
			Response(StatusOK)
			Params(func() {
				Param("name")
				Param("original_id")
				Param("transfer_id")
				Param("aip_id")
				Param("pipeline_id")
				Param("earliest_created_time")
				Param("latest_created_time")
				Param("status")
				Param("cursor")
			})
		})
	})
	Method("show", func() {
		Description("Show collection by ID")
		Payload(func() {
			Attribute("id", UInt, "Identifier of collection to show")
			Required("id")
		})
		Result(DetailedStoredCollection)
		Error("not_found", CollectionNotFound, "Collection not found")
		HTTP(func() {
			GET("/{id}")
			Response(StatusOK)
			Response("not_found", StatusNotFound)
		})
	})
	Method("delete", func() {
		Description("Delete collection by ID")
		Payload(func() {
			Attribute("id", UInt, "Identifier of collection to delete")
			Required("id")
		})
		Error("not_found", CollectionNotFound, "Collection not found")
		HTTP(func() {
			DELETE("/{id}")
			Response(StatusNoContent)
			Response("not_found", StatusNotFound)
		})
	})
	Method("cancel", func() {
		Description("Cancel collection processing by ID")
		Payload(func() {
			Attribute("id", UInt, "Identifier of collection to remove")
			Required("id")
		})
		Error("not_found", CollectionNotFound, "Collection not found")
		Error("not_running")
		HTTP(func() {
			POST("/{id}/cancel")
			Response(StatusOK)
			Response("not_found", StatusNotFound)
			Response("not_running", StatusBadRequest)
		})
	})
	Method("retry", func() {
		Description("Retry collection processing by ID")
		Payload(func() {
			Attribute("id", UInt, "Identifier of collection to retry")
			Required("id")
		})
		Result(RetryResult)
		Error("not_found", CollectionNotFound, "Collection not found")
		Error("not_running")
		HTTP(func() {
			POST("/{id}/retry")
			Response(StatusOK)
			Response("not_found", StatusNotFound)
			Response("not_running", StatusBadRequest)
		})
	})
	Method("workflow", func() {
		Description("Retrieve workflow status by ID")
		Payload(func() {
			Attribute("id", UInt, "Identifier of collection to look up")
			Required("id")
		})
		Result(WorkflowStatus)
		Error("not_found", CollectionNotFound, "Collection not found")
		HTTP(func() {
			GET("/{id}/workflow")
			Response(StatusOK)
			Response("not_found", StatusNotFound)
		})
	})
	Method("status_history", func() {
		Description("Retrieve the recorded status transition history for a collection")
		Payload(func() {
			Attribute("id", UInt, "Identifier of collection to look up")
			Required("id")
		})
		Result(StatusHistory)
		Error("not_found", CollectionNotFound, "Collection not found")
		HTTP(func() {
			GET("/{id}/status-history")
			Response(StatusOK)
			Response("not_found", StatusNotFound)
		})
	})
	Method("download", func() {
		Description("Download collection by ID")
		Payload(func() {
			Attribute("id", UInt, "Identifier of collection to look up")
			Required("id")
		})
		Result(func() {
			Attribute("content_type", String)
			Attribute("content_length", Int64)
			Attribute("content_disposition", String)
			Required("content_type", "content_length", "content_disposition")
		})
		Error("not_found", CollectionNotFound, "Collection not found")
		HTTP(func() {
			GET("/{id}/download")
			SkipResponseBodyEncodeDecode()
			Response(func() {
				Header("content_type:Content-Type")
				Header("content_length:Content-Length")
				Header("content_disposition:Content-Disposition")
			})
			Response("not_found", StatusNotFound)
		})
	})
	Method("decide", func() {
		Description("Make decision for a pending collection by ID")
		Payload(func() {
			Attribute("id", UInt, "Identifier of collection to look up")
			Attribute("option", String, "Decision option to proceed with")
			Required("id", "option")
		})
		Error("not_found", CollectionNotFound, "Collection not found")
		Error("not_valid")
		HTTP(func() {
			POST("/{id}/decision")
			Body(func() {
				Attribute("option")
			})
			Response(StatusOK)
			Response("not_found", StatusNotFound)
			Response("not_valid", StatusBadRequest)
		})
	})
	Method("bulk", func() {
		Description("Bulk operations (retry, cancel...).")
		Payload(func() {
			Attribute("operation", String, func() {
				Enum("retry", "cancel", "abandon")
			})
			Attribute("status", String, func() {
				EnumCollectionStatus()
			})
			Attribute("size", UInt, func() {
				Default(100)
			})
			Required("operation", "status")
		})
		Result(BulkResult)
		Error("not_available")
		Error("not_valid")
		HTTP(func() {
			POST("/bulk")
			Response(StatusAccepted)
			Response("not_available", StatusConflict)
			Response("not_valid", StatusBadRequest)
		})
	})
	Method("bulk_status", func() {
		Description("Retrieve status of current bulk operation.")
		Result(BulkStatusResult)
		HTTP(func() {
			GET("/bulk")
			Response(StatusOK)
		})
	})
})

var EnumCollectionStatus = func() {
	Enum("new", "in progress", "done", "error", "unknown", "queued", "pending", "abandoned")
}

var Collection = Type("Collection", func() {
	Description("Collection describes a collection to be stored.")
	Attribute("name", String, "Name of the collection")
	Attribute("status", String, "Status of the collection", func() {
		EnumCollectionStatus()
		Default("new")
	})
	Attribute("workflow_id", String, "Identifier of processing workflow", func() {
		Example("processing-workflow-d1845cb6-a5ea-474a-9ab8-26f9bcd919f5")
	})
	AttributeUUID("run_id", "Identifier of latest processing workflow run")
	AttributeUUID("transfer_id", "Identifier of Archivematica tranfser")
	AttributeUUID("aip_id", "Identifier of Archivematica AIP")
	Attribute("original_id", String, "Identifier provided by the client")
	AttributeUUID("pipeline_id", "Identifier of Archivematica pipeline")
	Attribute("created_at", String, "Creation datetime", func() {
		Format(FormatDateTime)
	})
	Attribute("started_at", String, "Start datetime", func() {
		Format(FormatDateTime)
	})
	Attribute("storage_phase", String, "Latest recorded post-ingest phase for this workflow run")
	Attribute("source_cleanup_error", String, "Reason original source deletion failed")
	Attribute("completed_at", String, "Ingest completion datetime", func() {
		Format(FormatDateTime)
	})
	Required("id", "status", "created_at")
})

var StoredCollection = ResultType("application/vnd.enduro.stored-collection", func() {
	Description("StoredCollection describes a collection retrieved by the service.")
	Reference(Collection)
	Attributes(func() {
		Attribute("id", UInt, "Identifier of collection")
		Attribute("name")
		Attribute("status")
		Attribute("workflow_id")
		Attribute("run_id")
		Attribute("transfer_id")
		Attribute("aip_id")
		Attribute("original_id")
		Attribute("pipeline_id")
		Attribute("created_at")
		Attribute("started_at")
		Attribute("completed_at")
		Attribute("storage_phase")
	})
	View("default", func() {
		Attribute("id")
		Attribute("name")
		Attribute("status")
		Attribute("workflow_id")
		Attribute("run_id")
		Attribute("transfer_id")
		Attribute("aip_id")
		Attribute("original_id")
		Attribute("pipeline_id")
		Attribute("created_at")
		Attribute("started_at")
		Attribute("completed_at")
		Attribute("storage_phase")
	})
	Required("id", "status", "created_at")
})

var DetailedStoredCollection = ResultType("application/vnd.enduro.detailed-stored-collection", func() {
	Description("DetailedStoredCollection describes a collection retrieved by the service detail view.")
	Reference(Collection)
	Attributes(func() {
		Attribute("id", UInt, "Identifier of collection")
		Attribute("name")
		Attribute("status")
		Attribute("workflow_id")
		Attribute("run_id")
		Attribute("transfer_id")
		Attribute("aip_id")
		Attribute("original_id")
		Attribute("pipeline_id")
		Attribute("processing_config", String, "Processing configuration name submitted to Archivematica. Empty when Archivematica was left to choose its default.")
		Attribute("created_at")
		Attribute("started_at")
		Attribute("completed_at")
		Attribute("storage_phase")
		Attribute("source_cleanup_error")
		Attribute("aip_stored_at", String, "Datetime when the primary AIP was confirmed in storage", func() {
			Format(FormatDateTime)
		})
		Attribute("reconciliation_status", String, "Latest storage reconciliation status", func() {
			Enum("pending", "partial", "complete", "unknown")
		})
		Attribute("reconciliation_checked_at", String, "Datetime when storage was last reconciled", func() {
			Format(FormatDateTime)
		})
		Attribute("reconciliation_error", String, "Last storage reconciliation error")
	})
	View("default", func() {
		Attribute("id")
		Attribute("name")
		Attribute("status")
		Attribute("workflow_id")
		Attribute("run_id")
		Attribute("transfer_id")
		Attribute("aip_id")
		Attribute("original_id")
		Attribute("pipeline_id")
		Attribute("processing_config")
		Attribute("created_at")
		Attribute("started_at")
		Attribute("completed_at")
		Attribute("storage_phase")
		Attribute("source_cleanup_error")
		Attribute("aip_stored_at")
		Attribute("reconciliation_status")
		Attribute("reconciliation_checked_at")
		Attribute("reconciliation_error")
	})
	Required("id", "status", "created_at")
})

var MonitorUpdate = Type("EnduroMonitorUpdate", func() {
	Attribute("timestamp", String, func() {
		Format(FormatDateTime)
	})
	Attribute("id", UInt, "Identifier of collection")
	Attribute("type", String, "Type of the event")
	Attribute("item", StoredCollection, "Collection")
	Required("timestamp", "id", "type")
})

var WorkflowStatus = ResultType("application/vnd.enduro.collection-workflow-status", func() {
	Description("WorkflowStatus describes the processing workflow status of a collection.")
	Attribute("status", String) // TODO
	Attribute("history", CollectionOf(WorkflowHistoryEvent))
})

var RetryResult = Type("RetryResult", func() {
	Description("RetryResult describes how retry processing was restarted.")
	Attribute("mode", String, "Selected retry mode", func() {
		Enum("full_reprocess", "reconcile_existing_aip")
	})
	Required("mode")
})

var WorkflowHistoryEvent = ResultType("application/vnd.enduro.collection-workflow-history", func() {
	Description("WorkflowHistoryEvent describes a history event in Temporal.")
	Attributes(func() {
		Attribute("id", UInt, "Identifier of collection")
		Attribute("type", String, "Type of the event")
		Attribute("details", Any, "Contents of the event")
	})
})

var StatusHistory = ResultType("application/vnd.enduro.collection-status-history", func() {
	Description("StatusHistory describes recorded collection status transitions.")
	Attributes(func() {
		Attribute("availability", String, "Whether complete history is available for the current workflow run", func() {
			Enum("available", "partial", "unavailable")
		})
		Attribute("transitions", CollectionOf(StatusTransition))
	})
	Required("availability", "transitions")
})

var StatusTransition = ResultType("application/vnd.enduro.collection-status-transition", func() {
	Description("StatusTransition describes a committed collection status change.")
	Attributes(func() {
		Attribute("id", UInt64, "Identifier of the status transition")
		Attribute("workflow_id", String, "Identifier of the processing workflow")
		Attribute("run_id", String, "Identifier of the processing workflow run")
		Attribute("previous_status", String, "Status before the transition", func() {
			EnumCollectionStatus()
		})
		Attribute("status", String, "Status entered by the transition", func() {
			EnumCollectionStatus()
		})
		Attribute("occurred_at", String, "Transition datetime", func() {
			Format(FormatDateTime)
		})
		Attribute("is_run_start", Boolean, "Whether the transition starts a fully recorded workflow run")
		Attribute("reason", String, "Machine-readable reason for the transition")
	})
	Required("id", "workflow_id", "run_id", "status", "occurred_at", "is_run_start")
})

var CollectionNotFound = Type("CollectionNotfound", func() {
	Description("Collection not found.")
	Attribute("message", String, "Message of error", func() {
		Meta("struct:error:name")
	})
	Attribute("id", UInt, "Identifier of missing collection")
	Required("message", "id")
})

var BulkResult = Type("BulkResult", func() {
	Attribute("workflow_id", String)
	Attribute("run_id", String)
	Required("workflow_id", "run_id")
})

var BulkStatusResult = Type("BulkStatusResult", func() {
	Attribute("running", Boolean)
	Attribute("started_at", String, func() {
		Format(FormatDateTime)
	})
	Attribute("closed_at", String, func() {
		Format(FormatDateTime)
	})
	Attribute("status", String)
	Attribute("workflow_id", String)
	Attribute("run_id", String)
	Required("running")
})
