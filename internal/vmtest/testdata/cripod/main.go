// cripod drives a node's container runtime through CRI as the kubelet does, for
// a node that carries no CRI client. It runs on the node as:
//
//	cripod run HANDLER IMAGE   start a host-network pod with containers first and second
//	cripod status ID           print a container's state and process
//	cripod remove POD          stop and remove the pod
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	runtimeapi "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "cripod:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	connection, err := grpc.NewClient("unix:///run/containerd/containerd.sock", grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return err
	}
	defer connection.Close()
	runtime := runtimeapi.NewRuntimeServiceClient(connection)

	switch {
	case len(args) == 3 && args[0] == "run":
		return runPod(ctx, runtime, args[1], args[2])
	case len(args) == 2 && args[0] == "status":
		return status(ctx, runtime, args[1])
	case len(args) == 2 && args[0] == "remove":
		if _, err := runtime.StopPodSandbox(ctx, &runtimeapi.StopPodSandboxRequest{PodSandboxId: args[1]}); err != nil {
			return err
		}
		_, err := runtime.RemovePodSandbox(ctx, &runtimeapi.RemovePodSandboxRequest{PodSandboxId: args[1]})
		return err
	}
	return fmt.Errorf("unknown arguments %q", args)
}

func runPod(ctx context.Context, runtime runtimeapi.RuntimeServiceClient, handler, image string) error {
	pod := &runtimeapi.PodSandboxConfig{
		Metadata: &runtimeapi.PodSandboxMetadata{Name: "vmtest", Namespace: "default", Uid: "vmtest"},
		Linux: &runtimeapi.LinuxPodSandboxConfig{SecurityContext: &runtimeapi.LinuxSandboxSecurityContext{
			NamespaceOptions: &runtimeapi.NamespaceOption{Network: runtimeapi.NamespaceMode_NODE},
		}},
	}
	sandbox, err := runtime.RunPodSandbox(ctx, &runtimeapi.RunPodSandboxRequest{Config: pod, RuntimeHandler: handler})
	if err != nil {
		return fmt.Errorf("run pod: %w", err)
	}
	started := struct {
		Pod        string            `json:"pod"`
		Containers map[string]string `json:"containers"`
	}{Pod: sandbox.PodSandboxId, Containers: map[string]string{}}
	for _, name := range []string{"first", "second"} {
		created, err := runtime.CreateContainer(ctx, &runtimeapi.CreateContainerRequest{
			PodSandboxId:  sandbox.PodSandboxId,
			SandboxConfig: pod,
			Config: &runtimeapi.ContainerConfig{
				Metadata: &runtimeapi.ContainerMetadata{Name: name},
				Image:    &runtimeapi.ImageSpec{Image: image},
				Linux:    &runtimeapi.LinuxContainerConfig{},
			},
		})
		if err != nil {
			return fmt.Errorf("create container %s: %w", name, err)
		}
		if _, err := runtime.StartContainer(ctx, &runtimeapi.StartContainerRequest{ContainerId: created.ContainerId}); err != nil {
			return fmt.Errorf("start container %s: %w", name, err)
		}
		started.Containers[name] = created.ContainerId
	}
	return json.NewEncoder(os.Stdout).Encode(started)
}

func status(ctx context.Context, runtime runtimeapi.RuntimeServiceClient, id string) error {
	response, err := runtime.ContainerStatus(ctx, &runtimeapi.ContainerStatusRequest{ContainerId: id, Verbose: true})
	if err != nil {
		return err
	}
	// containerd reports the process only in its verbose information.
	var info struct {
		PID int `json:"pid"`
	}
	if err := json.Unmarshal([]byte(response.Info["info"]), &info); err != nil {
		return fmt.Errorf("decode container information: %w", err)
	}
	return json.NewEncoder(os.Stdout).Encode(struct {
		State string `json:"state"`
		PID   int    `json:"pid"`
	}{State: response.Status.State.String(), PID: info.PID})
}
