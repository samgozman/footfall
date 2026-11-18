package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	nethttpmiddleware "github.com/oapi-codegen/nethttp-middleware"

	"github.com/samgozman/footfall/internal/attest"
	"github.com/samgozman/footfall/internal/auth"
	"github.com/samgozman/footfall/internal/ingest"
	"github.com/samgozman/footfall/internal/metrics"
	"github.com/samgozman/footfall/internal/ratelimit"
	"github.com/samgozman/footfall/internal/reporting"
	"github.com/samgozman/footfall/internal/store"
)

const challengeTTL = 5 * time.Minute

// Limits are requests per hour per key.
type Limits struct {
	AttestedInstall   int
	UnattestedInstall int
	IP                int
	Consent           int
	// Failures caps unknown apps, unknown installs and failed authentication per client IP.
	Failures int
	// Enrolments caps new unattested installs and attestation challenges across all clients.
	Enrolments int
}

// DefaultLimits are the production rate limits.
var DefaultLimits = Limits{AttestedInstall: 60, UnattestedInstall: 12, IP: 30, Consent: 10, Failures: 30, Enrolments: 2000}

// Deps are the server's collaborators.
type Deps struct {
	Store          *store.Store
	Verifier       *attest.Verifier
	Metrics        *metrics.Metrics
	Logger         *slog.Logger
	Now            func() time.Time
	TrustedProxies []netip.Prefix
	Limits         Limits
}

// Server implements StrictServerInterface.
type Server struct {
	d          Deps
	auth       auth.Authenticator
	attested   *ratelimit.Limiter
	unattested *ratelimit.Limiter
	attestIP   *ratelimit.Limiter
	ingestIP   *ratelimit.Limiter
	consentIP  *ratelimit.Limiter
	failIP     *ratelimit.Limiter
	enrol      *ratelimit.Limiter
}

var _ StrictServerInterface = (*Server)(nil)

// NewHandler builds the full HTTP handler: metrics, body handling, OpenAPI validation and routes.
func NewHandler(d Deps) (http.Handler, error) {
	if d.Now == nil {
		d.Now = time.Now
	}
	s := &Server{
		d: d,
		auth: auth.Chain{
			AppAttest:  auth.AppAttest{Store: d.Store, Now: d.Now},
			Unattested: auth.Unattested{Store: d.Store},
		},
		attested:   ratelimit.New(d.Limits.AttestedInstall, d.Now),
		unattested: ratelimit.New(d.Limits.UnattestedInstall, d.Now),
		attestIP:   ratelimit.New(d.Limits.IP, d.Now),
		ingestIP:   ratelimit.New(d.Limits.IP, d.Now),
		consentIP:  ratelimit.New(d.Limits.Consent, d.Now),
		failIP:     ratelimit.New(d.Limits.Failures, d.Now),
		enrol:      ratelimit.New(d.Limits.Enrolments, d.Now),
	}

	spec, err := GetSwagger()
	if err != nil {
		return nil, fmt.Errorf("load embedded spec: %w", err)
	}
	spec.Servers = nil
	validator := nethttpmiddleware.OapiRequestValidatorWithOptions(spec, &nethttpmiddleware.Options{
		SilenceServersWarning: true,
		// Validation errors go back to the caller; keep them to the reason, without echoing the input.
		Options: openapi3filter.Options{
			SchemaValidationOptions: []openapi3.SchemaValidationOption{openapi3.DisableSchemaErrorDetails()},
		},
		ErrorHandlerWithOpts: func(_ context.Context, err error, w http.ResponseWriter, _ *http.Request, o nethttpmiddleware.ErrorHandlerOpts) {
			writeError(w, o.StatusCode, err.Error())
		},
	})

	strict := NewStrictHandlerWithOptions(s, nil, StrictHTTPServerOptions{
		RequestErrorHandlerFunc: func(w http.ResponseWriter, _ *http.Request, err error) {
			writeError(w, http.StatusBadRequest, err.Error())
		},
		ResponseErrorHandlerFunc: func(w http.ResponseWriter, r *http.Request, err error) {
			d.Logger.ErrorContext(r.Context(), "request failed", slog.String("route", r.URL.Path), slog.Any("error", err))
			// A client that hung up cancels the request's database work; that's not a server fault.
			if r.Context().Err() == nil {
				reporting.CaptureError(err, map[string]string{"route": r.URL.Path})
			}
			writeError(w, http.StatusInternalServerError, "internal error")
		},
	})
	routes := HandlerWithOptions(strict, StdHTTPServerOptions{
		BaseRouter: http.NewServeMux(),
		ErrorHandlerFunc: func(w http.ResponseWriter, _ *http.Request, err error) {
			writeError(w, http.StatusBadRequest, err.Error())
		},
	})
	return withMetrics(d.Metrics, withRecover(d.Logger, withRequestInfo(d.TrustedProxies, validator(routes)))), nil
}

