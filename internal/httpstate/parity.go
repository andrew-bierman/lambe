package httpstate

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode"
)

// Sentinel errors for optional parity routes.
var (
	// ErrConfigUnavailable reports that config reads are not wired on the source.
	ErrConfigUnavailable = errors.New("config summary is unavailable")
	// ErrClaimsUnavailable reports that orphaned-claim operations are unavailable.
	ErrClaimsUnavailable = errors.New("orphaned claims are unavailable")
	// ErrClaimReleaseInvalid reports a claim release refused by safety checks.
	ErrClaimReleaseInvalid = errors.New("claim cannot be released")
	// ErrControlUnavailable reports that run control operations are unavailable.
	ErrControlUnavailable = errors.New("run control is unavailable")
	// ErrRunInvalid reports an invalid run spawn or cancel request.
	ErrRunInvalid = errors.New("invalid run request")
	// ErrRunNotFound reports an unknown run handle.
	ErrRunNotFound = errors.New("unknown run handle")
	// ErrRunDepthRefused reports a spawn blocked by the supervision depth ceiling.
	ErrRunDepthRefused = errors.New("spawn refused by supervision depth limit")
)

// OrphanClaim is one orphaned claim read from a claims source.
type OrphanClaim struct {
	// Issue is the claimed issue identifier.
	Issue string
	// Owner is the actor holding the claim.
	Owner string
	// Workspace is the issue's recorded workspace directory.
	Workspace string
	// WorkspacePresent reports whether Workspace currently exists on disk.
	WorkspacePresent bool
	// Since is when the claim was marked orphaned; zero when unknown.
	Since time.Time
	// Reason explains why the claim is orphaned.
	Reason string
}

type configSource interface {
	Config(ctx context.Context) (ConfigSummaryDTO, error)
}

type claimsSource interface {
	Claims(ctx context.Context) ([]OrphanClaim, time.Time, error)
	ReleaseClaim(ctx context.Context, req ClaimReleaseRequest) (ClaimReleaseResponse, error)
}

type runControlSource interface {
	SpawnRun(ctx context.Context, req RunSpawnRequest) (RunSpawnResponse, error)
	CancelRun(ctx context.Context, req RunCancelRequest) (RunCancelResponse, error)
}

// NewConfigResponse builds the GET /api/v1/config wire DTO from a non-secret
// summary and daemon identity so HTTP, CLI, and MCP share one conversion.
func NewConfigResponse(cfg ConfigSummaryDTO, id Daemon) ConfigResponse {
	if cfg.Trackers == nil {
		cfg.Trackers = []ConfigTrackerDTO{}
	}
	if cfg.Workflows == nil {
		cfg.Workflows = []ConfigWorkflowDTO{}
	}
	return ConfigResponse{
		SchemaVersion: SchemaVersion,
		Daemon:        daemonDTO(id),
		Config:        cfg,
	}
}

// NewClaimsResponse builds the GET /api/v1/claims wire DTO from orphaned claim
// records so HTTP, CLI, and MCP share one conversion.
func NewClaimsResponse(claims []OrphanClaim, asOf time.Time, id Daemon, now time.Time) ClaimsResponse {
	resp := ClaimsResponse{
		SchemaVersion: SchemaVersion,
		Daemon:        daemonDTO(id),
		AsOf:          formatTime(asOf),
		Claims:        make([]OrphanClaimDTO, 0, len(claims)),
	}
	for _, c := range claims {
		dto := OrphanClaimDTO{
			Issue:            c.Issue,
			Owner:            c.Owner,
			Workspace:        c.Workspace,
			WorkspacePresent: c.WorkspacePresent,
			Since:            formatTime(c.Since),
			Reason:           c.Reason,
		}
		if !c.Since.IsZero() {
			dto.AgeSeconds = int64(roundDuration(now.Sub(c.Since)) / time.Second)
		}
		resp.Claims = append(resp.Claims, dto)
	}
	return resp
}

