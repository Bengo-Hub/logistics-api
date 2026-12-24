package handlers

import (
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/logistics-service/internal/modules/yearrecap"
)

// SetRecap turns on the Year in Review routes.
func (h *AnalyticsHandler) SetRecap(svc *yearrecap.Service) { h.recap = svc }

// HasRecap reports whether the Year in Review routes should be mounted.
func (h *AnalyticsHandler) HasRecap() bool { return h != nil && h.recap != nil }

// RegisterRecapRoutes mounts the business recap (the router adds the feature and permission
// guards around it).
func (h *AnalyticsHandler) RegisterRecapRoutes(r chi.Router) {
	r.Get("/recap", h.GetRecap)
	r.Get("/recap/launcher", h.GetRecapLauncher)
	r.Post("/recap/refresh", h.RefreshRecap)
}

func (h *AnalyticsHandler) recapYear(r *http.Request, tenantID uuid.UUID) (int, bool) {
	raw := r.URL.Query().Get("year")
	if raw == "" {
		st := h.recap.Settings(r.Context(), tenantID)
		if y, ok := st.LauncherYear(time.Now()); ok {
			return y, true
		}
		return st.CurrentYear(time.Now()), true
	}
	y, err := strconv.Atoi(raw)
	return y, err == nil && y >= 2000 && y <= 9999
}

// GetRecap godoc
// @Summary Year in Review
// @Description The business's delivery year in the shared recap shape, or null when that year is not open yet.
// @Tags Analytics
// @Produce json
// @Param tenant path string true "Tenant slug"
// @Param year query int false "Recap year (defaults to the year in season)"
// @Success 200 {object} recap.Recap
// @Router /{tenant}/recap [get]
func (h *AnalyticsHandler) GetRecap(w http.ResponseWriter, r *http.Request) {
	tenantID := tenantIDFromClaims(r)
	if tenantID == uuid.Nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	if scope := r.URL.Query().Get("scope"); scope != "" && scope != "business" {
		http.Error(w, "logistics has a business recap here; riders use /riders/me/recap", http.StatusBadRequest)
		return
	}
	year, ok := h.recapYear(r, tenantID)
	if !ok {
		http.Error(w, "invalid year", http.StatusBadRequest)
		return
	}
	out, err := h.recap.Business(r.Context(), tenantID, year)
	if err != nil {
		h.log.Error("year recap failed", zap.String("tenant_id", tenantID.String()), zap.Int("year", year), zap.Error(err))
		http.Error(w, "the year recap could not be computed", http.StatusInternalServerError)
		return
	}
	respondJSON(w, http.StatusOK, out)
}

// GetRecapLauncher godoc
// @Summary Year in Review launcher
// @Tags Analytics
// @Produce json
// @Param tenant path string true "Tenant slug"
// @Success 200 {object} recap.Recap
// @Router /{tenant}/recap/launcher [get]
func (h *AnalyticsHandler) GetRecapLauncher(w http.ResponseWriter, r *http.Request) {
	tenantID := tenantIDFromClaims(r)
	if tenantID == uuid.Nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	out, err := h.recap.Launcher(r.Context(), tenantID)
	if err != nil {
		h.log.Error("year recap launcher failed", zap.String("tenant_id", tenantID.String()), zap.Error(err))
		http.Error(w, "the year recap could not be computed", http.StatusInternalServerError)
		return
	}
	respondJSON(w, http.StatusOK, out)
}

// RefreshRecap godoc
// @Summary Recompute the Year in Review
// @Description Drops the cached recap so the next read computes it again (202), or 429 with Retry-After inside the refresh cooldown.
// @Tags Analytics
// @Accept json
// @Param tenant path string true "Tenant slug"
// @Success 202 {object} map[string]string
// @Router /{tenant}/recap/refresh [post]
func (h *AnalyticsHandler) RefreshRecap(w http.ResponseWriter, r *http.Request) {
	tenantID := tenantIDFromClaims(r)
	if tenantID == uuid.Nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	var body struct {
		Year int `json:"year"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Year < 2000 || body.Year > 9999 {
		http.Error(w, "a valid year is required", http.StatusBadRequest)
		return
	}
	wait, err := h.recap.Refresh(r.Context(), tenantID, body.Year)
	if errors.Is(err, yearrecap.ErrRefreshTooSoon) {
		w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(wait.Seconds()))))
		http.Error(w, "the recap was refreshed a moment ago; try again shortly", http.StatusTooManyRequests)
		return
	}
	if err != nil {
		http.Error(w, "the recap could not be refreshed", http.StatusInternalServerError)
		return
	}
	respondJSON(w, http.StatusAccepted, map[string]string{"status": "computing"})
}

// GetMyRecap godoc
// @Summary The rider's own Year in Review
// @Description The signed-in rider's deliveries, distance, on-time share, rating and busiest day for the year, or null when the year is not open or staff recaps are off.
// @Tags Riders
// @Produce json
// @Param tenant path string true "Tenant slug"
// @Param year query int false "Recap year (defaults to the year in season)"
// @Success 200 {object} recap.Recap
// @Router /{tenant}/riders/me/recap [get]
func (h *AnalyticsHandler) GetMyRecap(w http.ResponseWriter, r *http.Request) {
	tenantID, member, ok := currentRiderOf(w, r, h.client, h.log)
	if !ok {
		return
	}
	year, ok := h.recapYear(r, tenantID)
	if !ok {
		http.Error(w, "invalid year", http.StatusBadRequest)
		return
	}
	out, err := h.recap.Rider(r.Context(), tenantID, member.ID, year)
	if err != nil {
		h.log.Error("rider recap failed", zap.String("tenant_id", tenantID.String()), zap.Error(err))
		http.Error(w, "the year recap could not be computed", http.StatusInternalServerError)
		return
	}
	respondJSON(w, http.StatusOK, out)
}
