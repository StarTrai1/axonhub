package server

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/server/api"
)

func TestGeminiInteractionsRPCUsesSameMiddleware(t *testing.T) {
	router := gin.New()
	for _, base := range []string{"/v1beta", "/gemini/:gemini-api-version"} {
		group := router.Group(base, func(c *gin.Context) {
			require.Contains(t, c.HandlerName(), "GeminiHandlers).Interactions")
			c.AbortWithStatus(http.StatusUnauthorized)
		})
		registerGeminiRoutes(group, &api.GeminiHandlers{})
	}
	for _, base := range []string{"/v1beta", "/gemini/v1beta"} {
		for _, suffix := range []string{"", ":createPerUserQuota", ":other", "Extra"} {
			path := base + "/interactions" + suffix
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, path, nil))
			if suffix == "" || suffix == ":createPerUserQuota" {
				require.Equal(t, http.StatusUnauthorized, recorder.Code, path)
			} else {
				require.Equal(t, http.StatusNotFound, recorder.Code, path)
			}
		}
	}
}
