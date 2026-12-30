package router

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/pelican/wings/config"
	"github.com/pelican/wings/internal/portforward"
)

func TestPutPortForwards(t *testing.T) {
	config.Set(&config.Configuration{
		AuthenticationToken: "test",
		System:              config.SystemConfiguration{RootDirectory: t.TempDir()},
		PortForwarding:      config.PortForwardingConfiguration{Disabled: true},
	})
	engine := gin.New()
	engine.PUT("/", putPortForwards(portforward.New()))

	for body, want := range map[string]int{
		`{}`: http.StatusUnprocessableEntity,
		`{"ports":[{"port":0,"protocol":"tcp"}]}`:     http.StatusUnprocessableEntity,
		`{"ports":[{"port":80,"protocol":"icmp"}]}`:   http.StatusUnprocessableEntity,
		`{"ports":[{"port":25565,"protocol":"tcp"}]}`: http.StatusForbidden,
	} {
		res := httptest.NewRecorder()
		engine.ServeHTTP(res, httptest.NewRequest(http.MethodPut, "/", strings.NewReader(body)))
		if res.Code != want {
			t.Errorf("%s: got %d, want %d", body, res.Code, want)
		}
	}
}
