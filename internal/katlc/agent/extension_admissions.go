package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"

	"github.com/katl-dev/katl/internal/extensionprovenance"
	"github.com/katl-dev/katl/internal/generation"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
	"github.com/katl-dev/katl/internal/persistedrecord"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// GetExtensionAdmissions returns the admissions in a generation's extension
// records with their evidence, so that a workstation can verify them again. The
// node itself never checks the evidence. A generation that exists and holds no
// admissions answers an empty list, which leaves NotFound to mean that the
// generation does not exist.
func (s *Server) GetExtensionAdmissions(ctx context.Context, req *agentapi.GetExtensionAdmissionsRequest) (*agentapi.ExtensionAdmissions, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	id := strings.TrimSpace(req.GetGenerationId())
	if id == "" {
		current, err := currentGenerationID(s.Root)
		if err != nil {
			return nil, status.Errorf(codes.FailedPrecondition, "resolve current generation: %v", err)
		}
		id = current
	} else if _, err := generation.GenerationDir(s.Root, id); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	records, err := generation.ReadExtensionRecords(s.Root, id)
	switch {
	case errors.Is(err, generation.ErrExtensionRecordsDamaged):
		return nil, status.Error(codes.DataLoss, err.Error())
	case errors.Is(err, persistedrecord.ErrUnsupportedRecord):
		return nil, status.Errorf(codes.FailedPrecondition, "a newer release wrote the records of generation %s: %v", id, err)
	case errors.Is(err, os.ErrNotExist):
		return nil, status.Errorf(codes.NotFound, "generation %s does not exist", id)
	case err != nil:
		return nil, status.Errorf(codes.Internal, "read extension records of generation %s: %v", id, err)
	}

	var admissions []extensionprovenance.Record
	if records != nil {
		admissions = records.Admissions
	}
	data, err := json.Marshal(extensionprovenance.NewRecords(admissions))
	if err != nil {
		return nil, status.Errorf(codes.Internal, "encode extension admissions of generation %s: %v", id, err)
	}
	return &agentapi.ExtensionAdmissions{GenerationId: id, Records: data}, nil
}
