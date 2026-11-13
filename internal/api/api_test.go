package api_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/samgozman/footfall/internal/anonymize"
	"github.com/samgozman/footfall/internal/api"
	"github.com/samgozman/footfall/internal/attest"
	"github.com/samgozman/footfall/internal/attest/attesttest"
	"github.com/samgozman/footfall/internal/metrics"
	"github.com/samgozman/footfall/internal/store"
	"github.com/samgozman/footfall/internal/store/storetest"
)

const (
	team   = "ABCDE12345"
	bundle = "com.example.app"
)

type env struct {
	t      *testing.T
	store  *store.Store
	ca     *attesttest.CA
	client *api.ClientWithResponses
	url    string
}

func newEnv(t *testing.T, limits api.Limits) *env {
	t.Helper()
	s := storetest.New(t)
	ca := attesttest.NewCA(t)
	h, err := api.NewHandler(api.Deps{
		Store: s, Verifier: attest.NewVerifierWithRoots(ca.Roots, time.Now), Metrics: metrics.New(),
		Logger: slog.New(slog.DiscardHandler), Now: time.Now, Limits: limits,
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c, err := api.NewClientWithResponses(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	return &env{t: t, store: s, ca: ca, client: c, url: srv.URL}
}

var roomy = api.Limits{AttestedInstall: 100, UnattestedInstall: 100, IP: 100, Consent: 100, Failures: 100, Enrolments: 100}

func (e *env) addApp(id string, mut func(*store.App)) {
	e.t.Helper()
	a := store.App{
		ID: id, Name: id, TeamID: team, BundleIDs: []string{bundle}, AttestEnvs: []string{"production"},
		AllowUnattested: true, Enabled: true,
	}
	if mut != nil {
		mut(&a)
	}
	if err := e.store.CreateApp(context.Background(), a); err != nil {
		e.t.Fatal(err)
	}
}

func headers(h map[string]string) api.RequestEditorFn {
	return func(_ context.Context, r *http.Request) error {
		for k, v := range h {
			r.Header.Set(k, v)
		}
		return nil
	}
}

func batchJSON(t *testing.T, appID, batchID string, events ...map[string]any) []byte {
	t.Helper()
	if len(events) == 0 {
		events = []map[string]any{event("e1", "app.open")}
	}
	b, err := json.Marshal(map[string]any{
		"app_id": appID, "batch_id": batchID, "user_id": "user-1",
		"context": map[string]any{"app_version": "1.8.0", "platform": "ios", "device_class": "phone"},
		"events":  events,
	})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func event(id, name string) map[string]any {
	return map[string]any{
		"id": id, "name": name, "ts": time.Now().UTC().Format(time.RFC3339Nano),
		"session_id": "s1", "seq": 1, "props": map[string]any{"source": "template"},
	}
}

func (e *env) post(path string, body []byte, h map[string]string) *http.Response {
	e.t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, e.url+path, bytes.NewReader(body))
	if err != nil {
		e.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range h {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func (e *env) count(q string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.store.Pool().QueryRow(context.Background(), q, args...).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

// attest runs the full challenge + attestation exchange for a new device.
func (e *env) attest(appID string) (*attesttest.Device, string) {
	e.t.Helper()
	ctx := context.Background()
	ch, err := e.client.PostAttestChallengeWithResponse(ctx, api.ChallengeRequest{AppId: appID})
	if err != nil || ch.JSON201 == nil {
		e.t.Fatalf("challenge: %v %s", err, ch.Body)
	}
	dev := attesttest.NewDevice(e.t, team+"."+bundle)
	cdh := sha256.Sum256(ch.JSON201.Challenge)
	resp, err := e.client.PostAttestWithResponse(ctx, api.AttestRequest{
		AppId: appID, KeyId: dev.KeyID, Challenge: ch.JSON201.Challenge, UserId: "user-1",
		Attestation: e.ca.Attest(e.t, dev, cdh[:], attesttest.AAGUIDProduction),
	})
	if err != nil || resp.JSON201 == nil {
		e.t.Fatalf("attest: %v %d %s", err, resp.StatusCode(), resp.Body)
	}

	again, err := e.client.PostAttestWithResponse(ctx, api.AttestRequest{
		AppId: appID, KeyId: dev.KeyID, Challenge: ch.JSON201.Challenge,
		Attestation: e.ca.Attest(e.t, dev, cdh[:], attesttest.AAGUIDProduction),
	})
	if err != nil || again.StatusCode() != http.StatusUnauthorized {
		e.t.Fatalf("challenge reuse: want 401, got %d", again.StatusCode())
	}
	return dev, resp.JSON201.InstallId
}

func signed(t *testing.T, dev *attesttest.Device, body []byte) map[string]string {
	t.Helper()
	return map[string]string{
		"Footfall-Key-Id":    base64.StdEncoding.EncodeToString(dev.KeyID),
		"Footfall-Assertion": base64.StdEncoding.EncodeToString(dev.Assert(t, body)),
	}
}

func decode[T any](t *testing.T, resp *http.Response) T {
	t.Helper()
	var v T
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestAttestedFlow(t *testing.T) {
	e := newEnv(t, roomy)
	e.addApp("recurred", nil)
	dev, installID := e.attest("recurred")

	body := batchJSON(t, "recurred", "b1", event("e1", "app.open"), event("e2", "BadName"))
	h := signed(t, dev, body)
	resp := e.post("/v1/events", body, h)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("events: %d", resp.StatusCode)
	}
	got := decode[api.BatchResponse](t, resp)
	if got.Accepted != 1 || len(got.Rejected) != 1 || got.Rejected[0].Reason != "invalid_name" || !got.Config.Enabled {
		t.Fatalf("batch response: %+v", got)
	}
	if n := e.count("select count(*) from events where install_id = $1 and attested and user_id = 'user-1'", installID); n != 1 {
		t.Fatalf("stored events = %d", n)
	}

	if r := e.post("/v1/events", body, h); r.StatusCode != http.StatusUnauthorized {
		t.Errorf("replayed assertion: %d", r.StatusCode)
	}
	if r := e.post("/v1/events", batchJSON(t, "recurred", "b2"), h); r.StatusCode != http.StatusUnauthorized {
		t.Errorf("assertion over another body: %d", r.StatusCode)
	}
	dup := decode[api.BatchResponse](t, e.post("/v1/events", body, signed(t, dev, body)))
	if !dup.DuplicateBatch || dup.Accepted != 0 {
		t.Errorf("retried batch: %+v", dup)
	}

	withdraw := []byte(`{"app_id":"recurred"}`)
	if r := e.post("/v1/withdraw", withdraw, signed(t, dev, withdraw)); r.StatusCode != http.StatusNoContent {
		t.Fatalf("withdraw: %d", r.StatusCode)
	}
	if r := e.post("/v1/withdraw", withdraw, signed(t, dev, withdraw)); r.StatusCode != http.StatusNoContent {
		t.Errorf("second withdraw: %d", r.StatusCode)
	}
	late := batchJSON(t, "recurred", "b3")
	if r := e.post("/v1/events", late, signed(t, dev, late)); r.StatusCode != http.StatusGone {
		t.Errorf("events after withdrawal: %d", r.StatusCode)
	}
	if n := e.count("select count(*) from pending_withdrawals where install_id = $1", installID); n != 1 {
		t.Errorf("pending withdrawals = %d", n)
	}

	stranger := attesttest.NewDevice(t, team+"."+bundle)
	if r := e.post("/v1/withdraw", withdraw, signed(t, stranger, withdraw)); r.StatusCode != http.StatusGone {
		t.Errorf("withdraw from unknown key: %d", r.StatusCode)
	}
	if r := e.post("/v1/events", late, signed(t, stranger, late)); r.StatusCode != http.StatusUnauthorized {
		t.Errorf("events from unknown key: %d", r.StatusCode)
	}
}

func TestAttestationRejected(t *testing.T) {
	e := newEnv(t, roomy)
	e.addApp("recurred", func(a *store.App) { a.BundleIDs = []string{"com.example.other"} })
	ctx := context.Background()
	ch, err := e.client.PostAttestChallengeWithResponse(ctx, api.ChallengeRequest{AppId: "recurred"})
	if err != nil || ch.JSON201 == nil {
		t.Fatal(err)
	}
	dev := attesttest.NewDevice(t, team+"."+bundle)
	cdh := sha256.Sum256(ch.JSON201.Challenge)
	resp, err := e.client.PostAttestWithResponse(ctx, api.AttestRequest{
		AppId: "recurred", KeyId: dev.KeyID, Challenge: ch.JSON201.Challenge,
		Attestation: e.ca.Attest(t, dev, cdh[:], attesttest.AAGUIDProduction),
	})
	if err != nil || resp.StatusCode() != http.StatusUnauthorized || !strings.Contains(string(resp.Body), "app_id") {
		t.Fatalf("wrong bundle: %v %d %s", err, resp.StatusCode(), resp.Body)
	}
	if n := e.count("select count(*) from installs"); n != 0 {
		t.Errorf("installs = %d", n)
	}
	missing, _ := e.client.PostAttestChallengeWithResponse(ctx, api.ChallengeRequest{AppId: "nope"})
	if missing.StatusCode() != http.StatusNotFound {
		t.Errorf("challenge for unknown app: %d", missing.StatusCode())
	}
}

func TestUnattestedFlow(t *testing.T) {
	e := newEnv(t, api.Limits{AttestedInstall: 100, UnattestedInstall: 2, IP: 100, Consent: 100, Failures: 100, Enrolments: 100})
	e.addApp("recurred", nil)
	e.addApp("strict", func(a *store.App) { a.AllowUnattested = false })
	h := map[string]string{"Footfall-Install": "6F9619FF-8B86-D011-B42D-00C04FC964FF"}

	body, _ := json.Marshal(map[string]any{
		"app_id": "recurred", "batch_id": "b1", "re_consent": true,
		"context": map[string]any{"app_version": "1.0", "platform": "macos"},
		"events":  []any{event("e1", "app.open")},
	})
	if r := e.post("/v1/events", body, h); r.StatusCode != http.StatusAccepted {
		t.Fatalf("first batch: %d", r.StatusCode)
	}
	if r := e.post("/v1/events", batchJSON(t, "recurred", "b2"), h); r.StatusCode != http.StatusAccepted {
		t.Fatalf("second batch: %d", r.StatusCode)
	}
	if n := e.count("select count(*) from installs where not attested and re_consent and first_app_version = '1.0' and last_app_version = '1.8.0'"); n != 1 {
		t.Fatalf("unattested installs = %d", n)
	}
	if n := e.count("select count(*) from events where not attested"); n != 2 {
		t.Fatalf("unattested events = %d", n)
	}
	r := e.post("/v1/events", batchJSON(t, "recurred", "b3"), h)
	if r.StatusCode != http.StatusTooManyRequests || r.Header.Get("Retry-After") == "" {
		t.Fatalf("third batch: %d retry-after %q", r.StatusCode, r.Header.Get("Retry-After"))
	}
	if r := e.post("/v1/events", batchJSON(t, "strict", "b1"), h); r.StatusCode != http.StatusUnauthorized {
		t.Errorf("unattested on an attest-only app: %d", r.StatusCode)
	}
	if r := e.post("/v1/events", batchJSON(t, "recurred", "b4"), nil); r.StatusCode != http.StatusUnauthorized {
		t.Errorf("no credentials: %d", r.StatusCode)
	}
	withdraw := []byte(`{"app_id":"recurred"}`)
	other := map[string]string{"Footfall-Install": "11111111-2222-3333-4444-555555555555"}
	if r := e.post("/v1/withdraw", withdraw, other); r.StatusCode != http.StatusGone {
		t.Errorf("withdraw of an unknown install: %d", r.StatusCode)
	}
	if r := e.post("/v1/withdraw", withdraw, h); r.StatusCode != http.StatusNoContent {
		t.Errorf("withdraw: %d", r.StatusCode)
	}
}

func TestKillSwitches(t *testing.T) {
	e := newEnv(t, roomy)
	e.addApp("old", func(a *store.App) { a.MinAppVersion = "2.0" })
	e.addApp("off", func(a *store.App) { a.Enabled = false })
	h := map[string]string{"Footfall-Install": "6F9619FF-8B86-D011-B42D-00C04FC964FF"}

	got := decode[api.BatchResponse](t, e.post("/v1/events", batchJSON(t, "old", "b1"), h))
	if got.Config.Enabled || got.Accepted != 0 {
		t.Errorf("below min version: %+v", got)
	}
	if n := e.count("select count(*) from events"); n != 0 {
		t.Errorf("events stored below min version: %d", n)
	}
	if r := e.post("/v1/events", batchJSON(t, "off", "b1"), h); r.StatusCode != http.StatusGone {
		t.Errorf("disabled app: %d", r.StatusCode)
	}
	if r := e.post("/v1/events", batchJSON(t, "missing", "b1"), h); r.StatusCode != http.StatusNotFound {
		t.Errorf("unknown app: %d", r.StatusCode)
	}
}

func TestStrictEvents(t *testing.T) {
	e := newEnv(t, roomy)
	e.addApp("recurred", func(a *store.App) { a.StrictEvents = true })
	if err := e.store.AllowEvents(context.Background(), "recurred", []string{"app.open"}); err != nil {
		t.Fatal(err)
	}
	h := map[string]string{"Footfall-Install": "6F9619FF-8B86-D011-B42D-00C04FC964FF"}
	got := decode[api.BatchResponse](t, e.post("/v1/events", batchJSON(t, "recurred", "b1",
		event("e1", "app.open"), event("e2", "app.close")), h))
	if got.Accepted != 1 || len(got.Rejected) != 1 || got.Rejected[0].Reason != "unknown_event" {
		t.Errorf("strict mode: %+v", got)
	}
}

func TestConsent(t *testing.T) {
	e := newEnv(t, api.Limits{AttestedInstall: 100, UnattestedInstall: 100, IP: 100, Consent: 3, Failures: 100, Enrolments: 100})
	e.addApp("recurred", nil)
	send := func(appID, decision string) int {
		body := fmt.Sprintf(`{"app_id":%q,"decision":%q,"app_version":"1.8.0","platform":"ios"}`, appID, decision)
		return e.post("/v1/consent", []byte(body), nil).StatusCode
	}
	for _, d := range []string{"accepted", "accepted", "declined", "accepted"} {
		if code := send("recurred", d); code != http.StatusNoContent {
			t.Fatalf("consent: %d", code)
		}
	}
	if n := e.count("select sum(count) from consent_daily where decision = 'accepted'"); n != 2 {
		t.Errorf("accepted = %d (the fourth call must be dropped by the rate limit)", n)
	}
	if n := e.count("select count(*) from consent_daily"); n != 2 {
		t.Errorf("aggregate rows = %d", n)
	}
	if code := e.post("/v1/consent", []byte(`{"app_id":"recurred","decision":"accepted","app_version":"1","platform":"ios","install":"x"}`), nil).StatusCode; code != http.StatusBadRequest {
		t.Errorf("extra field: %d", code)
	}
}

func TestConsentSource(t *testing.T) {
	e := newEnv(t, roomy)
	e.addApp("example", nil)
	for _, body := range []string{
		`{"app_id":"example","decision":"accepted","app_version":"1.8.0","platform":"ios","source":"onboarding"}`,
		`{"app_id":"example","decision":"declined","app_version":"1.8.0","platform":"ios","source":"onboarding"}`,
		`{"app_id":"example","decision":"accepted","app_version":"1.8.0","platform":"ios","source":"settings_toggle"}`,
		`{"app_id":"example","decision":"accepted","app_version":"1.8.0","platform":"ios"}`,
	} {
		if code := e.post("/v1/consent", []byte(body), nil).StatusCode; code != http.StatusNoContent {
			t.Fatalf("consent %s: %d", body, code)
		}
	}
	if n := e.count("select count(*) from v_consent_by_source where source = 'onboarding' and accepted = 1 and declined = 1 and opt_in_rate = 0.5"); n != 1 {
		t.Errorf("onboarding row missing or wrong")
	}
	if n := e.count("select sum(accepted)::int from v_consent_by_source where source in ('settings_toggle', 'unknown')"); n != 2 {
		t.Errorf("toggle and sourceless accepts = %d", n)
	}
	if n := e.count("select accepted::int from v_consent_rate"); n != 3 {
		t.Errorf("v_consent_rate still sums every source: %d", n)
	}
	bad := `{"app_id":"example","decision":"accepted","app_version":"1","platform":"ios","source":"Not An Id"}`
	if code := e.post("/v1/consent", []byte(bad), nil).StatusCode; code != http.StatusBadRequest {
		t.Errorf("free-text source: %d", code)
	}
}

func TestWithdrawalIsCountedOnce(t *testing.T) {
	e := newEnv(t, roomy)
	e.addApp("example", nil)
	h := map[string]string{"Footfall-Install": "6F9619FF-8B86-D011-B42D-00C04FC964FF"}
	if r := e.post("/v1/events", batchJSON(t, "example", "b1"), h); r.StatusCode != http.StatusAccepted {
		t.Fatalf("batch: %d", r.StatusCode)
	}
	body := []byte(`{"app_id":"example","source":"settings_toggle"}`)
	for range 2 {
		if r := e.post("/v1/withdraw", body, h); r.StatusCode != http.StatusNoContent {
			t.Fatalf("withdraw: %d", r.StatusCode)
		}
	}
	// The install's own platform and version fill in what the request left out.
	q := `select coalesce(sum(count), 0) from consent_daily where decision = 'withdrawn'
		and source = 'settings_toggle' and app_version = '1.8.0' and platform = 'ios'`
	if n := e.count(q); n != 1 {
		t.Errorf("withdrawals counted = %d, want 1", n)
	}
	if n := e.count("select withdrawn::int from v_consent_by_source"); n != 1 {
		t.Errorf("v_consent_by_source.withdrawn = %d", n)
	}
}

func TestConsentUnknownAppIsSilent(t *testing.T) {
	e := newEnv(t, roomy)
	r := e.post("/v1/consent", []byte(`{"app_id":"ghost","decision":"accepted","app_version":"1","platform":"ios"}`), nil)
	if r.StatusCode != http.StatusNoContent || e.count("select count(*) from consent_daily") != 0 {
		t.Errorf("unknown app: %d", r.StatusCode)
	}
}

func TestBodyHandling(t *testing.T) {
	e := newEnv(t, roomy)
	e.addApp("recurred", nil)
	dev, _ := e.attest("recurred")

	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, _ = zw.Write(batchJSON(t, "recurred", "gz"))
	_ = zw.Close()
	h := signed(t, dev, gz.Bytes())
	h["Content-Encoding"] = "gzip"
	if r := e.post("/v1/events", gz.Bytes(), h); r.StatusCode != http.StatusAccepted {
		b, _ := io.ReadAll(r.Body)
		t.Fatalf("gzip batch signed over compressed bytes: %d %s", r.StatusCode, b)
	}

	huge := bytes.Repeat([]byte("a"), 300<<10)
	if r := e.post("/v1/events", huge, nil); r.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized body: %d", r.StatusCode)
	}
	if r := e.post("/v1/events", []byte(`{"app_id":`), nil); r.StatusCode != http.StatusBadRequest {
		t.Errorf("broken json: %d", r.StatusCode)
	}
	tooMany := make([]map[string]any, 201)
	for i := range tooMany {
		tooMany[i] = event(fmt.Sprintf("e%d", i), "app.open")
	}
	if r := e.post("/v1/events", batchJSON(t, "recurred", "big", tooMany...), nil); r.StatusCode != http.StatusBadRequest {
		t.Errorf("201 events: %d", r.StatusCode)
	}
}

func TestHealthz(t *testing.T) {
	e := newEnv(t, roomy)
	resp, err := e.client.GetHealthzWithResponse(context.Background())
	if err != nil || resp.StatusCode() != http.StatusNoContent {
		t.Fatalf("healthz: %v %d", err, resp.StatusCode())
	}
}

func TestGeneratedClientWithHeaders(t *testing.T) {
	e := newEnv(t, roomy)
	e.addApp("recurred", nil)
	resp, err := e.client.PostEventsWithBodyWithResponse(context.Background(), nil, "application/json",
		bytes.NewReader(batchJSON(t, "recurred", "c1")),
		headers(map[string]string{"Footfall-Install": "6F9619FF-8B86-D011-B42D-00C04FC964FF"}))
	if err != nil || resp.JSON202 == nil || resp.JSON202.Accepted != 1 {
		t.Fatalf("client: %v %d %s", err, resp.StatusCode(), resp.Body)
	}
}

func TestFailureBudget(t *testing.T) {
	e := newEnv(t, api.Limits{AttestedInstall: 100, UnattestedInstall: 100, IP: 100, Consent: 100, Failures: 2, Enrolments: 100})
	e.addApp("recurred", nil)
	stranger := attesttest.NewDevice(t, team+"."+bundle)
	body := batchJSON(t, "recurred", "b1")
	if r := e.post("/v1/events", batchJSON(t, "ghost", "b1"), nil); r.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown app: %d", r.StatusCode)
	}
	if r := e.post("/v1/events", body, signed(t, stranger, body)); r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unknown key: %d", r.StatusCode)
	}
	h := map[string]string{"Footfall-Install": "6F9619FF-8B86-D011-B42D-00C04FC964FF"}
	r := e.post("/v1/events", body, h)
	if r.StatusCode != http.StatusTooManyRequests || r.Header.Get("Retry-After") == "" {
		t.Fatalf("after two failures even a valid request is refused: %d", r.StatusCode)
	}
}

func TestWithdrawnIdentityStaysGoneAfterAnonymization(t *testing.T) {
	e := newEnv(t, roomy)
	e.addApp("recurred", nil)
	ctx := context.Background()
	dev, attestedID := e.attest("recurred")
	h := map[string]string{"Footfall-Install": "6F9619FF-8B86-D011-B42D-00C04FC964FF"}
	if r := e.post("/v1/events", batchJSON(t, "recurred", "b1"), h); r.StatusCode != http.StatusAccepted {
		t.Fatalf("unattested batch: %d", r.StatusCode)
	}
	withdraw := []byte(`{"app_id":"recurred"}`)
	if r := e.post("/v1/withdraw", withdraw, h); r.StatusCode != http.StatusNoContent {
		t.Fatalf("withdraw unattested: %d", r.StatusCode)
	}
	if r := e.post("/v1/withdraw", withdraw, signed(t, dev, withdraw)); r.StatusCode != http.StatusNoContent {
		t.Fatalf("withdraw attested: %d", r.StatusCode)
	}

	var unattestedID string
	if err := e.store.Pool().QueryRow(ctx, "select id from installs where not attested").Scan(&unattestedID); err != nil {
		t.Fatal(err)
	}
	a := anonymize.Anonymizer{Pool: e.store.Pool()}
	for _, id := range []string{attestedID, unattestedID} {
		if err := a.Install(ctx, id); err != nil {
			t.Fatal(err)
		}
	}

	if r := e.post("/v1/events", batchJSON(t, "recurred", "b2"), h); r.StatusCode != http.StatusGone {
		t.Errorf("unattested events after anonymization: %d", r.StatusCode)
	}
	braced := map[string]string{"Footfall-Install": "{6f9619ff-8b86-d011-b42d-00c04fc964ff}"}
	if r := e.post("/v1/events", batchJSON(t, "recurred", "b3"), braced); r.StatusCode != http.StatusGone && r.StatusCode != http.StatusBadRequest {
		t.Errorf("another spelling of the same UUID must not enrol again: %d", r.StatusCode)
	}
	late := batchJSON(t, "recurred", "b4")
	if r := e.post("/v1/events", late, signed(t, dev, late)); r.StatusCode != http.StatusGone {
		t.Errorf("attested events after anonymization: %d", r.StatusCode)
	}
	if r := e.post("/v1/withdraw", withdraw, h); r.StatusCode != http.StatusGone {
		t.Errorf("withdraw after anonymization: %d", r.StatusCode)
	}
	if n := e.count("select count(*) from installs"); n != 0 {
		t.Errorf("installs re-created: %d", n)
	}
}

func TestBatchIDsAreScopedToTheInstall(t *testing.T) {
	e := newEnv(t, roomy)
	e.addApp("recurred", nil)
	for _, id := range []string{"6F9619FF-8B86-D011-B42D-00C04FC964FF", "11111111-2222-3333-4444-555555555555"} {
		got := decode[api.BatchResponse](t, e.post("/v1/events", batchJSON(t, "recurred", "same"),
			map[string]string{"Footfall-Install": id}))
		if got.DuplicateBatch || got.Accepted != 1 {
			t.Errorf("install %s: %+v", id, got)
		}
	}
}

func TestValidationErrorsDoNotEchoInput(t *testing.T) {
	e := newEnv(t, roomy)
	r := e.post("/v1/consent", []byte(`{"app_id":"recurred","decision":"maybe-secret-value","app_version":"1","platform":"ios"}`), nil)
	b, _ := io.ReadAll(r.Body)
	if r.StatusCode != http.StatusBadRequest || strings.Contains(string(b), "maybe-secret-value") {
		t.Errorf("validation error: %d %s", r.StatusCode, b)
	}
}

func TestEnrolmentCap(t *testing.T) {
	e := newEnv(t, api.Limits{AttestedInstall: 100, UnattestedInstall: 100, IP: 100, Consent: 100, Failures: 100, Enrolments: 2})
	e.addApp("recurred", nil)
	codes := []int{}
	for _, id := range []string{"11111111-2222-3333-4444-000000000001", "11111111-2222-3333-4444-000000000002", "11111111-2222-3333-4444-000000000003"} {
		codes = append(codes, e.post("/v1/events", batchJSON(t, "recurred", "b"), map[string]string{"Footfall-Install": id}).StatusCode)
	}
	if codes[0] != http.StatusAccepted || codes[1] != http.StatusAccepted || codes[2] != http.StatusTooManyRequests {
		t.Errorf("enrolment cap: %v", codes)
	}
	if r := e.post("/v1/events", batchJSON(t, "recurred", "b2"), map[string]string{"Footfall-Install": "11111111-2222-3333-4444-000000000001"}); r.StatusCode != http.StatusAccepted {
		t.Errorf("an enrolled install must not be affected: %d", r.StatusCode)
	}
}
