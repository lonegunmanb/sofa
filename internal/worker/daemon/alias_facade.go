package daemon

import nibdaemon "github.com/lonegunmanb/sofa/nib/worker/daemon"

// Transitional facade onto the extracted nib worker daemon substrate.
//
// Deprecated: import github.com/lonegunmanb/sofa/nib/worker/daemon directly. These
// aliases and forwards only exist so not-yet-migrated callers keep compiling until
// slice 191 rewrites the imports.

type (
	// Deprecated: use nibdaemon.RegistryClient instead.
	RegistryClient = nibdaemon.RegistryClient
	// Deprecated: use nibdaemon.PubSubPublisher instead.
	PubSubPublisher = nibdaemon.PubSubPublisher
	// Deprecated: use nibdaemon.NodeOutcomeReport instead.
	NodeOutcomeReport = nibdaemon.NodeOutcomeReport
	// Deprecated: use nibdaemon.NodeResultReporter instead.
	NodeResultReporter = nibdaemon.NodeResultReporter
	// Deprecated: use nibdaemon.MergeOutcomeReport instead.
	MergeOutcomeReport = nibdaemon.MergeOutcomeReport
	// Deprecated: use nibdaemon.MergeResultReporter instead.
	MergeResultReporter = nibdaemon.MergeResultReporter

	// Deprecated: use nibdaemon.PingRequest instead.
	PingRequest = nibdaemon.PingRequest
	// Deprecated: use nibdaemon.PingResponse instead.
	PingResponse = nibdaemon.PingResponse
	// Deprecated: use nibdaemon.StartNodeResponse instead.
	StartNodeResponse = nibdaemon.StartNodeResponse
	// Deprecated: use nibdaemon.AbortNodeRequest instead.
	AbortNodeRequest = nibdaemon.AbortNodeRequest
	// Deprecated: use nibdaemon.AbortNodeResponse instead.
	AbortNodeResponse = nibdaemon.AbortNodeResponse
	// Deprecated: use nibdaemon.PauseNodeRequest instead.
	PauseNodeRequest = nibdaemon.PauseNodeRequest
	// Deprecated: use nibdaemon.PauseNodeResponse instead.
	PauseNodeResponse = nibdaemon.PauseNodeResponse
	// Deprecated: use nibdaemon.AbortMergeRequest instead.
	AbortMergeRequest = nibdaemon.AbortMergeRequest
	// Deprecated: use nibdaemon.AbortMergeResponse instead.
	AbortMergeResponse = nibdaemon.AbortMergeResponse
	// Deprecated: use nibdaemon.RunMergeCandidateRequest instead.
	RunMergeCandidateRequest = nibdaemon.RunMergeCandidateRequest
	// Deprecated: use nibdaemon.RunMergeCandidateResponse instead.
	RunMergeCandidateResponse = nibdaemon.RunMergeCandidateResponse
	// Deprecated: use nibdaemon.CleanupRunRequest instead.
	CleanupRunRequest = nibdaemon.CleanupRunRequest
	// Deprecated: use nibdaemon.CleanupRunResponse instead.
	CleanupRunResponse = nibdaemon.CleanupRunResponse
	// Deprecated: use nibdaemon.LogEvent instead.
	LogEvent = nibdaemon.LogEvent
	// Deprecated: use nibdaemon.Options instead.
	Options = nibdaemon.Options
	// Deprecated: use nibdaemon.WorkerDaemon instead.
	WorkerDaemon = nibdaemon.WorkerDaemon
	// Deprecated: use nibdaemon.TaskBlobURLMinterFunc instead.
	TaskBlobURLMinterFunc = nibdaemon.TaskBlobURLMinterFunc
	// Deprecated: use nibdaemon.ExecuteActionResponse instead.
	ExecuteActionResponse = nibdaemon.ExecuteActionResponse
	// Deprecated: use nibdaemon.LeaseLister instead.
	LeaseLister = nibdaemon.LeaseLister
	// Deprecated: use nibdaemon.ActionContainerExecFunc instead.
	ActionContainerExecFunc = nibdaemon.ActionContainerExecFunc
	// Deprecated: use nibdaemon.OneShotContainerRunner instead.
	OneShotContainerRunner = nibdaemon.OneShotContainerRunner
	// Deprecated: use nibdaemon.PollTrapResponse instead.
	PollTrapResponse = nibdaemon.PollTrapResponse

	// Deprecated: use nibdaemon.SidecarRPCError instead.
	SidecarRPCError = nibdaemon.SidecarRPCError
	// Deprecated: use nibdaemon.SidecarManagerOptions instead.
	SidecarManagerOptions = nibdaemon.SidecarManagerOptions
	// Deprecated: use nibdaemon.SidecarNodeRegistration instead.
	SidecarNodeRegistration = nibdaemon.SidecarNodeRegistration
	// Deprecated: use nibdaemon.SidecarManager instead.
	SidecarManager = nibdaemon.SidecarManager
	// Deprecated: use nibdaemon.SidecarEvent instead.
	SidecarEvent = nibdaemon.SidecarEvent
	// Deprecated: use nibdaemon.SidecarTurnRecord instead.
	SidecarTurnRecord = nibdaemon.SidecarTurnRecord
	// Deprecated: use nibdaemon.SidecarAskRequest instead.
	SidecarAskRequest = nibdaemon.SidecarAskRequest
	// Deprecated: use nibdaemon.SidecarAskResponse instead.
	SidecarAskResponse = nibdaemon.SidecarAskResponse
	// Deprecated: use nibdaemon.SidecarSessionStatus instead.
	SidecarSessionStatus = nibdaemon.SidecarSessionStatus
	// Deprecated: use nibdaemon.SidecarGetRequest instead.
	SidecarGetRequest = nibdaemon.SidecarGetRequest
	// Deprecated: use nibdaemon.SidecarGetResponse instead.
	SidecarGetResponse = nibdaemon.SidecarGetResponse
	// Deprecated: use nibdaemon.SidecarResetRequest instead.
	SidecarResetRequest = nibdaemon.SidecarResetRequest
	// Deprecated: use nibdaemon.SidecarResetResponse instead.
	SidecarResetResponse = nibdaemon.SidecarResetResponse
)