// GetHealthz reports whether the database answers.
func (s *Server) GetHealthz(ctx context.Context, _ GetHealthzRequestObject) (GetHealthzResponseObject, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := s.d.Store.Ping(ctx); err != nil {
		return GetHealthz503JSONResponse{Error: "database unavailable"}, nil
	}
	return GetHealthz204Response{}, nil
}

func (s *Server) limited(l *ratelimit.Limiter, scope, key string) (int, bool) {
	ok, wait := l.Allow(key)
	if ok {
		return 0, false
	}
	s.d.Metrics.RateLimited.WithLabelValues(scope).Inc()
	return ratelimit.RetryAfterSeconds(wait), true
}

// blocked refuses clients that used up their failure budget, before any database work.
func (s *Server) blocked(ctx context.Context) (int, bool) {
	ok, wait := s.failIP.Peek(infoFrom(ctx).ipKey)
	if ok {
		return 0, false
	}
	s.d.Metrics.RateLimited.WithLabelValues("failures_ip").Inc()
	return ratelimit.RetryAfterSeconds(wait), true
}

func (s *Server) failed(ctx context.Context) {
	s.failIP.Allow(infoFrom(ctx).ipKey)
}

func rateLimited(retry int) RateLimitedJSONResponse {
	return RateLimitedJSONResponse{Body: Error{Error: "rate limited"}, Headers: RateLimitedResponseHeaders{RetryAfter: retry}}
}

// appStatus loads an app; status is 0 when it may be used.
func (s *Server) appStatus(ctx context.Context, id string, allowDisabled bool) (store.App, int, error) {
	app, err := s.d.Store.GetApp(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		s.failed(ctx)
		return app, http.StatusNotFound, nil
	}
	if err != nil {
		return app, 0, err
	}
	if !app.Enabled && !allowDisabled {
		return app, http.StatusGone, nil
	}
	return app, 0, nil
}

// PostAttestChallenge issues a single-use challenge.
func (s *Server) PostAttestChallenge(ctx context.Context, req PostAttestChallengeRequestObject) (PostAttestChallengeResponseObject, error) {
	if retry, ok := s.blocked(ctx); ok {
		return PostAttestChallenge429JSONResponse{rateLimited(retry)}, nil
	}
	if retry, ok := s.limited(s.attestIP, "attest_ip", infoFrom(ctx).ipKey); ok {
		return PostAttestChallenge429JSONResponse{rateLimited(retry)}, nil
	}
	app, status, err := s.appStatus(ctx, req.Body.AppId, false)
	switch {
	case err != nil:
		return nil, err
	case status == http.StatusNotFound:
		return PostAttestChallenge404JSONResponse{Error: "unknown app"}, nil
	case status == http.StatusGone:
		return PostAttestChallenge410JSONResponse{Error: "app disabled"}, nil
	case len(app.AttestEnvs) == 0:
		return PostAttestChallenge400JSONResponse{ErrorJSONResponse{Error: "app does not accept App Attest"}}, nil
	}
	if retry, ok := s.limited(s.enrol, "enrolments", "all"); ok {
		return PostAttestChallenge429JSONResponse{rateLimited(retry)}, nil
	}
	challenge := make([]byte, 32)
	_, _ = rand.Read(challenge)
	expires := s.d.Now().Add(challengeTTL)
	if err := s.d.Store.CreateChallenge(ctx, app.ID, challenge, expires); err != nil {
		return nil, err
	}
	return PostAttestChallenge201JSONResponse{Challenge: challenge, ExpiresAt: expires.UTC()}, nil
}

