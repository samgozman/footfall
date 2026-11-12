package attest_test

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/samgozman/footfall/internal/attest"
	"github.com/samgozman/footfall/internal/attest/attesttest"
)

const appID = "ABCDE12345.com.example.app"

func TestDeviceGoldenAttestation(t *testing.T) {
	raw, err := os.ReadFile("testdata/device_attestation.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		AppID        string `json:"app_id"`
		ClientData   string `json:"client_data"`
		KeyID        string `json:"key_id"`
		PublicKeyHex string `json:"public_key_hex"`
		Attestation  string `json:"attestation"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	keyID, _ := base64.StdEncoding.DecodeString(f.KeyID)
	obj, _ := base64.StdEncoding.DecodeString(f.Attestation)
	cdh := sha256.Sum256([]byte(f.ClientData))

	// The leaf certificate was valid for three days in April 2021.
	v := attest.NewVerifier()
	attest.SetClock(v, func() time.Time { return time.Date(2021, 4, 15, 12, 0, 0, 0, time.UTC) })
	in := attest.AttestationInput{
		Attestation: obj, KeyID: keyID, ClientDataHash: cdh[:],
		AppIDs: []string{"OTHER.app", f.AppID}, Environments: []attest.Environment{attest.Development},
	}
	got, err := v.VerifyAttestation(in)
	if err != nil {
		t.Fatalf("golden attestation rejected: %v", err)
	}
	if hex.EncodeToString(got.PublicKey) != f.PublicKeyHex || got.AppID != f.AppID || got.Environment != attest.Development {
		t.Fatalf("unexpected result: %x %s %s", got.PublicKey, got.AppID, got.Environment)
	}

	in.Environments = []attest.Environment{attest.Production}
	if _, err := v.VerifyAttestation(in); !errors.Is(err, attest.ErrEnvironment) {
		t.Errorf("production-only app accepted a development key: %v", err)
	}
	attest.SetClock(v, time.Now)
	in.Environments = []attest.Environment{attest.Development}
	if _, err := v.VerifyAttestation(in); !errors.Is(err, attest.ErrChain) {
		t.Errorf("expired chain accepted: %v", err)
	}
}

func TestVerifyAttestation(t *testing.T) {
	ca := attesttest.NewCA(t)
	other := attesttest.NewCA(t)
	dev := attesttest.NewDevice(t, appID)
	cdh := sha256.Sum256([]byte("challenge"))
	good := ca.Attest(t, dev, cdh[:], attesttest.AAGUIDProduction)
	v := attest.NewVerifierWithRoots(ca.Roots, time.Now)
	base := attest.AttestationInput{
		Attestation: good, KeyID: dev.KeyID, ClientDataHash: cdh[:],
		AppIDs: []string{appID}, Environments: []attest.Environment{attest.Production},
	}

	got, err := v.VerifyAttestation(base)
	if err != nil {
		t.Fatalf("valid attestation rejected: %v", err)
	}
	if len(got.PublicKey) != 65 || got.Environment != attest.Production || got.AppID != appID {
		t.Fatalf("unexpected result %+v", got)
	}

	otherKey := attesttest.NewDevice(t, appID)
	wrongHash := sha256.Sum256([]byte("other"))
	cases := map[string]struct {
		mutate func(*attest.AttestationInput)
		want   error
	}{
		"garbage": {func(in *attest.AttestationInput) { in.Attestation = []byte{1, 2, 3} }, attest.ErrFormat},
		"foreign root": {func(in *attest.AttestationInput) {
			in.Attestation = other.Attest(t, dev, cdh[:], attesttest.AAGUIDProduction)
		}, attest.ErrChain},
		"wrong challenge":  {func(in *attest.AttestationInput) { in.ClientDataHash = wrongHash[:] }, attest.ErrNonce},
		"wrong key id":     {func(in *attest.AttestationInput) { in.KeyID = otherKey.KeyID }, attest.ErrKeyID},
		"unregistered app": {func(in *attest.AttestationInput) { in.AppIDs = []string{"ABCDE12345.com.example.other"} }, attest.ErrAppID},
		"development key": {func(in *attest.AttestationInput) {
			in.Attestation = ca.Attest(t, dev, cdh[:], attesttest.AAGUIDDevelopment)
		}, attest.ErrEnvironment},
		"unknown aaguid": {func(in *attest.AttestationInput) {
			in.Attestation = ca.Attest(t, dev, cdh[:], []byte("0123456789abcdef"))
		}, attest.ErrEnvironment},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			in := base
			tc.mutate(&in)
			_, err := v.VerifyAttestation(in)
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
		})
	}
}

func TestVerifyAssertion(t *testing.T) {
	ca := attesttest.NewCA(t)
	dev := attesttest.NewDevice(t, appID)
	cdh := sha256.Sum256([]byte("c"))
	att, err := attest.NewVerifierWithRoots(ca.Roots, time.Now).VerifyAttestation(attest.AttestationInput{
		Attestation: ca.Attest(t, dev, cdh[:], attesttest.AAGUIDProduction), KeyID: dev.KeyID,
		ClientDataHash: cdh[:], AppIDs: []string{appID}, Environments: []attest.Environment{attest.Production},
	})
	if err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"app_id":"x"}`)
	in := attest.AssertionInput{Assertion: dev.Assert(t, body), ClientData: body, PublicKey: att.PublicKey, AppID: appID}

	counter, err := attest.VerifyAssertion(in)
	if err != nil || counter != 1 {
		t.Fatalf("valid assertion: counter=%d err=%v", counter, err)
	}

	replay := in
	replay.Counter = 1
	if _, err := attest.VerifyAssertion(replay); !errors.Is(err, attest.ErrCounter) {
		t.Errorf("replay accepted: %v", err)
	}
	tampered := in
	tampered.ClientData = []byte(`{"app_id":"y"}`)
	if _, err := attest.VerifyAssertion(tampered); !errors.Is(err, attest.ErrSignature) {
		t.Errorf("tampered body accepted: %v", err)
	}
	wrongApp := in
	wrongApp.AppID = "ABCDE12345.com.example.other"
	if _, err := attest.VerifyAssertion(wrongApp); !errors.Is(err, attest.ErrAppID) {
		t.Errorf("wrong app accepted: %v", err)
	}
	stranger := attesttest.NewDevice(t, appID)
	foreign := in
	foreign.Assertion = stranger.Assert(t, body)
	if _, err := attest.VerifyAssertion(foreign); !errors.Is(err, attest.ErrSignature) {
		t.Errorf("another key's signature accepted: %v", err)
	}
	if got := attest.Reason(errors.Join(errors.New("x"), attest.ErrCounter)); got != "counter" {
		t.Errorf("Reason = %q", got)
	}
}
