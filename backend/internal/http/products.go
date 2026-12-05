package http

import (
	"context"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/products"
)

// Products is the catalog the handlers need.
type Products interface {
	List(ctx context.Context, limit, offset int) ([]products.Product, error)
}

func registerProductRoutes(r *gin.Engine, d Deps, log *slog.Logger) {
	r.GET("/products", func(c *gin.Context) {
		limit, ok := intParam(c, "limit", 50, 1, 100)
		if !ok {
			return
		}
		offset, ok := intParam(c, "offset", 0, 0, 1<<30)
		if !ok {
			return
		}
		ps, err := d.Products.List(c.Request.Context(), limit, offset)
		if err != nil {
			serverError(c, log, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"products": ps})
	})
}

func intParam(c *gin.Context, name string, def, lo, hi int) (int, bool) {
	s := c.Query(name)
	if s == "" {
		return def, true
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < lo || n > hi {
		writeProblem(c, http.StatusBadRequest, name+" must be an integer between "+strconv.Itoa(lo)+" and "+strconv.Itoa(hi))
		return 0, false
	}
	return n, true
}
