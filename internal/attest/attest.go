// Package attest verifies Apple App Attest attestations and assertions.
// It has no HTTP or database dependencies.
package attest

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/x509"
	_ "embed"
	"encoding/asn1"
	"encoding/binary"
	"errors"
	"fmt"
	"time"

	"github.com/fxamacker/cbor/v2"
)

// Environment is the App Attest environment a key was created in.
type Environment string

// App Attest environments. TestFlight builds attest in production.
const (
	Production  Environment = "production"
	Development Environment = "development"
)

// Verification failures; Reason maps them to short metric labels.
var (
	ErrFormat      = errors.New("malformed attestation data")
	ErrChain       = errors.New("certificate chain does not verify")
	ErrNonce       = errors.New("nonce mismatch")
	ErrKeyID       = errors.New("key id mismatch")
	ErrAppID       = errors.New("app id not registered")
	ErrEnvironment = errors.New("environment not allowed")
	ErrCounter     = errors.New("counter not increasing")
	ErrSignature   = errors.New("signature does not verify")
)

var (
	//go:embed apple_app_attestation_root_ca.pem
	appleRootPEM []byte

	nonceOID  = asn1.ObjectIdentifier{1, 2, 840, 113635, 100, 8, 2}
	aaguidDev = []byte("appattestdevelop")
	aaguidPrd = append([]byte("appattest"), make([]byte, 7)...)
)

// Verifier checks attestations against a root pool at a given time.
type Verifier struct {
	roots *x509.CertPool
	now   func() time.Time
}

// NewVerifier trusts only the embedded Apple App Attestation Root CA.
func NewVerifier() *Verifier {
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(appleRootPEM) {
		panic("attest: embedded Apple root CA does not parse")
	}
	return NewVerifierWithRoots(pool, time.Now)
}

// NewVerifierWithRoots is for tests that mint their own chain.
func NewVerifierWithRoots(roots *x509.CertPool, now func() time.Time) *Verifier {
	return &Verifier{roots: roots, now: now}
}

// AttestationInput is everything needed to verify one attestation.
type AttestationInput struct {
	Attestation    []byte
	KeyID          []byte
	ClientDataHash []byte
	AppIDs         []string
	Environments   []Environment
}

// Attestation is a verified App Attest key.
type Attestation struct {
	PublicKey   []byte
	AppID       string
	Environment Environment
}

type attestationObject struct {
	Fmt     string `cbor:"fmt"`
	AttStmt struct {
		X5C     [][]byte `cbor:"x5c"`
		Receipt []byte   `cbor:"receipt"`
	} `cbor:"attStmt"`
	AuthData []byte `cbor:"authData"`
}

// VerifyAttestation follows Apple's "Validating apps that connect to your server".
func (v *Verifier) VerifyAttestation(in AttestationInput) (Attestation, error) {
	var obj attestationObject
	if err := cbor.Unmarshal(in.Attestation, &obj); err != nil {
		return Attestation{}, fmt.Errorf("%w: %w", ErrFormat, err)
	}
	if obj.Fmt != "apple-appattest" || len(obj.AttStmt.X5C) < 2 {
		return Attestation{}, fmt.Errorf("%w: fmt %q with %d certificates", ErrFormat, obj.Fmt, len(obj.AttStmt.X5C))
	}
	leaf, err := v.verifyChain(obj.AttStmt.X5C)
	if err != nil {
		return Attestation{}, err
	}

	nonce := sha256.Sum256(append(bytes.Clone(obj.AuthData), in.ClientDataHash...))
	certNonce, err := leafNonce(leaf)
	if err != nil {
		return Attestation{}, err
	}
	if !bytes.Equal(nonce[:], certNonce) {
		return Attestation{}, ErrNonce
	}

	pub, ok := leaf.PublicKey.(*ecdsa.PublicKey)
	if !ok || pub.Curve != elliptic.P256() {
		return Attestation{}, fmt.Errorf("%w: leaf key is not P-256", ErrFormat)
	}
	ecdhKey, err := pub.ECDH()
	if err != nil {
		return Attestation{}, fmt.Errorf("%w: %w", ErrFormat, err)
	}
	point := ecdhKey.Bytes()
	if keyHash := sha256.Sum256(point); !bytes.Equal(keyHash[:], in.KeyID) {
		return Attestation{}, ErrKeyID
	}

	ad, err := parseAuthData(obj.AuthData, true)
	if err != nil {
		return Attestation{}, err
	}
	appID, err := matchAppID(ad.rpIDHash, in.AppIDs)
	if err != nil {
		return Attestation{}, err
	}
	if ad.counter != 0 {
		return Attestation{}, fmt.Errorf("%w: attestation counter is %d", ErrCounter, ad.counter)
	}
	env, err := environment(ad.aaguid, in.Environments)
	if err != nil {
		return Attestation{}, err
	}
	if !bytes.Equal(ad.credentialID, in.KeyID) {
		return Attestation{}, fmt.Errorf("%w: credential id", ErrKeyID)
	}
	return Attestation{PublicKey: point, AppID: appID, Environment: env}, nil
}