// PostAttest verifies an attestation and creates the install.
func (s *Server) PostAttest(ctx context.Context, req PostAttestRequestObject) (PostAttestResponseObject, error) {
	if retry, ok := s.blocked(ctx); ok {
		return PostAttest429JSONResponse{rateLimited(retry)}, nil
	}
	if retry, ok := s.limited(s.attestIP, "attest_ip", infoFrom(ctx).ipKey); ok {
		return PostAttest429JSONResponse{rateLimited(retry)}, nil
	}
	b := req.Body
	app, status, err := s.appStatus(ctx, b.AppId, false)
	switch {
	case err != nil:
		return nil, err
	case status == http.StatusNotFound:
		return PostAttest404JSONResponse{Error: "unknown app"}, nil
	case status == http.StatusGone:
		return PostAttest410JSONResponse{Error: "app disabled"}, nil
	}
	now := s.d.Now()
	if err := s.d.Store.ConsumeChallenge(ctx, app.ID, b.Challenge, now); errors.Is(err, store.ErrNotFound) {
		s.d.Metrics.AuthFailures.WithLabelValues("attestation", "challenge").Inc()
		s.failed(ctx)
		return PostAttest401JSONResponse{Error: "unknown or expired challenge"}, nil
	} else if err != nil {
		return nil, err
	}

	envs := make([]attest.Environment, 0, len(app.AttestEnvs))
	for _, e := range app.AttestEnvs {
		envs = append(envs, attest.Environment(e))
	}
	cdh := sha256.Sum256(b.Challenge)
	att, err := s.d.Verifier.VerifyAttestation(attest.AttestationInput{
		Attestation: b.Attestation, KeyID: b.KeyId, ClientDataHash: cdh[:], AppIDs: app.RPIDs(), Environments: envs,
	})
	if err != nil {
		reason := attest.Reason(err)
		s.d.Metrics.AuthFailures.WithLabelValues("attestation", reason).Inc()
		s.d.Logger.InfoContext(ctx, "attestation rejected", slog.String("app", app.ID),
			slog.String("key", auth.ShortHash(b.KeyId)), slog.String("reason", reason))
		s.failed(ctx)
		return PostAttest401JSONResponse{Error: "attestation rejected: " + reason}, nil
	}

	id, err := s.d.Store.CreateAttestedInstall(ctx, store.NewInstall{
		AppID: app.ID, Attested: true, UserID: b.UserId, ReConsent: b.ReConsent, Now: now,
	}, b.KeyId, att.AppID, att.PublicKey)
	if errors.Is(err, store.ErrExists) {
		s.failed(ctx)
		return PostAttest401JSONResponse{Error: "key already registered"}, nil
	}
	if err != nil {
		return nil, err
	}
	return PostAttest201JSONResponse{InstallId: id}, nil
}

