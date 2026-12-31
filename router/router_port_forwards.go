package router

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/pelican/wings/internal/portforward"
	"github.com/pelican/wings/router/middleware"
)

const maxPortForwards = 200

// getPortForwards returns what became of the ports the last time that the router was
// asked, which happens every few minutes.
func getPortForwards(m *portforward.Manager) gin.HandlerFunc {
	return func(c *gin.Context) { c.JSON(http.StatusOK, m.Last()) }
}

// putPortForwards sets the ports that the router of this machine should forward to
// it, and answers with what became of each one. The ports are kept open until another
// list replaces this one, and an empty list closes them all.
func putPortForwards(m *portforward.Manager) gin.HandlerFunc {
	return func(c *gin.Context) {
		var data struct {
			// A pointer, so that a request without a list does not close every port.
			Ports *[]portforward.Port `json:"ports"`
		}
		if err := c.BindJSON(&data); err != nil {
			return
		}
		if data.Ports == nil || len(*data.Ports) > maxPortForwards {
			c.AbortWithStatusJSON(http.StatusUnprocessableEntity, gin.H{"error": "A list of at most 200 ports is required."})
			return
		}
		for _, port := range *data.Ports {
			if !port.Valid() {
				c.AbortWithStatusJSON(http.StatusUnprocessableEntity, gin.H{"error": "A port has to be between 1 and 65535, with tcp or udp as its protocol."})
				return
			}
		}

		status, err := m.Set(c.Request.Context(), *data.Ports)
		if errors.Is(err, portforward.ErrDisabled) {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "Opening ports on the router is disabled on this machine."})
			return
		}
		if err != nil {
			middleware.CaptureAndAbort(c, err)
			return
		}
		c.JSON(http.StatusOK, status)
	}
}