const (
	// Deprecated: use nibdaemon.PubSubComponentName instead.
	PubSubComponentName = nibdaemon.PubSubComponentName
	// Deprecated: use nibdaemon.EventsTopic instead.
	EventsTopic = nibdaemon.EventsTopic
	// Deprecated: use nibdaemon.DefaultMaxLogBufferBytes instead.
	DefaultMaxLogBufferBytes = nibdaemon.DefaultMaxLogBufferBytes
	// Deprecated: use nibdaemon.DefaultLogMetadataBytes instead.
	DefaultLogMetadataBytes = nibdaemon.DefaultLogMetadataBytes
	// Deprecated: use nibdaemon.DefaultLogFlushInterval instead.
	DefaultLogFlushInterval = nibdaemon.DefaultLogFlushInterval
	// Deprecated: use nibdaemon.DefaultDeviceHealthInterval instead.
	DefaultDeviceHealthInterval = nibdaemon.DefaultDeviceHealthInterval

	// Deprecated: use nibdaemon.SidecarAskMethod instead.
	SidecarAskMethod = nibdaemon.SidecarAskMethod
	// Deprecated: use nibdaemon.SidecarGetMethod instead.
	SidecarGetMethod = nibdaemon.SidecarGetMethod
	// Deprecated: use nibdaemon.SidecarResetMethod instead.
	SidecarResetMethod = nibdaemon.SidecarResetMethod

	// Deprecated: use nibdaemon.SidecarEventTurnStarted instead.
	SidecarEventTurnStarted = nibdaemon.SidecarEventTurnStarted
	// Deprecated: use nibdaemon.SidecarEventDelta instead.
	SidecarEventDelta = nibdaemon.SidecarEventDelta
	// Deprecated: use nibdaemon.SidecarEventReasoningDelta instead.
	SidecarEventReasoningDelta = nibdaemon.SidecarEventReasoningDelta
	// Deprecated: use nibdaemon.SidecarEventToolStart instead.
	SidecarEventToolStart = nibdaemon.SidecarEventToolStart
	// Deprecated: use nibdaemon.SidecarEventToolComplete instead.
	SidecarEventToolComplete = nibdaemon.SidecarEventToolComplete
	// Deprecated: use nibdaemon.SidecarEventTurnCompleted instead.
	SidecarEventTurnCompleted = nibdaemon.SidecarEventTurnCompleted
	// Deprecated: use nibdaemon.SidecarEventTurnFailed instead.
	SidecarEventTurnFailed = nibdaemon.SidecarEventTurnFailed
	// Deprecated: use nibdaemon.SidecarEventSessionClosed instead.
	SidecarEventSessionClosed = nibdaemon.SidecarEventSessionClosed

	// Deprecated: use nibdaemon.SidecarTurnRunning instead.
	SidecarTurnRunning = nibdaemon.SidecarTurnRunning
	// Deprecated: use nibdaemon.SidecarTurnCompleted instead.
	SidecarTurnCompleted = nibdaemon.SidecarTurnCompleted
	// Deprecated: use nibdaemon.SidecarTurnFailed instead.
	SidecarTurnFailed = nibdaemon.SidecarTurnFailed

	// Deprecated: use nibdaemon.SidecarErrorInvalidArgument instead.
	SidecarErrorInvalidArgument = nibdaemon.SidecarErrorInvalidArgument
	// Deprecated: use nibdaemon.SidecarErrorNodeNotRunning instead.
	SidecarErrorNodeNotRunning = nibdaemon.SidecarErrorNodeNotRunning
	// Deprecated: use nibdaemon.SidecarErrorSessionNotFound instead.
	SidecarErrorSessionNotFound = nibdaemon.SidecarErrorSessionNotFound
	// Deprecated: use nibdaemon.SidecarErrorUnsupported instead.
	SidecarErrorUnsupported = nibdaemon.SidecarErrorUnsupported
	// Deprecated: use nibdaemon.SidecarErrorBusy instead.
	SidecarErrorBusy = nibdaemon.SidecarErrorBusy
	// Deprecated: use nibdaemon.SidecarErrorInternal instead.
	SidecarErrorInternal = nibdaemon.SidecarErrorInternal

	// Deprecated: use nibdaemon.DefaultSidecarTurnTimeout instead.
	DefaultSidecarTurnTimeout = nibdaemon.DefaultSidecarTurnTimeout
	// Deprecated: use nibdaemon.DefaultSidecarIdleTimeout instead.
	DefaultSidecarIdleTimeout = nibdaemon.DefaultSidecarIdleTimeout
	// Deprecated: use nibdaemon.DefaultSidecarLifecycleTimeout instead.
	DefaultSidecarLifecycleTimeout = nibdaemon.DefaultSidecarLifecycleTimeout
	// Deprecated: use nibdaemon.DefaultSidecarStreamHoldback instead.
	DefaultSidecarStreamHoldback = nibdaemon.DefaultSidecarStreamHoldback

	// Deprecated: use nibdaemon.SidecarEventsTopic instead.
	SidecarEventsTopic = nibdaemon.SidecarEventsTopic
)

