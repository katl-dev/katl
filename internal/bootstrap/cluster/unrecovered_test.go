package cluster

import (
	"context"
	"errors"
	"io"
	"testing"
	"testing/synctest"
	"time"

	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
	"google.golang.org/grpc"
)

type emptyWatchClient struct{ *fakeAgentClient }

func (emptyWatchClient) WatchOperation(context.Context, *agentapi.WatchOperationRequest, ...grpc.CallOption) (agentapi.KatlcAgent_WatchOperationClient, error) {
	return emptyWatchStream{}, nil
}

type emptyWatchStream struct {
	agentapi.KatlcAgent_WatchOperationClient
}

func (emptyWatchStream) Recv() (*agentapi.OperationEvent, error) { return nil, io.EOF }

// A bootstrap rerun resumes an active operation, so the wait can learn that it
// is unrecovered from the acceptance or from a later poll.
func TestBootstrapWaitStopsAtUnrecoveredOperation(t *testing.T) {
	unrecovered := &agentapi.OperationStatus{OperationId: "operation-1", RecoveryRequired: true, FailureReason: "boot default unavailable"}
	for name, initial := range map[string]*agentapi.OperationStatus{
		"at acceptance": unrecovered,
		"while waiting": {OperationId: "operation-1"},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()
				client := emptyWatchClient{&fakeAgentClient{getStatus: unrecovered}}

				_, err := waitOperationTerminal(ctx, "cp-1", client, &agentapi.OperationAccepted{OperationId: "operation-1", InitialStatus: initial}, AgentBootstrapDependencies{})

				var stopped *agentapi.UnrecoveredError
				if !errors.As(err, &stopped) || stopped.Reason != "boot default unavailable" {
					t.Fatalf("waitOperationTerminal() error = %v, want an unrecovered operation", err)
				}
			})
		})
	}
}
