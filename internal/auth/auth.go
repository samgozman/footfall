// Package auth resolves which install sent an ingest request.
package auth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/samgozman/footfall/internal/attest"
	"github.com/samgozman/footfall/internal/store"
)

// Request headers.
const (
	HeaderKeyID     = "Footfall-Key-Id"
	HeaderAssertion = "Footfall-Assertion"
	HeaderInstall   = "Footfall-Install"
)

// Typed rejections; the HTTP layer maps them to status codes.
var (
	ErrUnauthorized = errors.New("unauthorized")
	ErrUnknown      = errors.New("unknown install")
	ErrWithdrawn    = errors.New("install withdrawn")
)

// Principal is the authenticated caller.
type Principal struct {
	Install store.Install
	// ClientInstallHash is set for unattested callers, also when the install does not exist yet.
	ClientInstallHash []byte
}

// Authenticator resolves the caller of an ingest request or returns a typed rejection.
type Authenticator interface {
	Authenticate(ctx context.Context, app store.App, h http.Header, body []byte) (Principal, error)
}

// Store is the subset of the store the authenticators need.
type Store interface {
	KeyByID(ctx context.Context, keyID []byte) (store.AttestKey, error)
	AdvanceCounter(ctx context.Context, keyID []byte, counter uint32, now time.Time) error
	UnattestedInstall(ctx context.Context, n store.NewInstall, create bool) (store.Install, error)
	IsWithdrawnIdentity(ctx context.Context, hash []byte) (bool, error)
}

// unknownOrWithdrawn tells an identifier the server never saw from one whose install was withdrawn and anonymized.
func unknownOrWithdrawn(ctx context.Context, s Store, kind string, id []byte) error {
	gone, err := s.IsWithdrawnIdentity(ctx, store.TombstoneHash(kind, id))
	switch {
	case err != nil:
		return err
	case gone:
		return ErrWithdrawn
	default:
		return ErrUnknown
	}
}

// Chain picks App Attest when a key id is present and the unattested path otherwise.
type Chain struct {
	AppAttest  Authenticator
	Unattested Authenticator
}

// Authenticate dispatches on the request headers.
func (c Chain) Authenticate(ctx context.Context, app store.App, h http.Header, body []byte) (Principal, error) {
	switch {
	case h.Get(HeaderKeyID) != "":
		return c.AppAttest.Authenticate(ctx, app, h, body)
	case h.Get(HeaderInstall) != "":
		return c.Unattested.Authenticate(ctx, app, h, body)
	default:
		return Principal{}, fmt.Errorf("%w: no credentials", ErrUnauthorized)
	}
}

// AppAttest verifies an App Attest assertion over the raw request body.
type AppAttest struct {
	Store Store
	Now   func() time.Time
}

// Authenticate implements Authenticator. An unknown key returns ErrUnknown before any signature check.
func (a AppAttest) Authenticate(ctx context.Context, app store.App, h http.Header, body []byte) (Principal, error) {
	keyID, err := base64.StdEncoding.DecodeString(h.Get(HeaderKeyID))
	if err != nil {
		return Principal{}, fmt.Errorf("%w: key id is not base64", ErrUnauthorized)
	}
	key, err := a.Store.KeyByID(ctx, keyID)
	if errors.Is(err, store.ErrNotFound) {
		return Principal{}, unknownOrWithdrawn(ctx, a.Store, "key", keyID)
	}
	if err != nil {
		return Principal{}, err
	}
	if key.Install.AppID != app.ID {
		return Principal{}, fmt.Errorf("%w: key belongs to another app", ErrUnauthorized)
	}
	assertion, err := base64.StdEncoding.DecodeString(h.Get(HeaderAssertion))
	if err != nil || len(assertion) == 0 {
		return Principal{}, fmt.Errorf("%w: missing assertion", ErrUnauthorized)
	}
	counter, err := attest.VerifyAssertion(attest.AssertionInput{
		Assertion: assertion, ClientData: body, PublicKey: key.PublicKey, AppID: key.RPID, Counter: key.Counter,
	})
	if err != nil {
		return Principal{}, fmt.Errorf("%w: %w", ErrUnauthorized, err)
	}
	if err := a.Store.AdvanceCounter(ctx, keyID, counter, a.Now()); errors.Is(err, store.ErrStaleCounter) {
		return Principal{}, fmt.Errorf("%w: %w", ErrUnauthorized, attest.ErrCounter)
	} else if err != nil {
		return Principal{}, err
	}
	return Principal{Install: key.Install}, nil
}

// Unattested maps a random client UUID to an install, for devices that cannot attest.
type Unattested struct {
	Store Store
}

// Authenticate implements Authenticator. It never creates an install; see ClientInstallHash.
func (u Unattested) Authenticate(ctx context.Context, app store.App, h http.Header, _ []byte) (Principal, error) {
	if !app.AllowUnattested {
		return Principal{}, fmt.Errorf("%w: app requires App Attest", ErrUnauthorized)
	}
	id, err := uuid.Parse(strings.TrimSpace(h.Get(HeaderInstall)))
	if err != nil || id == uuid.Nil {
		return Principal{}, fmt.Errorf("%w: install id is not a UUID", ErrUnauthorized)
	}
	p := Principal{ClientInstallHash: ClientInstallHash(app.ID, id.String())}
	in, err := u.Store.UnattestedInstall(ctx, store.NewInstall{ClientInstallHash: p.ClientInstallHash}, false)
	if errors.Is(err, store.ErrNotFound) {
		return p, unknownOrWithdrawn(ctx, u.Store, "install", p.ClientInstallHash)
	}
	if err != nil {
		return Principal{}, err
	}
	if in.AppID != app.ID {
		return Principal{}, fmt.Errorf("%w: install belongs to another app", ErrUnauthorized)
	}
	p.Install = in
	return p, nil
}

// ClientInstallHash is what the server stores instead of the client UUID (canonical lowercase form).
func ClientInstallHash(appID, clientUUID string) []byte {
	h := sha256.Sum256([]byte(appID + ":" + strings.ToLower(clientUUID)))
	return h[:]
}

// ShortHash identifies a key id in logs without logging it.
func ShortHash(b []byte) string {
	h := sha256.Sum256(b)
	return base64.RawURLEncoding.EncodeToString(h[:6])
}
