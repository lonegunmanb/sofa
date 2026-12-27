package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	nibexecutorv1 "github.com/lonegunmanb/sofa/nib/pkg/nibexecutor/v1"
	sofaexecutor "github.com/lonegunmanb/sofa/nib/worker/executor"
)

var _ sofaexecutor.SandboxManager = (*grpcSandboxManager)(nil)

type grpcSandboxManager struct {
	client nibexecutorv1.RuntimeServiceClient
	caps   *nibexecutorv1.SandboxCapability
}

func (m *grpcSandboxManager) Capabilities() sofaexecutor.SandboxCapabilities {
	if m == nil || m.caps == nil {
		return sofaexecutor.SandboxCapabilities{}
	}
	return sofaexecutor.SandboxCapabilities{
		Endpoint:             m.caps.GetEndpoint(),
		ScratchDir:           m.caps.GetScratchDir(),
		SupportedRuntimes:    append([]string(nil), m.caps.GetSupportedRuntimes()...),
		DockerNestingAllowed: m.caps.GetDockerNestingAllowed(),
		NamedHostMounts:      append([]string(nil), m.caps.GetNamedHostMounts()...),
	}
}

func (m *grpcSandboxManager) CreateSandbox(
	ctx context.Context,
	req sofaexecutor.SandboxCreateRequest,
) (sofaexecutor.SandboxHandle, error) {
	response, err := m.client.CreateSandbox(ctx, &nibexecutorv1.CreateSandboxRequest{
		Runtime:       req.Runtime,
		Driver:        req.Driver,
		Network:       req.Network,
		DockerNesting: req.DockerNesting,
		Resources: &nibexecutorv1.SandboxResources{
			MilliCpu:    req.Resources.MilliCPU,
			MemoryBytes: req.Resources.MemoryBytes,
			Devices:     append([]string(nil), req.Resources.Devices...),
		},
		Labels: maps.Clone(req.Labels),
	})
	if err != nil {
		return sofaexecutor.SandboxHandle{}, mapSandboxRPCError(err)
	}
	return sofaexecutor.SandboxHandle{
		SandboxID:            response.GetSandboxId(),
		NetworkName:          response.GetNetworkName(),
		DockerHost:           response.GetDockerHost(),
		DockerTLSCertSubpath: response.GetDockerTlsCertSubpath(),
	}, nil
}

func (m *grpcSandboxManager) CreateContainer(
	ctx context.Context,
	req sofaexecutor.ContainerCreateRequest,
) (sofaexecutor.ContainerHandle, error) {
	mounts := make([]*nibexecutorv1.ContainerMount, 0, len(req.Mounts))
	for _, mount := range req.Mounts {
		mounts = append(mounts, &nibexecutorv1.ContainerMount{
			HostSubpath:   mount.HostSubpath,
			NamedMount:    mount.NamedMount,
			ContainerPath: mount.ContainerPath,
			ReadOnly:      mount.ReadOnly,
		})
	}
	response, err := m.client.CreateContainer(ctx, &nibexecutorv1.CreateContainerRequest{
		SandboxId:   req.SandboxID,
		RoleName:    req.RoleName,
		Image:       req.Image,
		Command:     append([]string(nil), req.Command...),
		Args:        append([]string(nil), req.Args...),
		WorkingDir:  req.WorkingDir,
		Env:         maps.Clone(req.Env),
		Mounts:      mounts,
		ExposePorts: append([]uint32(nil), req.ExposePorts...),
		UseLlmProxy: req.UseLLMProxy,
	})
	if err != nil {
		return sofaexecutor.ContainerHandle{}, mapSandboxRPCError(err)
	}
	return sofaexecutor.ContainerHandle{
		ContainerID:   response.GetContainerId(),
		ContainerName: response.GetContainerName(),
	}, nil
}

func (m *grpcSandboxManager) StartContainer(
	ctx context.Context,
	containerID string,
) (sofaexecutor.ContainerStartResult, error) {
	response, err := m.client.StartContainer(ctx, &nibexecutorv1.StartContainerRequest{ContainerId: containerID})
	if err != nil {
		return sofaexecutor.ContainerStartResult{}, mapSandboxRPCError(err)
	}
	return sofaexecutor.ContainerStartResult{
		ContainerID:    response.GetContainerId(),
		ForwardedPorts: maps.Clone(response.GetForwardedPorts()),
		ContainerIP:    response.GetContainerIp(),
	}, nil
}