func (v *Verifier) verifyChain(x5c [][]byte) (*x509.Certificate, error) {
	leaf, err := x509.ParseCertificate(x5c[0])
	if err != nil {
		return nil, fmt.Errorf("%w: leaf: %w", ErrFormat, err)
	}
	inter := x509.NewCertPool()
	for _, der := range x5c[1:] {
		c, err := x509.ParseCertificate(der)
		if err != nil {
			return nil, fmt.Errorf("%w: intermediate: %w", ErrFormat, err)
		}
		inter.AddCert(c)
	}
	_, err = leaf.Verify(x509.VerifyOptions{
		Roots:         v.roots,
		Intermediates: inter,
		CurrentTime:   v.now(),
		KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageAny},
	})
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrChain, err)
	}
	return leaf, nil
}

func leafNonce(leaf *x509.Certificate) ([]byte, error) {
	for _, ext := range leaf.Extensions {
		if !ext.Id.Equal(nonceOID) {
			continue
		}
		var seq asn1.RawValue
		if _, err := asn1.Unmarshal(ext.Value, &seq); err != nil {
			return nil, fmt.Errorf("%w: nonce extension: %w", ErrFormat, err)
		}
		var tagged asn1.RawValue
		if _, err := asn1.Unmarshal(seq.Bytes, &tagged); err != nil || tagged.Tag != 1 {
			return nil, fmt.Errorf("%w: nonce extension tag", ErrFormat)
		}
		var nonce []byte
		if _, err := asn1.Unmarshal(tagged.Bytes, &nonce); err != nil {
			return nil, fmt.Errorf("%w: nonce octets: %w", ErrFormat, err)
		}
		return nonce, nil
	}
	return nil, fmt.Errorf("%w: leaf has no nonce extension", ErrFormat)
}

func matchAppID(rpIDHash []byte, appIDs []string) (string, error) {
	for _, id := range appIDs {
		if h := sha256.Sum256([]byte(id)); bytes.Equal(h[:], rpIDHash) {
			return id, nil
		}
	}
	return "", ErrAppID
}

func environment(aaguid []byte, allowed []Environment) (Environment, error) {
	var env Environment
	switch {
	case bytes.Equal(aaguid, aaguidPrd):
		env = Production
	case bytes.Equal(aaguid, aaguidDev):
		env = Development
	default:
		return "", fmt.Errorf("%w: unknown aaguid %q", ErrEnvironment, aaguid)
	}
	for _, a := range allowed {
		if a == env {
			return env, nil
		}
	}
	return "", fmt.Errorf("%w: %s", ErrEnvironment, env)
}

type authData struct {
	rpIDHash     []byte
	counter      uint32
	aaguid       []byte
	credentialID []byte
}

func parseAuthData(b []byte, withCredential bool) (authData, error) {
	const head = 32 + 1 + 4
	if len(b) < head {
		return authData{}, fmt.Errorf("%w: authenticator data too short", ErrFormat)
	}
	ad := authData{rpIDHash: b[:32], counter: binary.BigEndian.Uint32(b[33:37])}
	if !withCredential {
		return ad, nil
	}
	rest := b[head:]
	if b[32]&0x40 == 0 || len(rest) < 18 {
		return authData{}, fmt.Errorf("%w: no attested credential data", ErrFormat)
	}
	ad.aaguid = rest[:16]
	n := int(binary.BigEndian.Uint16(rest[16:18]))
	if len(rest) < 18+n {
		return authData{}, fmt.Errorf("%w: credential id truncated", ErrFormat)
	}
	ad.credentialID = rest[18 : 18+n]
	return ad, nil
}

// AssertionInput is everything needed to verify one request assertion.
type AssertionInput struct {
	Assertion  []byte
	ClientData []byte
	PublicKey  []byte
	AppID      string
	Counter    uint32
}

type assertionObject struct {
	Signature         []byte `cbor:"signature"`
	AuthenticatorData []byte `cbor:"authenticatorData"`
}

// VerifyAssertion checks a request signature and returns the new counter to store.
func VerifyAssertion(in AssertionInput) (uint32, error) {
	var obj assertionObject
	if err := cbor.Unmarshal(in.Assertion, &obj); err != nil {
		return 0, fmt.Errorf("%w: %w", ErrFormat, err)
	}
	pub, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), in.PublicKey)
	if err != nil {
		return 0, fmt.Errorf("%w: stored key: %w", ErrFormat, err)
	}
	clientDataHash := sha256.Sum256(in.ClientData)
	nonce := sha256.Sum256(append(bytes.Clone(obj.AuthenticatorData), clientDataHash[:]...))
	digest := sha256.Sum256(nonce[:])
	if !ecdsa.VerifyASN1(pub, digest[:], obj.Signature) {
		return 0, ErrSignature
	}
	ad, err := parseAuthData(obj.AuthenticatorData, false)
	if err != nil {
		return 0, err
	}
	if _, err := matchAppID(ad.rpIDHash, []string{in.AppID}); err != nil {
		return 0, err
	}
	if ad.counter <= in.Counter {
		return 0, fmt.Errorf("%w: %d after %d", ErrCounter, ad.counter, in.Counter)
	}
	return ad.counter, nil
}

// Reason maps a verification error to a short, stable label.
func Reason(err error) string {
	for _, r := range []struct {
		err   error
		label string
	}{
		{ErrFormat, "format"},
		{ErrChain, "chain"},
		{ErrNonce, "nonce"},
		{ErrKeyID, "key_id"},
		{ErrAppID, "app_id"},
		{ErrEnvironment, "environment"},
		{ErrCounter, "counter"},
		{ErrSignature, "signature"},
	} {
		if errors.Is(err, r.err) {
			return r.label
		}
	}
	return "other"
}
