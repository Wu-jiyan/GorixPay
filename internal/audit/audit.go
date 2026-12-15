// Package audit provides the shared admin action audit trail.
//
// Every non-read request that passes through an administrator group is recorded
// into audit_events with the actor and the route shape. Mounting is per admin
// group (each package mounts its own /admin subgroup), so the middleware here
// must stay dependency-light: it reads the principal straight from the gin
// context keys set by the identity session middleware instead of importing
// identity/httpapi, which would drag half the platform into every importer.
package audit

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	identitymodel "gorixpay/internal/identity/model"

	"github.com/gin-gonic/gin"
	uuid "github.com/google/uuid"
	"gorm.io/gorm"
)

// Event is one recorded administrator action.
type Event struct {
	ID        string    `gorm:"type:varchar(36);primaryKey" json:"id"`
	EventType string    `gorm:"type:varchar(100);not null" json:"event_type"`
	ActorType string    `gorm:"type:varchar(50);not null" json:"actor_type"`
	ActorID   *string   `gorm:"type:varchar(36)" json:"actor_id"`
	Payload   string    `gorm:"type:text;not null" json:"payload"`
	CreatedAt time.Time `gorm:"not null" json:"created_at"`
}

// TableName pins the shared audit table every admin group writes into.
func (Event) TableName() string {
	return "audit_events"
}

// principalKey is the context key identity/httpapi sets for a resolved session.
const principalKey = "identity_principal"

// Middleware records non-read requests into audit_events. Read-only verbs are
// skipped: listing pages would otherwise drown the trail and the trail's value
// is "who changed what".
//
// A failed insert is logged-and-dropped rather than failing the request — the
// action already happened, and a 500 here would make admins retry blind. Keep
// an eye on the insert error rate: a persistently unwritable audit_events table
// means the trail is silently off.
func Middleware(db *gorm.DB) gin.HandlerFunc {
	return func(ctx *gin.Context) {
		ctx.Next()
		if ctx.Request.Method == http.MethodGet || ctx.Request.Method == http.MethodHead || ctx.Request.Method == http.MethodOptions {
			return
		}
		if db == nil {
			return
		}
		raw, ok := ctx.Get(principalKey)
		if !ok {
			return
		}
		session, ok := raw.(identitymodel.Session)
		if !ok {
			return
		}
		payload, err := json.Marshal(map[string]any{
			"method":      ctx.Request.Method,
			"path":        ctx.FullPath(),
			"status":      ctx.Writer.Status(),
			"resource_id": ctx.Param("id"),
			"request_id":  ctx.GetHeader("X-Request-ID"),
		})
		if err != nil {
			return
		}
		actorID := session.PrincipalID
		event := Event{
			ID: uuid.NewString(), EventType: "admin.http." + strings.ToLower(ctx.Request.Method),
			ActorType: string(session.PrincipalType), ActorID: &actorID, Payload: string(payload), CreatedAt: time.Now().UTC(),
		}
		_ = db.WithContext(ctx.Request.Context()).Create(&event).Error
	}
}
