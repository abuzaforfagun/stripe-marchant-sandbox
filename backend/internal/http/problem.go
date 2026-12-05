package http

import (
	"encoding/json"
	"log/slog"
	"net/http"

	"github.com/gin-gonic/gin"
)

const problemType = "application/problem+json"

type problem struct {
	Type   string `json:"type"`
	Title  string `json:"title"`
	Status int    `json:"status"`
	Detail string `json:"detail,omitempty"`
}

func problemBody(status int, detail string) []byte {
	b, _ := json.Marshal(problem{Type: "about:blank", Title: http.StatusText(status), Status: status, Detail: detail})
	return b
}

// writeProblem is the one way every handler returns an RFC 7807 error.
func writeProblem(c *gin.Context, status int, detail string) {
	c.Data(status, problemType, problemBody(status, detail))
	c.Abort()
}

// serverError logs an unexpected error with the request id and returns a bare 500.
func serverError(c *gin.Context, log *slog.Logger, err error) {
	log.Error("request failed", "request_id", c.GetString("request_id"), "error", err)
	writeProblem(c, http.StatusInternalServerError, "")
}