// PostEvents ingests one batch.
func (s *Server) PostEvents(ctx context.Context, req PostEventsRequestObject) (PostEventsResponseObject, error) {
	if retry, ok := s.blocked(ctx); ok {
		return PostEvents429JSONResponse{rateLimited(retry)}, nil
	}
	b := req.Body
	app, status, err := s.appStatus(ctx, b.AppId, false)
	switch {
	case err != nil:
		return nil, err
	case status == http.StatusNotFound:
		return PostEvents404JSONResponse{Error: "unknown app"}, nil
	case status == http.StatusGone:
		return PostEvents410JSONResponse{Error: "app disabled"}, nil
	}
	info := infoFrom(ctx)
	if info.header.Get(auth.HeaderKeyID) == "" {
		if retry, ok := s.limited(s.ingestIP, "unattested_ip", info.ipKey); ok {
			return PostEvents429JSONResponse{rateLimited(retry)}, nil
		}
	}

	now := s.d.Now()
	p, err := s.auth.Authenticate(ctx, app, info.header, info.rawBody)
	if errors.Is(err, auth.ErrWithdrawn) {
		return PostEvents410JSONResponse{Error: "install withdrawn"}, nil
	}
	if errors.Is(err, auth.ErrUnknown) && p.ClientInstallHash != nil {
		if retry, ok := s.limited(s.enrol, "enrolments", "all"); ok {
			return PostEvents429JSONResponse{rateLimited(retry)}, nil
		}
		p.Install, err = s.d.Store.UnattestedInstall(ctx, store.NewInstall{
			AppID: app.ID, ClientInstallHash: p.ClientInstallHash, UserID: b.UserId,
			AppVersion: b.Context.AppVersion, Platform: b.Context.Platform, ReConsent: b.ReConsent, Now: now,
		}, true)
	}
	if msg, failed := s.authFailure(ctx, err, "assertion"); failed {
		return PostEvents401JSONResponse{Error: msg}, nil
	} else if err != nil {
		return nil, err
	}
	if p.Install.Withdrawn {
		return PostEvents410JSONResponse{Error: "install withdrawn"}, nil
	}
	limiter, scope := s.unattested, "unattested_install"
	if p.Install.Attested {
		limiter, scope = s.attested, "attested_install"
	}
	if retry, ok := s.limited(limiter, scope, p.Install.ID); ok {
		return PostEvents429JSONResponse{rateLimited(retry)}, nil
	}

	resp, err := s.ingest(ctx, app, p.Install, b, now)
	if errors.Is(err, store.ErrWithdrawn) {
		return PostEvents410JSONResponse{Error: "install withdrawn"}, nil
	}
	if err != nil {
		return nil, err
	}
	return PostEvents202JSONResponse(resp), nil
}

func (s *Server) authFailure(ctx context.Context, err error, kind string) (string, bool) {
	if !errors.Is(err, auth.ErrUnauthorized) && !errors.Is(err, auth.ErrUnknown) {
		return "", false
	}
	s.failed(ctx)
	reason := "unknown_install"
	if errors.Is(err, auth.ErrUnauthorized) {
		reason = attest.Reason(err)
	}
	s.d.Metrics.AuthFailures.WithLabelValues(kind, reason).Inc()
	return "authentication failed: " + reason, true
}

