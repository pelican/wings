package router

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestPostPortCheckRejectsInvalidRequests(t *testing.T) {
	for name, body := range map[string]string{
		"no ports":       `{"ports":[]}`,
		"too many ports": `{"ports":[` + strings.Repeat(`{"port":80,"protocol":"tcp"},`, 50) + `{"port":80,"protocol":"tcp"}]}`,
		"port":           `{"ports":[{"port":70000,"protocol":"tcp"}]}`,
		"protocol":       `{"ports":[{"port":80,"protocol":"icmp"}]}`,
		"ip":             `{"ports":[{"ip":"example.com","port":80,"protocol":"tcp"}]}`,
		"too long":       `{"ports":[{"port":80,"protocol":"tcp"}],"seconds":61}`,
	} {
		t.Run(name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, "/api/system/port-check", strings.NewReader(body))
			postPortCheck(c)
			require.Equal(t, http.StatusUnprocessableEntity, recorder.Code)
		})
	}
}

func TestDeletePortCheckThatEnded(t *testing.T) {
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Params = gin.Params{{Key: "check", Value: "missing"}}
	c.Request = httptest.NewRequest(http.MethodDelete, "/api/system/port-check/missing", nil)
	deletePortCheck(c)
	require.Equal(t, http.StatusNotFound, recorder.Code)
}
