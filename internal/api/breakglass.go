package api

import (
	"strings"

	"github.com/hollis-labs/cerberus/internal/gate"
	"github.com/hollis-labs/cerberus/internal/redact"
)

// Break glass (P3-5b) over the API: the old socket's …/break-glass form of a resource verb
// (/api/resources/{id}/{verb}/break-glass), a pipeline run (/api/pipelines/{id}/run/break-glass)
// and a connector operation (/api/connectors/{id}/operations/{op}/break-glass), each with its
// base route's body and scope plus break_glass {reason, typed}. Only that form reads
// break_glass: on the base route it is ignored, so a caller never breaks glass by accident. The
// gate decides the rest (gate.breakGlassOnCall): a caller holding cerberus.approve gets past an
// approve, never a deny, limited per target by policy's break_glass, recorded and followed up
// until a holder of cerberus.approve acknowledges it (POST /api/approvals/{id}/ack-break-glass).

// breakGlassForm is the suffix of a break-glass route.
const breakGlassForm = "/break-glass"

// errBreakGlassWithoutReason refuses a break-glass request that gives no reason (main's
// socket_server.go).
var errBreakGlassWithoutReason = redact.Guidance("a break-glass route needs break_glass.reason, which goes on its record; nothing ran")

// breakGlassOf is a break-glass route's break_glass, which must carry a reason.
func breakGlassOf(bg *gate.BreakGlassRequest) (*gate.BreakGlassRequest, error) {
	if bg == nil || strings.TrimSpace(bg.Reason) == "" {
		return nil, errBreakGlassWithoutReason
	}
	out := *bg
	return &out, nil
}