func (s *Server) ingest(ctx context.Context, app store.App, in store.Install, b *Batch, now time.Time) (BatchResponse, error) {
	resp := BatchResponse{
		Rejected: []RejectedEvent{},
		Config:   ClientConfig{Enabled: ingest.Enabled(app, b.Context.AppVersion), FlushIntervalS: ingest.FlushIntervalS, MaxBatch: ingest.MaxEvents},
	}
	if !resp.Config.Enabled {
		s.d.Metrics.Batches.WithLabelValues(app.ID, "below_min_version").Inc()
		return resp, nil
	}
	var allowed map[string]bool
	if app.StrictEvents {
		var err error
		if allowed, err = s.d.Store.AllowedEvents(ctx, app.ID); err != nil {
			return resp, err
		}
	}
	events := make([]ingest.Event, 0, len(b.Events))
	for _, e := range b.Events {
		events = append(events, ingest.Event{
			ID: e.Id, Name: e.Name, TS: e.Ts, SessionID: e.SessionId, Seq: e.Seq, Screen: e.Screen,
			ParentScreen: e.ParentScreen, FlowID: e.FlowId, ParentFlowID: e.ParentFlowId, Props: e.Props,
		})
	}
	prep := ingest.Prepare(events, allowed, now)
	dup, err := s.d.Store.WriteBatch(ctx, store.Batch{
		AppID: app.ID, BatchID: b.BatchId, InstallID: in.ID, UserID: b.UserId, Attested: in.Attested, ReceivedAt: now,
		AppVersion: b.Context.AppVersion, Platform: b.Context.Platform, DeviceClass: b.Context.DeviceClass,
		OSVersion: b.Context.OsVersion, Events: prep.Rows, Profile: prep.Profile, Location: prep.Location,
	})
	if err != nil {
		return resp, err
	}
	if dup {
		resp.DuplicateBatch = true
		s.d.Metrics.Batches.WithLabelValues(app.ID, "duplicate").Inc()
		return resp, nil
	}
	resp.Accepted = len(prep.Rows)
	for _, r := range prep.Rejected {
		resp.Rejected = append(resp.Rejected, RejectedEvent{Id: r.ID, Reason: r.Reason})
	}
	s.d.Metrics.Batches.WithLabelValues(app.ID, "stored").Inc()
	s.d.Metrics.EventsAccepted.WithLabelValues(app.ID).Add(float64(resp.Accepted))
	for reason, n := range ingest.ReasonCounts(prep.Rejected) {
		s.d.Metrics.EventsRejected.WithLabelValues(app.ID, reason).Add(float64(n))
	}
	return resp, nil
}

// PostConsent counts one anonymous consent decision. Unknown apps and
// rate-limited callers get the same 204, so the endpoint reveals nothing.
func (s *Server) PostConsent(ctx context.Context, req PostConsentRequestObject) (PostConsentResponseObject, error) {
	if ok, _ := s.consentIP.Allow(infoFrom(ctx).ipKey); !ok {
		s.d.Metrics.RateLimited.WithLabelValues("consent_ip").Inc()
		return PostConsent204Response{}, nil
	}
	b := req.Body
	err := s.d.Store.CountConsent(ctx, b.AppId, string(b.Decision), b.Source, b.AppVersion, b.Platform, s.d.Now())
	if err != nil {
		return nil, err
	}
	return PostConsent204Response{}, nil
}

// PostWithdraw stops collection for the calling install and queues its anonymization.
func (s *Server) PostWithdraw(ctx context.Context, req PostWithdrawRequestObject) (PostWithdrawResponseObject, error) {
	if retry, ok := s.blocked(ctx); ok {
		return PostWithdraw429JSONResponse{rateLimited(retry)}, nil
	}
	app, status, err := s.appStatus(ctx, req.Body.AppId, true)
	if err != nil {
		return nil, err
	}
	if status == http.StatusNotFound {
		return PostWithdraw404JSONResponse{Error: "unknown app"}, nil
	}
	info := infoFrom(ctx)
	if info.header.Get(auth.HeaderKeyID) == "" {
		if retry, ok := s.limited(s.ingestIP, "unattested_ip", info.ipKey); ok {
			return PostWithdraw429JSONResponse{rateLimited(retry)}, nil
		}
	}
	p, err := s.auth.Authenticate(ctx, app, info.header, info.rawBody)
	if errors.Is(err, auth.ErrWithdrawn) {
		return PostWithdraw410JSONResponse{Error: "install withdrawn"}, nil
	}
	if errors.Is(err, auth.ErrUnknown) {
		s.failed(ctx)
		return PostWithdraw410JSONResponse{Error: "unknown install"}, nil
	}
	if msg, failed := s.authFailure(ctx, err, "assertion"); failed {
		return PostWithdraw401JSONResponse{Error: msg}, nil
	} else if err != nil {
		return nil, err
	}
	w := store.Withdrawal{Source: req.Body.Source, AppVersion: req.Body.AppVersion, Platform: req.Body.Platform}
	if err := s.d.Store.Withdraw(ctx, p.Install, w, s.d.Now()); err != nil {
		return nil, err
	}
	return PostWithdraw204Response{}, nil
}
