package http

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/idempotency"
)

// Shared Idempotency-Key handling for every client-facing POST (plans/04).

const maxBodyBytes = 64 << 10

// Idempotent runs a handler once per (scope, key).
type Idempotent interface {
	Do(ctx context.Context, scope, key, hash string, h idempotency.Handler) (idempotency.Result, error)
}

// readIdempotentRequest checks the Idempotency-Key header and reads the body. It returns the
// key, the raw body and the request hash, or writes a 400 and returns ok=false.
func readIdempotentRequest(c *gin.Context) (key string, raw []byte, hash string, ok bool) {
	key = c.GetHeader("Idempotency-Key")
	if _, err := uuid.Parse(key); err != nil || len(key) > 64 {
		writeProblem(c, http.StatusBadRequest, "Idempotency-Key header is required and must be a UUID")
		return "", nil, "", false
	}
	raw, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, maxBodyBytes))
	if err != nil {
		writeProblem(c, http.StatusBadRequest, "request body is unreadable or too large")
		return "", nil, "", false
	}
	sum := sha256.Sum256(append([]byte(c.Request.Method+"\n"+c.Request.URL.Path+"\n"), raw...))
	return key, raw, hex.EncodeToString(sum[:]), true
}

// writeIdempotencyError maps the idempotency store's errors to responses. It returns false when
// err is not one of them, leaving the response to the caller.
func writeIdempotencyError(c *gin.Context, err error) bool {
	switch {
	case errors.Is(err, idempotency.ErrInProgress), errors.Is(err, idempotency.ErrLockLost):
		c.Header("Retry-After", "1")
		writeProblem(c, http.StatusConflict, "a request with this Idempotency-Key is still in progress; retry shortly")
	case errors.Is(err, idempotency.ErrMismatch):
		writeProblem(c, http.StatusUnprocessableEntity, "Idempotency-Key was already used with a different request")
	default:
		return false
	}
	return true
}

// writeSaved writes a saved (or just-saved) idempotent response.
func writeSaved(c *gin.Context, res idempotency.Result) {
	if res.Replayed {
		c.Header("Idempotent-Replayed", "true")
	}
	ct := "application/json"
	if res.Code >= 400 {
		ct = problemType
	}
	c.Data(res.Code, ct, res.Body)
}