var (
	// Deprecated: use nibdaemon.New instead.
	New = nibdaemon.New
	// Deprecated: use nibdaemon.NodeLogBlobKey instead.
	NodeLogBlobKey = nibdaemon.NodeLogBlobKey
	// Deprecated: use nibdaemon.NewStubRegistryClient instead.
	NewStubRegistryClient = nibdaemon.NewStubRegistryClient
	// Deprecated: use nibdaemon.NewDaprRegistryClient instead.
	NewDaprRegistryClient = nibdaemon.NewDaprRegistryClient
	// Deprecated: use nibdaemon.ListSlotLeases instead.
	ListSlotLeases = nibdaemon.ListSlotLeases
	// Deprecated: use nibdaemon.NewDaprPubSubPublisher instead.
	NewDaprPubSubPublisher = nibdaemon.NewDaprPubSubPublisher
	// Deprecated: use nibdaemon.NewOneShotContainerRunner instead.
	NewOneShotContainerRunner = nibdaemon.NewOneShotContainerRunner
	// Deprecated: use nibdaemon.InvokeSidecarAsk instead.
	InvokeSidecarAsk = nibdaemon.InvokeSidecarAsk
	// Deprecated: use nibdaemon.InvokeSidecarGet instead.
	InvokeSidecarGet = nibdaemon.InvokeSidecarGet
	// Deprecated: use nibdaemon.InvokeSidecarReset instead.
	InvokeSidecarReset = nibdaemon.InvokeSidecarReset
	// Deprecated: use nibdaemon.NewSidecarManager instead.
	NewSidecarManager = nibdaemon.NewSidecarManager
	// Deprecated: use nibdaemon.SidecarErrorCode instead.
	SidecarErrorCode = nibdaemon.SidecarErrorCode

	// Deprecated: use nibdaemon.ErrSidecarBusy instead.
	ErrSidecarBusy = nibdaemon.ErrSidecarBusy
	// Deprecated: use nibdaemon.ErrSidecarNodeNotRunning instead.
	ErrSidecarNodeNotRunning = nibdaemon.ErrSidecarNodeNotRunning
	// Deprecated: use nibdaemon.ErrSidecarSessionNotFound instead.
	ErrSidecarSessionNotFound = nibdaemon.ErrSidecarSessionNotFound
	// Deprecated: use nibdaemon.ErrSidecarUnsupported instead.
	ErrSidecarUnsupported = nibdaemon.ErrSidecarUnsupported
	// Deprecated: use nibdaemon.ErrSidecarInvalidArgument instead.
	ErrSidecarInvalidArgument = nibdaemon.ErrSidecarInvalidArgument
)
