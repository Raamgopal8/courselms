package handlers

import (
	"net/http"

	"courselms/backend/internal/database"

	"github.com/gin-gonic/gin"
)

type ResourceHandler struct {
	storage *database.Storage
}

func NewResourceHandler(storage *database.Storage) *ResourceHandler {
	return &ResourceHandler{storage: storage}
}

// GetAllocatedResources returns all resource IDs assigned to the authenticated UID
func (h *ResourceHandler) GetAllocatedResources(c *gin.Context) {
	uidVal, exists := c.Get("uid")
	if !exists || uidVal == nil {
		c.JSON(http.StatusUnauthorized, gin.H{
			"success": false,
			"message": "Authentication token missing valid UID",
		})
		return
	}
	uid := uidVal.(string)

	allocationsVal, _ := c.Get("allocations")
	var allocations []string
	if list, ok := allocationsVal.([]string); ok {
		allocations = list
	} else if listInterface, ok := allocationsVal.([]interface{}); ok {
		for _, item := range listInterface {
			if str, ok := item.(string); ok {
				allocations = append(allocations, str)
			}
		}
	}

	// If token didn't contain allocations, query Supabase shared pooler
	if len(allocations) == 0 && h.storage.Supabase != nil {
		dbAllocations, err := h.storage.Supabase.GetUserAllocations(c.Request.Context(), uid)
		if err == nil {
			allocations = dbAllocations
		}
	}

	c.JSON(http.StatusOK, gin.H{
		"success":     true,
		"uid":         uid,
		"allocations": allocations,
		"count":       len(allocations),
	})
}

// CheckResourceAccess verifies if the authenticated UID can access a specific resource ID
func (h *ResourceHandler) CheckResourceAccess(c *gin.Context) {
	uidVal, exists := c.Get("uid")
	if !exists || uidVal == nil {
		c.JSON(http.StatusUnauthorized, gin.H{
			"success": false,
			"message": "Authentication token missing valid UID",
		})
		return
	}
	uid := uidVal.(string)
	resourceID := c.Param("resourceId")

	// 1. Check token claims first (O(1) memory lookup)
	allocationsVal, _ := c.Get("allocations")
	hasAccess := false

	if list, ok := allocationsVal.([]string); ok {
		for _, r := range list {
			if r == resourceID {
				hasAccess = true
				break
			}
		}
	} else if listInterface, ok := allocationsVal.([]interface{}); ok {
		for _, item := range listInterface {
			if str, ok := item.(string); ok && str == resourceID {
				hasAccess = true
				break
			}
		}
	}

	// 2. Fall back to Supabase Shared Pooler query if not in claims
	if !hasAccess && h.storage.Supabase != nil {
		allowed, err := h.storage.Supabase.CheckResourceAccess(c.Request.Context(), uid, resourceID)
		if err == nil && allowed {
			hasAccess = true
		}
	}

	if !hasAccess {
		c.JSON(http.StatusForbidden, gin.H{
			"success":    false,
			"uid":        uid,
			"resourceId": resourceID,
			"hasAccess":  false,
			"message":    "Access denied: this resource is not allocated to your UID",
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"success":    true,
		"uid":        uid,
		"resourceId": resourceID,
		"hasAccess":  true,
		"message":    "Access granted for allocated resource",
	})
}
