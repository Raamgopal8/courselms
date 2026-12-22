package middleware

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
)

func CORSMiddleware(allowedOrigin string) gin.HandlerFunc {
	return func(c *gin.Context) {
		origin := strings.TrimRight(c.Request.Header.Get("Origin"), "/")
		if origin != "" {
			if allowedOrigin == "*" || allowedOrigin == "" || origin == "https://courselms-54z8.onrender.com" {
				c.Header("Access-Control-Allow-Origin", origin)
			} else {
				allowed := strings.Split(allowedOrigin, ",")
				for _, o := range allowed {
					if strings.TrimRight(strings.TrimSpace(o), "/") == origin {
						c.Header("Access-Control-Allow-Origin", origin)
						break
					}
				}
			}
		} else {
			c.Header("Access-Control-Allow-Origin", "*")
		}

		c.Header("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
		c.Header("Access-Control-Allow-Headers", "Origin, Content-Type, Content-Length, Accept-Encoding, X-CSRF-Token, Authorization, Accept, Cache-Control, X-Requested-With, CF-Connecting-IP, CF-Ray, CF-IPCountry")
		c.Header("Access-Control-Expose-Headers", "Content-Length, X-Queue-Depth, X-Queue-Workers, X-Load-Balancer")
		c.Header("Access-Control-Allow-Credentials", "true")

		if c.Request.Method == http.MethodOptions {
			c.AbortWithStatus(http.StatusNoContent)
			return
		}

		c.Next()
	}
}

func CloudflareSecurity() gin.HandlerFunc {
	return func(c *gin.Context) {
		clientIP := c.GetHeader("CF-Connecting-IP")
		if clientIP == "" {
			clientIP = c.GetHeader("X-Forwarded-For")
		}
		if clientIP == "" {
			clientIP = c.ClientIP()
		}
		c.Set("RealClientIP", clientIP)
		c.Set("CFRay", c.GetHeader("CF-Ray"))
		c.Set("CFCountry", c.GetHeader("CF-IPCountry"))

		c.Next()
	}
}
