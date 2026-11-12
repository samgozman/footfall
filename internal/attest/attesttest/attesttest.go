// Package attesttest mints App Attest attestations and assertions under a
// throwaway root CA, so verification and the HTTP flow can be tested offline.
package attesttest

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/binary"
	"math/big"
	"testing"
	"time"

	"github.com/fxamacker/cbor/v2"
)

// AAGUIDs for the two App Attest environments.
var (
	AAGUIDProduction  = append([]byte("appattest"), make([]byte, 7)...)
	AAGUIDDevelopment = []byte("appattestdevelop")
)

// CA is a fake App Attest certificate authority.
type CA struct {
	Roots    *x509.CertPool
	root     *x509.Certificate
	rootKey  *ecdsa.PrivateKey
	inter    *x509.Certificate
	interKey *ecdsa.PrivateKey
}

// Device is one fake App Attest key.
type Device struct {
	Key   *ecdsa.PrivateKey
	KeyID []byte
	AppID string
	count uint32
}

// NewCA creates a root and intermediate valid around now.
func NewCA(t testing.TB) *CA {
	t.Helper()
	ca := &CA{}
	ca.rootKey = newKey(t)
	ca.root = sign(t, &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Test Root"},
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}, nil, &ca.rootKey.PublicKey, ca.rootKey)
	ca.interKey = newKey(t)
	ca.inter = sign(t, &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "Test Intermediate"},
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}, ca.root, &ca.interKey.PublicKey, ca.rootKey)
	ca.Roots = x509.NewCertPool()
	ca.Roots.AddCert(ca.root)
	return ca
}

// NewDevice creates a key for appID ("TEAMID.bundle.id").
func NewDevice(t testing.TB, appID string) *Device {
	t.Helper()
	key := newKey(t)
	pub, err := key.PublicKey.ECDH()
	if err != nil {
		t.Fatal(err)
	}
	id := sha256.Sum256(pub.Bytes())
	return &Device{Key: key, KeyID: id[:], AppID: appID}
}

// Attest returns a CBOR attestation over clientDataHash.
func (ca *CA) Attest(t testing.TB, d *Device, clientDataHash, aaguid []byte) []byte {
	t.Helper()
	rp := sha256.Sum256([]byte(d.AppID))
	authData := append([]byte{}, rp[:]...)
	authData = append(authData, 0x41, 0, 0, 0, 0)
	authData = append(authData, aaguid...)
	authData = binary.BigEndian.AppendUint16(authData, uint16(len(d.KeyID)))
	authData = append(authData, d.KeyID...)

	nonce := sha256.Sum256(append(append([]byte{}, authData...), clientDataHash...))
	octets, err := asn1.Marshal(nonce[:])
	if err != nil {
		t.Fatal(err)
	}
	ext, err := asn1.Marshal(asn1.RawValue{
		Class: asn1.ClassUniversal, Tag: asn1.TagSequence, IsCompound: true,
		Bytes: mustMarshal(t, asn1.RawValue{Class: asn1.ClassContextSpecific, Tag: 1, IsCompound: true, Bytes: octets}),
	})
	if err != nil {
		t.Fatal(err)
	}
	leaf := sign(t, &x509.Certificate{
		SerialNumber: big.NewInt(3), Subject: pkix.Name{CommonName: "leaf"},
		ExtraExtensions: []pkix.Extension{{Id: asn1.ObjectIdentifier{1, 2, 840, 113635, 100, 8, 2}, Value: ext}},
	}, ca.inter, &d.Key.PublicKey, ca.interKey)

	obj := map[string]any{
		"fmt":      "apple-appattest",
		"attStmt":  map[string]any{"x5c": [][]byte{leaf.Raw, ca.inter.Raw}, "receipt": []byte{}},
		"authData": authData,
	}
	out, err := cbor.Marshal(obj)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// Assert signs clientData (normally the request body) with the next counter.
func (d *Device) Assert(t testing.TB, clientData []byte) []byte {
	t.Helper()
	d.count++
	return d.AssertWithCounter(t, clientData, d.count)
}

// AssertWithCounter signs clientData with an explicit counter.
func (d *Device) AssertWithCounter(t testing.TB, clientData []byte, counter uint32) []byte {
	t.Helper()
	rp := sha256.Sum256([]byte(d.AppID))
	authData := binary.BigEndian.AppendUint32(append(append([]byte{}, rp[:]...), 0), counter)
	cdh := sha256.Sum256(clientData)
	nonce := sha256.Sum256(append(append([]byte{}, authData...), cdh[:]...))
	digest := sha256.Sum256(nonce[:])
	sig, err := ecdsa.SignASN1(rand.Reader, d.Key, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	out, err := cbor.Marshal(map[string][]byte{"signature": sig, "authenticatorData": authData})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func newKey(t testing.TB) *ecdsa.PrivateKey {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func sign(t testing.TB, tmpl, parent *x509.Certificate, pub *ecdsa.PublicKey, key *ecdsa.PrivateKey) *x509.Certificate {
	t.Helper()
	tmpl.NotBefore = time.Now().Add(-time.Hour)
	tmpl.NotAfter = time.Now().Add(24 * time.Hour)
	if parent == nil {
		parent = tmpl
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, pub, key)
	if err != nil {
		t.Fatal(err)
	}
	c, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func mustMarshal(t testing.TB, v any) []byte {
	t.Helper()
	b, err := asn1.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
