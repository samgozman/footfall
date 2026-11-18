package api

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/samgozman/footfall/internal/metrics"
	"github.com/samgozman/footfall/internal/reporting"
)

const (
	maxBodyBytes     = 256 << 10
	maxInflatedBytes = 512 << 10
	// A decoded body can take many times its size in memory (validator and binder
	// each build their own tree), so cap how many are processed at once.
	maxInflight = 32
	queueWait   = 5 * time.Second
)

type requestInfo struct {
	rawBody []byte
	header  http.Header
	// ipKey is the client address used only as an in-memory rate-limit key.
	ipKey string
}

type infoKey struct{}

func infoFrom(ctx context.Context) requestInfo {
	info, _ := ctx.Value(infoKey{}).(requestInfo)
	return info
}

func writeError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(Error{Error: msg})
}

// withRecover turns a handler panic into a 500 and reports it. Without it net/http
// logs the panic with the client's address.
func withRecover(logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			v := recover()
			if v == nil {
				return
			}
			if v == http.ErrAbortHandler { //nolint:errorlint // net/http compares the panic value the same way.
				panic(v)
			}
			logger.ErrorContext(r.Context(), "request panicked", slog.String("route", r.URL.Path), slog.Any("panic", v))
			reporting.CapturePanic(v, map[string]string{"route": r.URL.Path})
			writeError(w, http.StatusInternalServerError, "internal error")
		}()
		next.ServeHTTP(w, r)
	})
}

// withRequestInfo caps and inflates the body, keeps the bytes as sent for
// assertion checks and resolves the client IP. Nothing here is logged or stored.
func withRequestInfo(trusted []netip.Prefix, next http.Handler) http.Handler {
	slots := make(chan struct{}, maxInflight)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		info := requestInfo{header: r.Header, ipKey: rateKey(clientIP(r, trusted))}
		if r.Body != nil && r.Method == http.MethodPost {
			wait := time.NewTimer(queueWait)
			select {
			case slots <- struct{}{}:
				wait.Stop()
				defer func() { <-slots }()
			case <-wait.C:
				w.Header().Set("Retry-After", "5")
				writeError(w, http.StatusServiceUnavailable, "busy")
				return
			case <-r.Context().Done():
				wait.Stop()
				return
			}
			raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				writeError(w, http.StatusRequestEntityTooLarge, "request body too large")
				return
			}
			if err != nil {
				writeError(w, http.StatusBadRequest, "unreadable body")
				return
			}
			body, status, msg := inflate(raw, r.Header.Get("Content-Encoding"))
			if status != 0 {
				writeError(w, status, msg)
				return
			}
			info.rawBody = raw
			r.Header.Del("Content-Encoding")
			r.Body = io.NopCloser(bytes.NewReader(body))
			r.ContentLength = int64(len(body))
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), infoKey{}, info)))
	})
}

func inflate(raw []byte, encoding string) ([]byte, int, string) {
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "", "identity":
		return raw, 0, ""
	case "gzip":
	default:
		return nil, http.StatusUnsupportedMediaType, "unsupported content encoding"
	}
	zr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return nil, http.StatusBadRequest, "invalid gzip body"
	}
	body, err := io.ReadAll(io.LimitReader(zr, maxInflatedBytes+1))
	if err != nil {
		return nil, http.StatusBadRequest, "invalid gzip body"
	}
	if len(body) > maxInflatedBytes {
		return nil, http.StatusRequestEntityTooLarge, "request body too large"
	}
	return body, 0, ""
}

// clientIP trusts X-Forwarded-For only from a trusted peer, and then takes the
// right-most address that is not itself a trusted proxy.
func clientIP(r *http.Request, trusted []netip.Prefix) netip.Addr {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	peer, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}
	}
	peer = peer.Unmap()
	isTrusted := func(a netip.Addr) bool {
		return slices.ContainsFunc(trusted, func(p netip.Prefix) bool { return p.Contains(a) })
	}
	if !isTrusted(peer) {
		return peer
	}
	hops := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	for i := len(hops) - 1; i >= 0; i-- {
		a, err := netip.ParseAddr(strings.TrimSpace(hops[i]))
		if err != nil {
			break
		}
		if a = a.Unmap(); !isTrusted(a) {
			return a
		}
	}
	return peer
}

// rateKey groups IPv6 clients by /64, the smallest block one subscriber usually
// controls, so rotating addresses inside it does not reset the limits.
func rateKey(a netip.Addr) string {
	if a.Is6() {
		return netip.PrefixFrom(a, 64).Masked().String()
	}
	return a.String()
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

var knownRoutes = []string{"/healthz", "/v1/attest/challenge", "/v1/attest", "/v1/events", "/v1/consent", "/v1/withdraw"}

func withMetrics(m *metrics.Metrics, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		route := "other"
		if slices.Contains(knownRoutes, r.URL.Path) {
			route = r.URL.Path
		}
		m.HTTPDuration.WithLabelValues(route, strconv.Itoa(rec.status)).Observe(time.Since(start).Seconds())
	})
}
