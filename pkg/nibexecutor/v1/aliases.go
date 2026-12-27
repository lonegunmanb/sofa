// Package nibexecutorv1 re-exports github.com/lonegunmanb/sofa/nib/pkg/nibexecutor/v1
// type aliases for backward compatibility. New code should import the nib package.
package nibexecutorv1

import (
	"google.golang.org/grpc"

	nib "github.com/lonegunmanb/sofa/nib/pkg/nibexecutor/v1"
)

const (
	ExecutorPlugin_Handshake_FullMethodName         = "/nib.executor.v1.ExecutorPlugin/Handshake"
	ExecutorPlugin_Execute_FullMethodName           = "/nib.executor.v1.ExecutorPlugin/Execute"
	ExecutorPlugin_Cancel_FullMethodName            = "/nib.executor.v1.ExecutorPlugin/Cancel"
	ExecutorPlugin_Pause_FullMethodName             = "/nib.executor.v1.ExecutorPlugin/Pause"
	ExecutorPlugin_Interact_FullMethodName          = "/nib.executor.v1.ExecutorPlugin/Interact"
	RuntimeService_Describe_FullMethodName          = "/nib.executor.v1.RuntimeService/Describe"
	RuntimeService_SaveCheckpoint_FullMethodName    = "/nib.executor.v1.RuntimeService/SaveCheckpoint"
	RuntimeService_EmitEvent_FullMethodName         = "/nib.executor.v1.RuntimeService/EmitEvent"
	RuntimeService_PutArtifact_FullMethodName       = "/nib.executor.v1.RuntimeService/PutArtifact"
	RuntimeService_GetArtifact_FullMethodName       = "/nib.executor.v1.RuntimeService/GetArtifact"
	RuntimeService_AnswerDecision_FullMethodName    = "/nib.executor.v1.RuntimeService/AnswerDecision"
	RuntimeService_DrainDecisions_FullMethodName    = "/nib.executor.v1.RuntimeService/DrainDecisions"
	RuntimeService_RegisterSession_FullMethodName   = "/nib.executor.v1.RuntimeService/RegisterSession"
	RuntimeService_PrepareHostHelper_FullMethodName = "/nib.executor.v1.RuntimeService/PrepareHostHelper"
	RuntimeService_WatchPause_FullMethodName        = "/nib.executor.v1.RuntimeService/WatchPause"
)

