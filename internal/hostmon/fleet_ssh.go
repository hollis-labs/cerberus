package hostmon

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/hollis-labs/cerberus/internal/fleetssh"
	"github.com/hollis-labs/cerberus/internal/gate"
	"github.com/hollis-labs/cerberus/internal/redact"
)

func (f *Fleet) SSH(ctx context.Context, action string, names []string, ack bool, approval string) (fleetssh.Report, error) {
	var result fleetssh.Report
	if action == "sync" {
		if f.Gate == nil {
			return result, ErrNoGate
		}
		op, known := HostDefinition().Operation(OpFleetSSHSync)
		call, err := f.Gate.Begin(ctx, gate.Spec{Connector: "host", Operation: OpFleetSSHSync, Op: op, Known: known, Config: map[string]any{"hosts": strings.Join(names, ",")}, Acknowledged: ack, ApprovalID: approval, Resources: f.Resources})
		if err != nil {
			return result, err
		}
		defer func() {
			if err == nil && len(result.Failures) > 0 {
				err = errors.New("fleet SSH sync incomplete")
			}
			call.Finish(err)
		}()
		if !ack {
			err = gate.NewError("host", OpFleetSSHSync, gate.CodeAckRequired, redact.Guidance("fleet SSH sync requires acknowledgment"))
			return result, err
		}
		result, err = f.runSSH(ctx, action, names)
		return result, err
	}
	return f.runSSH(ctx, action, names)
}

func (f *Fleet) runSSH(ctx context.Context, action string, names []string) (fleetssh.Report, error) {
	file, err := f.Prober.Load()
	if err != nil {
		return fleetssh.Report{}, err
	}
	cfg, err := fleetssh.Load(fleetssh.CompanionPath(f.Prober.o.HostsPath))
	if err != nil {
		return fleetssh.Report{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	result, err := fleetssh.Run(ctx, file, cfg, f.isLocal, action, names)
	if err != nil {
		return result, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	return result, nil
}
