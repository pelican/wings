package router

import (
	"errors"
	"net/http"
	"net/netip"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/pelican/wings/internal/portcheck"
	"github.com/pelican/wings/router/middleware"
)

const (
	maxPortCheckPorts       = 50
	defaultPortCheckSeconds = 15
	maxPortCheckSeconds     = 60
)

type portCheckRequest struct {
	Ports []portcheck.Port `json:"ports"`
	// Seconds is how long to answer, unless the check is ended before.
	Seconds int `json:"seconds"`
}

// validate returns what is wrong with the request, or an empty string.
func (r *portCheckRequest) validate() string {
	if len(r.Ports) == 0 || len(r.Ports) > maxPortCheckPorts {
		return "Between 1 and 50 ports can be checked at once."
	}
	if r.Seconds == 0 {
		r.Seconds = defaultPortCheckSeconds
	}
	if r.Seconds < 1 || r.Seconds > maxPortCheckSeconds {
		return "A check can take between 1 and 60 seconds."
	}
	for _, port := range r.Ports {
		if _, err := portcheck.ParsePort(port.String()); err != nil {
			return "A port has to be between 1 and 65535, with tcp or udp as its protocol."
		}
		if _, err := netip.ParseAddr(port.IP); port.IP != "" && err != nil {
			return "The IP address of a port is not valid."
		}
	}
	return ""
}

// postPortCheck answers on ports for a short time, so that the Panel can connect
// to them from outside and see whether they lead to this machine.
func postPortCheck(c *gin.Context) {
	var data portCheckRequest
	if err := c.BindJSON(&data); err != nil {
		return
	}
	if message := data.validate(); message != "" {
		c.AbortWithStatusJSON(http.StatusUnprocessableEntity, gin.H{"error": message})
		return
	}

	check, err := portcheck.Start(c.Request.Context(), data.Ports, time.Duration(data.Seconds)*time.Second)
	if errors.Is(err, portcheck.ErrNotSupported) {
		c.AbortWithStatusJSON(http.StatusNotImplemented, gin.H{"error": "Ports cannot be checked on this machine."})
		return
	}
	if errors.Is(err, portcheck.ErrInterrupted) {
		c.AbortWithStatusJSON(http.StatusConflict, gin.H{"error": "A server is starting on one of the ports."})
		return
	}
	if err != nil {
		middleware.CaptureAndAbort(c, err)
		return
	}
	c.JSON(http.StatusOK, check)
}

// deletePortCheck ends a check. A check that is not found ended early, because its
// time was over or a server started on one of its ports, so ports that did not
// answer say nothing.
func deletePortCheck(c *gin.Context) {
	if !portcheck.Stop(c.Param("check")) {
		c.AbortWithStatusJSON(http.StatusNotFound, gin.H{"error": "The requested check has already ended."})
		return
	}
	c.Status(http.StatusNoContent)
}