type (
	HandshakeRequest                  = nib.HandshakeRequest
	HandshakeResponse                 = nib.HandshakeResponse //nolint:tmgocheck // alias of nib DTO whose field is defined outside pkg
	AssignedTask                      = nib.AssignedTask
	ExecuteRequest                    = nib.ExecuteRequest
	ArtifactRef                       = nib.ArtifactRef
	Outcome                           = nib.Outcome
	Heartbeat                         = nib.Heartbeat
	Progress                          = nib.Progress
	ExecuteEvent                      = nib.ExecuteEvent
	ExecuteEvent_Heartbeat            = nib.ExecuteEvent_Heartbeat
	ExecuteEvent_Progress             = nib.ExecuteEvent_Progress
	ExecuteEvent_Outcome              = nib.ExecuteEvent_Outcome
	CancelRequest                     = nib.CancelRequest
	CancelResponse                    = nib.CancelResponse
	PauseRequest                      = nib.PauseRequest
	PauseResponse                     = nib.PauseResponse
	InteractRequest                   = nib.InteractRequest
	InteractEvent                     = nib.InteractEvent
	DescribeRuntimeRequest            = nib.DescribeRuntimeRequest
	SandboxCapability                 = nib.SandboxCapability
	LLMProxyCapability                = nib.LLMProxyCapability
	SessionCapability                 = nib.SessionCapability
	SessionRecord                     = nib.SessionRecord
	RegisterSessionRequest            = nib.RegisterSessionRequest
	RegisterSessionResponse           = nib.RegisterSessionResponse
	RuntimeCapabilities               = nib.RuntimeCapabilities
	DescribeRuntimeResponse           = nib.DescribeRuntimeResponse
	SaveCheckpointRequest             = nib.SaveCheckpointRequest
	SaveCheckpointResponse            = nib.SaveCheckpointResponse
	EmitEventRequest                  = nib.EmitEventRequest
	EmitEventResponse                 = nib.EmitEventResponse
	PutArtifactRequest                = nib.PutArtifactRequest
	PutArtifactResponse               = nib.PutArtifactResponse
	GetArtifactRequest                = nib.GetArtifactRequest
	ArtifactMeta                      = nib.ArtifactMeta
	GetArtifactResponse               = nib.GetArtifactResponse
	GetArtifactResponse_Meta          = nib.GetArtifactResponse_Meta
	GetArtifactResponse_Chunk         = nib.GetArtifactResponse_Chunk
	AnswerDecisionRequest             = nib.AnswerDecisionRequest
	AnswerDecisionResponse            = nib.AnswerDecisionResponse
	Decision                          = nib.Decision
	DrainDecisionsRequest             = nib.DrainDecisionsRequest
	DrainDecisionsResponse            = nib.DrainDecisionsResponse //nolint:tmgocheck // alias of nib DTO whose field is defined outside pkg
	WatchPauseRequest                 = nib.WatchPauseRequest
	PauseEvent                        = nib.PauseEvent
	PrepareHostHelperRequest          = nib.PrepareHostHelperRequest
	PrepareHostHelperResponse         = nib.PrepareHostHelperResponse //nolint:tmgocheck // alias of nib DTO whose field is defined outside pkg
	ExecutorPluginClient              = nib.ExecutorPluginClient
	ExecutorPluginServer              = nib.ExecutorPluginServer
	UnimplementedExecutorPluginServer = nib.UnimplementedExecutorPluginServer
	UnsafeExecutorPluginServer        = nib.UnsafeExecutorPluginServer
	ExecutorPlugin_ExecuteClient      = nib.ExecutorPlugin_ExecuteClient
	ExecutorPlugin_ExecuteServer      = nib.ExecutorPlugin_ExecuteServer
	ExecutorPlugin_InteractClient     = nib.ExecutorPlugin_InteractClient
	ExecutorPlugin_InteractServer     = nib.ExecutorPlugin_InteractServer
	RuntimeServiceClient              = nib.RuntimeServiceClient
	RuntimeServiceServer              = nib.RuntimeServiceServer
	UnimplementedRuntimeServiceServer = nib.UnimplementedRuntimeServiceServer
	UnsafeRuntimeServiceServer        = nib.UnsafeRuntimeServiceServer
	RuntimeService_PutArtifactClient  = nib.RuntimeService_PutArtifactClient
	RuntimeService_GetArtifactClient  = nib.RuntimeService_GetArtifactClient
	RuntimeService_WatchPauseClient   = nib.RuntimeService_WatchPauseClient
	RuntimeService_PutArtifactServer  = nib.RuntimeService_PutArtifactServer
	RuntimeService_GetArtifactServer  = nib.RuntimeService_GetArtifactServer
	RuntimeService_WatchPauseServer   = nib.RuntimeService_WatchPauseServer
)

var (
	ExecutorPlugin_ServiceDesc          = nib.ExecutorPlugin_ServiceDesc
	RuntimeService_ServiceDesc          = nib.RuntimeService_ServiceDesc
	File_nib_executor_v1_executor_proto = nib.File_nib_executor_v1_executor_proto
)

func NewExecutorPluginClient(cc grpc.ClientConnInterface) ExecutorPluginClient {
	return nib.NewExecutorPluginClient(cc)
}

func RegisterExecutorPluginServer(s grpc.ServiceRegistrar, srv ExecutorPluginServer) {
	nib.RegisterExecutorPluginServer(s, srv)
}

func NewRuntimeServiceClient(cc grpc.ClientConnInterface) RuntimeServiceClient {
	return nib.NewRuntimeServiceClient(cc)
}

func RegisterRuntimeServiceServer(s grpc.ServiceRegistrar, srv RuntimeServiceServer) {
	nib.RegisterRuntimeServiceServer(s, srv)
}
