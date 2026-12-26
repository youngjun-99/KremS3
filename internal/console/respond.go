package console

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/youngjun-99/krems3/internal/store"
)

// apiError is a JSON error answer: {"error": msg, "code": code}.
type apiError struct {
	status     int
	code       string
	msg        string
	retryAfter time.Duration
}

func (e *apiError) Error() string { return e.code + ": " + e.msg }

func errorf(status int, code, msg string) *apiError {
	return &apiError{status: status, code: code, msg: msg}
}

func invalid(msg string) *apiError  { return errorf(http.StatusBadRequest, "invalid", msg) }
func conflict(msg string) *apiError { return errorf(http.StatusConflict, "conflict", msg) }
func notFound(msg string) *apiError { return errorf(http.StatusNotFound, "not_found", msg) }

var (
	errUnauthorized   = errorf(http.StatusUnauthorized, "unauthorized", "not logged in")
	errForbidden      = errorf(http.StatusForbidden, "forbidden", "this needs the admin role")
	errCSRF           = errorf(http.StatusForbidden, "forbidden", "missing X-Krems3-Console header")
	errChangePassword = errorf(http.StatusForbidden, "password_change_required", "change your password first")
	errNotFound       = notFound("not found")
	errInternal       = errorf(http.StatusInternalServerError, "internal", "internal error")
)

// errMessage is the human part of err.
func errMessage(err error) string {
	var ae *apiError
	if errors.As(err, &ae) {
		return ae.msg
	}
	return err.Error()
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// fail answers with err as JSON, logging anything that is not an expected
// client-facing error.
func (c *Console) fail(w http.ResponseWriter, r *http.Request, err error) {
	var ae *apiError
	switch {
	case errors.As(err, &ae):
	case errors.Is(err, store.ErrNotFound):
		ae = errNotFound
	default:
		c.log.Error("console request failed", "method", r.Method, "path", r.URL.Path, "err", err)
		ae = errInternal
	}
	if ae.retryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int((ae.retryAfter+time.Second-1)/time.Second)))
	}
	writeJSON(w, ae.status, map[string]string{"error": ae.msg, "code": ae.code})
}

// readJSON decodes a request body of at most limit bytes into v.
func readJSON(w http.ResponseWriter, r *http.Request, limit int64, v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return invalid("invalid JSON body: " + err.Error())
	}
	return nil
}

// CookieName is the session cookie.
const CookieName = "krems3_session"

func (c *Console) setSessionCookie(w http.ResponseWriter, r *http.Request, token string) {
	http.SetCookie(w, &http.Cookie{
		Name: CookieName, Value: token, Path: "/",
		MaxAge:   int(c.sessions.max / time.Second),
		HttpOnly: true, Secure: requestIsTLS(r), SameSite: http.SameSiteLaxMode,
	})
}

func clearSessionCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name: CookieName, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, Secure: requestIsTLS(r), SameSite: http.SameSiteLaxMode,
	})
}

// requestIsTLS also trusts X-Forwarded-Proto, for a console behind a TLS
// terminating proxy.
func requestIsTLS(r *http.Request) bool {
	return r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

// clientIP is shown in the session list only; nothing trusts it.
func clientIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		first, _, _ := strings.Cut(xff, ",")
		return strings.TrimSpace(first)
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}