func (s *Server) handleConfig(w http.ResponseWriter, r *http.Request) {
	src, ok := s.source.(configSource)
	if !ok {
		writeAuthError(w, http.StatusServiceUnavailable, "config_unavailable", ErrConfigUnavailable.Error())
		return
	}
	cfg, err := src.Config(r.Context())
	if err != nil {
		writeAuthError(w, http.StatusServiceUnavailable, "config_unavailable", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, NewConfigResponse(cfg, s.source.Identity()))
}

func (s *Server) handleClaims(w http.ResponseWriter, r *http.Request) {
	src, ok := s.source.(claimsSource)
	if !ok {
		writeAuthError(w, http.StatusServiceUnavailable, "claims_unavailable", ErrClaimsUnavailable.Error())
		return
	}
	claims, asOf, err := src.Claims(r.Context())
	if err != nil {
		writeAuthError(w, http.StatusServiceUnavailable, "claims_unavailable", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, NewClaimsResponse(claims, asOf, s.source.Identity(), time.Now()))
}

func (s *Server) handleClaimRelease(w http.ResponseWriter, r *http.Request) {
	src, ok := s.source.(claimsSource)
	if !ok {
		writeAuthError(w, http.StatusServiceUnavailable, "claims_unavailable", ErrClaimsUnavailable.Error())
		return
	}
	var req ClaimReleaseRequest
	if !decodeStrictJSON(w, r, 4096, &req) || !validIdentifier(req.Issue) || strings.HasPrefix(req.Issue, "-") {
		writeAuthError(w, http.StatusBadRequest, "bad_request", "provide an issue identifier and optional force boolean")
		return
	}
	_ = http.NewResponseController(w).SetReadDeadline(time.Time{})
	resp, err := src.ReleaseClaim(r.Context(), req)
	switch {
	case errors.Is(err, ErrClaimReleaseInvalid):
		writeAuthError(w, http.StatusUnprocessableEntity, "claim_release_refused", err.Error())
	case err != nil:
		writeAuthError(w, http.StatusServiceUnavailable, "claims_unavailable", err.Error())
	default:
		resp.SchemaVersion = SchemaVersion
		resp.Daemon = daemonDTO(s.source.Identity())
		writeJSON(w, http.StatusOK, resp)
	}
}

func (s *Server) handleRunSpawn(w http.ResponseWriter, r *http.Request) {
	src, ok := s.source.(runControlSource)
	if !ok {
		writeAuthError(w, http.StatusServiceUnavailable, "control_unavailable", ErrControlUnavailable.Error())
		return
	}
	var req RunSpawnRequest
	if !decodeStrictJSON(w, r, 64<<10, &req) || !validIdentifier(req.IssueID) || req.CallerDepth < 0 {
		writeAuthError(w, http.StatusBadRequest, "bad_request", "provide a valid issue_id, optional prompt/workspace, and non-negative caller_depth")
		return
	}
	_ = http.NewResponseController(w).SetReadDeadline(time.Time{})
	resp, err := src.SpawnRun(r.Context(), req)
	switch {
	case errors.Is(err, ErrRunDepthRefused):
		writeAuthError(w, http.StatusForbidden, "depth_refused", err.Error())
	case errors.Is(err, ErrRunInvalid):
		writeAuthError(w, http.StatusUnprocessableEntity, "run_invalid", err.Error())
	case err != nil:
		writeAuthError(w, http.StatusServiceUnavailable, "control_unavailable", err.Error())
	default:
		resp.SchemaVersion = SchemaVersion
		resp.Daemon = daemonDTO(s.source.Identity())
		writeJSON(w, http.StatusAccepted, resp)
	}
}

func (s *Server) handleRunCancel(w http.ResponseWriter, r *http.Request) {
	src, ok := s.source.(runControlSource)
	if !ok {
		writeAuthError(w, http.StatusServiceUnavailable, "control_unavailable", ErrControlUnavailable.Error())
		return
	}
	var req RunCancelRequest
	if !decodeStrictJSON(w, r, 4096, &req) || !validIdentifier(req.Handle) {
		writeAuthError(w, http.StatusBadRequest, "bad_request", "provide a valid run handle")
		return
	}
	_ = http.NewResponseController(w).SetReadDeadline(time.Time{})
	resp, err := src.CancelRun(r.Context(), req)
	switch {
	case errors.Is(err, ErrRunNotFound):
		writeAuthError(w, http.StatusNotFound, "not_found", err.Error())
	case errors.Is(err, ErrRunInvalid):
		writeAuthError(w, http.StatusUnprocessableEntity, "run_cancel_refused", err.Error())
	case err != nil:
		writeAuthError(w, http.StatusServiceUnavailable, "control_unavailable", err.Error())
	default:
		resp.SchemaVersion = SchemaVersion
		resp.Daemon = daemonDTO(s.source.Identity())
		writeJSON(w, http.StatusOK, resp)
	}
}

func (s *Server) handleMCP(w http.ResponseWriter, r *http.Request) {
	if s.mcpHandler == nil {
		s.jsonNotFound(w, r)
		return
	}
	defer func() { _ = http.NewResponseController(w).SetReadDeadline(time.Time{}) }()
	s.mcpHandler.ServeHTTP(w, r)
}

func decodeStrictJSON(w http.ResponseWriter, r *http.Request, limit int64, dst any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return false
	}
	return dec.Decode(new(json.RawMessage)) == io.EOF
}

func validIdentifier(value string) bool {
	return value != "" && len(value) <= 256 && strings.IndexFunc(value, func(r rune) bool {
		return unicode.IsControl(r) || unicode.IsSpace(r)
	}) == -1
}