func (m *grpcSandboxManager) ExecStream(
	ctx context.Context,
	req sofaexecutor.ExecStreamRequest,
	onChunk func(sofaexecutor.ExecStreamChunk) error,
) (sofaexecutor.ExecStreamResult, error) {
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := m.client.ExecStream(streamCtx, &nibexecutorv1.ExecStreamRequest{
		ContainerId:    req.ContainerID,
		WorkingDir:     req.WorkingDir,
		Command:        append([]string(nil), req.Command...),
		Env:            maps.Clone(req.Env),
		Stdin:          append([]byte(nil), req.Stdin...),
		TimeoutSeconds: req.TimeoutSeconds,
	})
	if err != nil {
		return sofaexecutor.ExecStreamResult{}, mapSandboxRPCError(err)
	}
	for {
		chunk, recvErr := stream.Recv()
		if recvErr != nil {
			if errors.Is(recvErr, io.EOF) {
				return sofaexecutor.ExecStreamResult{}, errors.New("exec stream closed without terminal chunk")
			}
			return sofaexecutor.ExecStreamResult{}, mapSandboxRPCError(recvErr)
		}
		if chunk.GetTerminal() {
			return sofaexecutor.ExecStreamResult{
				ExitCode:     chunk.GetExitCode(),
				ErrorMessage: chunk.GetErrorMessage(),
			}, nil
		}
		if onChunk == nil {
			continue
		}
		if err := onChunk(sofaexecutor.ExecStreamChunk{
			Stream: chunk.GetStream(),
			Data:   append([]byte(nil), chunk.GetData()...),
		}); err != nil {
			cancel()
			return sofaexecutor.ExecStreamResult{}, err
		}
	}
}

func (m *grpcSandboxManager) ForwardEndpoint(
	ctx context.Context,
	req sofaexecutor.ForwardEndpointRequest,
) (sofaexecutor.ForwardEndpointResult, error) {
	response, err := m.client.ForwardEndpoint(ctx, &nibexecutorv1.ForwardEndpointRequest{
		SandboxId:         req.SandboxID,
		ContainerId:       req.ContainerID,
		ContainerPort:     req.ContainerPort,
		ScratchUdsSubpath: req.ScratchUDSSubpath,
	})
	if err != nil {
		return sofaexecutor.ForwardEndpointResult{}, mapSandboxRPCError(err)
	}
	return sofaexecutor.ForwardEndpointResult{
		HostEndpoint:      response.GetHostEndpoint(),
		ContainerEndpoint: response.GetContainerEndpoint(),
	}, nil
}

func (m *grpcSandboxManager) RemoveContainer(ctx context.Context, containerID string) (bool, error) {
	response, err := m.client.RemoveContainer(ctx, &nibexecutorv1.RemoveContainerRequest{ContainerId: containerID})
	if err != nil {
		return false, mapSandboxRPCError(err)
	}
	return response.GetRemoved(), nil
}

func (m *grpcSandboxManager) DestroySandbox(ctx context.Context, sandboxID string) (bool, error) {
	response, err := m.client.DestroySandbox(ctx, &nibexecutorv1.DestroySandboxRequest{SandboxId: sandboxID})
	if err != nil {
		return false, mapSandboxRPCError(err)
	}
	return response.GetDestroyed(), nil
}

func mapSandboxRPCError(err error) error {
	if err == nil {
		return nil
	}
	st, ok := status.FromError(err)
	if !ok {
		return err
	}
	switch st.Code() {
	case codes.PermissionDenied:
		return fmt.Errorf("%w: %s", sofaexecutor.ErrSandboxPermissionDenied, st.Message())
	case codes.InvalidArgument:
		return fmt.Errorf("%w: %s", sofaexecutor.ErrSandboxInvalidArgument, st.Message())
	case codes.NotFound:
		return fmt.Errorf("%w: %s", sofaexecutor.ErrSandboxNotFound, st.Message())
	case codes.Canceled:
		return fmt.Errorf("%w: %s", context.Canceled, st.Message())
	case codes.DeadlineExceeded:
		return fmt.Errorf("%w: %s", context.DeadlineExceeded, st.Message())
	default:
		return err
	}
}
