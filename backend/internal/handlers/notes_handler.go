package handlers

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"time"

	"courselms/backend/internal/database"

	"github.com/gin-gonic/gin"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

type NotesHandler struct {
	storage *database.Storage
}

func NewNotesHandler(storage *database.Storage) *NotesHandler {
	return &NotesHandler{storage: storage}
}

type PersonalNote struct {
	ID        primitive.ObjectID `json:"id" bson:"_id,omitempty"`
	UID       string             `json:"uid" bson:"uid"`
	Title     string             `json:"title" bson:"title"`
	URL       string             `json:"url,omitempty" bson:"url,omitempty"`
	Type      string             `json:"type" bson:"type"`
	Note      string             `json:"note,omitempty" bson:"note,omitempty"`
	CreatedAt time.Time          `json:"created_at" bson:"created_at"`
	UpdatedAt time.Time          `json:"updated_at" bson:"updated_at"`
}

func (h *NotesHandler) notesDB() *mongo.Database {
	if h.storage != nil && h.storage.NotesDB != nil {
		return h.storage.NotesDB
	}
	if h.storage != nil {
		return h.storage.Mongo
	}
	return nil
}

func normalizeNoteType(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "google_docs", "googledocs", "docs":
		return "google_docs"
	case "notebooklm", "notebook_lm":
		return "notebooklm"
	default:
		return "custom_link"
	}
}

func isValidHTTPURL(raw string) bool {
	if raw == "" {
		return true
	}
	parsed, err := url.ParseRequestURI(raw)
	if err != nil {
		return false
	}
	return parsed.Scheme == "http" || parsed.Scheme == "https"
}

// GetNotes returns personal notes and links for the given uid.
// GET /api/v1/notes?uid=...&type=all
func (h *NotesHandler) GetNotes(c *gin.Context) {
	db := h.notesDB()
	if db == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"success": false,
			"error":   "Notes database is unavailable",
		})
		return
	}

	uid := strings.TrimSpace(c.Query("uid"))
	if uid == "" {
		if ctxUID, exists := c.Get("uid"); exists && ctxUID != nil {
			if s, ok := ctxUID.(string); ok {
				uid = s
			}
		}
	}
	if uid == "" {
		uid = "default-recorded-user"
	}

	noteType := strings.ToLower(strings.TrimSpace(c.Query("type")))
	filter := bson.M{"uid": uid}
	if noteType != "" && noteType != "all" {
		filter["type"] = normalizeNoteType(noteType)
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()

	findOpts := options.Find().SetSort(bson.D{{Key: "updated_at", Value: -1}})
	cursor, err := db.Collection("personal_notes").Find(ctx, filter, findOpts)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"success": false,
			"error":   "Failed to fetch personal notes",
		})
		return
	}
	defer cursor.Close(ctx)

	notes := make([]PersonalNote, 0)
	if err := cursor.All(ctx, &notes); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"success": false,
			"error":   "Failed to decode personal notes",
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"notes":   notes,
		"total":   len(notes),
	})
}

type saveNoteReq struct {
	ID    string `json:"id"`
	UID   string `json:"uid"`
	Title string `json:"title" binding:"required"`
	URL   string `json:"url"`
	Type  string `json:"type"`
	Note  string `json:"note"`
}

// SaveNote creates or updates a personal note or external study link.
// POST /api/v1/notes
func (h *NotesHandler) SaveNote(c *gin.Context) {
	db := h.notesDB()
	if db == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"success": false,
			"error":   "Notes database is unavailable",
		})
		return
	}

	var req saveNoteReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"success": false,
			"error":   "Title is required",
		})
		return
	}

	uid := strings.TrimSpace(req.UID)
	if uid == "" {
		if ctxUID, exists := c.Get("uid"); exists && ctxUID != nil {
			if s, ok := ctxUID.(string); ok {
				uid = s
			}
		}
	}
	if uid == "" {
		uid = "default-recorded-user"
	}

	cleanTitle := strings.TrimSpace(req.Title)
	cleanURL := strings.TrimSpace(req.URL)
	cleanNote := strings.TrimSpace(req.Note)
	if cleanTitle == "" {
		c.JSON(http.StatusBadRequest, gin.H{
			"success": false,
			"error":   "Title cannot be empty",
		})
		return
	}
	if !isValidHTTPURL(cleanURL) {
		c.JSON(http.StatusBadRequest, gin.H{
			"success": false,
			"error":   "Link URL must start with http:// or https://",
		})
		return
	}

	noteType := normalizeNoteType(req.Type)
	now := time.Now().UTC()

	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()

	coll := db.Collection("personal_notes")

	if req.ID != "" {
		if oid, err := primitive.ObjectIDFromHex(req.ID); err == nil {
			update := bson.M{
				"$set": bson.M{
					"title":      cleanTitle,
					"url":        cleanURL,
					"type":       noteType,
					"note":       cleanNote,
					"updated_at": now,
				},
			}
			var updated PersonalNote
			opts := options.FindOneAndUpdate().SetReturnDocument(options.After)
			if err := coll.FindOneAndUpdate(ctx, bson.M{"_id": oid, "uid": uid}, update, opts).Decode(&updated); err == nil {
				c.JSON(http.StatusOK, gin.H{
					"success": true,
					"note":    updated,
				})
				return
			}
		}
	}

	doc := PersonalNote{
		ID:        primitive.NewObjectID(),
		UID:       uid,
		Title:     cleanTitle,
		URL:       cleanURL,
		Type:      noteType,
		Note:      cleanNote,
		CreatedAt: now,
		UpdatedAt: now,
	}

	if _, err := coll.InsertOne(ctx, doc); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"success": false,
			"error":   "Failed to save personal note",
		})
		return
	}

	c.JSON(http.StatusCreated, gin.H{
		"success": true,
		"note":    doc,
	})
}

// DeleteNote removes a personal note owned by the user.
// DELETE /api/v1/notes/:id?uid=...
func (h *NotesHandler) DeleteNote(c *gin.Context) {
	db := h.notesDB()
	if db == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"success": false,
			"error":   "Notes database is unavailable",
		})
		return
	}

	idHex := strings.TrimSpace(c.Param("id"))
	oid, err := primitive.ObjectIDFromHex(idHex)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"success": false,
			"error":   "Invalid note ID",
		})
		return
	}

	uid := strings.TrimSpace(c.Query("uid"))
	if uid == "" {
		if ctxUID, exists := c.Get("uid"); exists && ctxUID != nil {
			if s, ok := ctxUID.(string); ok {
				uid = s
			}
		}
	}
	if uid == "" {
		uid = "default-recorded-user"
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()

	res, err := db.Collection("personal_notes").DeleteOne(ctx, bson.M{"_id": oid, "uid": uid})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"success": false,
			"error":   "Failed to delete personal note",
		})
		return
	}
	if res.DeletedCount == 0 {
		c.JSON(http.StatusNotFound, gin.H{
			"success": false,
			"error":   "Note not found",
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"success": true,
	})
}
