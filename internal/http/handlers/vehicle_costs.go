package handlers

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	authclient "github.com/Bengo-Hub/shared-auth-client"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/logistics-service/internal/modules/fleet"
	"github.com/bengobox/logistics-service/internal/platform/treasury"
	"github.com/bengobox/logistics-service/internal/shared/localtime"
)

// maxCostDays bounds the period of one request.
const maxCostDays = 366

// VehicleCosts handles GET /api/v1/{tenant}/fleet/vehicles/{vehicleId}/costs?from=&to= (dates, both
// included, default the last 12 months): what the vehicle cost and its fuel use, from treasury.
func (h *LogisticsHandler) VehicleCosts(w http.ResponseWriter, r *http.Request) {
	tenantID, vehicleID, ok := vehicleRequest(w, r)
	if !ok {
		return
	}
	to := time.Now().In(localtime.Location)
	from := to.AddDate(-1, 0, 1)
	for key, d := range map[string]*time.Time{"from": &from, "to": &to} {
		raw := r.URL.Query().Get(key)
		if raw == "" {
			continue
		}
		parsed, err := time.Parse(time.DateOnly, raw)
		if err != nil {
			http.Error(w, key+" must be a date (YYYY-MM-DD)", http.StatusBadRequest)
			return
		}
		*d = parsed
	}
	if to.Before(from) || to.Sub(from) > maxCostDays*24*time.Hour {
		http.Error(w, "choose a period of at most a year", http.StatusBadRequest)
		return
	}
	costs, err := h.fleetSvc.VehicleCosts(r.Context(), tenantID, vehicleID, from, to)
	if err != nil {
		h.costError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, costs)
}

// AddVehicleCost handles POST /api/v1/{tenant}/fleet/vehicles/{vehicleId}/costs: a cost that has
// been paid is booked in treasury on the vehicle's cost centre.
func (h *LogisticsHandler) AddVehicleCost(w http.ResponseWriter, r *http.Request) {
	tenantID, vehicleID, ok := vehicleRequest(w, r)
	if !ok {
		return
	}
	var in fleet.CostInput
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&in); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if c, ok := authclient.ClaimsFromContext(r.Context()); ok {
		in.SubmittedByID, _ = uuid.Parse(c.Subject)
	}
	if err := h.fleetSvc.AddVehicleCost(r.Context(), tenantID, vehicleID, in); err != nil {
		h.costError(w, err)
		return
	}
	w.WriteHeader(http.StatusCreated)
}

// VehicleCostAccounts handles GET /api/v1/{tenant}/fleet/vehicles/cost-accounts: the accounts a cost
// can be paid from, by name only. Balances stay in treasury.
func (h *LogisticsHandler) VehicleCostAccounts(w http.ResponseWriter, r *http.Request) {
	tenantID := tenantIDFromClaims(r)
	if tenantID == uuid.Nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	accounts, err := h.fleetSvc.PayingAccounts(r.Context(), tenantID)
	if err != nil {
		h.costError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, map[string]any{"data": accounts})
}

func vehicleRequest(w http.ResponseWriter, r *http.Request) (tenantID, vehicleID uuid.UUID, ok bool) {
	if tenantID = tenantIDFromClaims(r); tenantID == uuid.Nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return tenantID, vehicleID, false
	}
	vehicleID, err := uuid.Parse(chi.URLParam(r, "vehicleId"))
	if err != nil {
		http.Error(w, "invalid vehicle id", http.StatusBadRequest)
		return tenantID, vehicleID, false
	}
	return tenantID, vehicleID, true
}

func (h *LogisticsHandler) costError(w http.ResponseWriter, err error) {
	var refused *treasury.Refusal
	switch {
	case errors.As(err, &refused):
		http.Error(w, refused.Message, refused.Status)
	case errors.Is(err, fleet.ErrVehicleAbsent):
		http.Error(w, err.Error(), http.StatusNotFound)
	case errors.Is(err, fleet.ErrBadCost), errors.Is(err, fleet.ErrRidersVehicle):
		http.Error(w, err.Error(), http.StatusBadRequest)
	default:
		h.log.Error("vehicle costs", zap.Error(err))
		http.Error(w, "The books cannot be reached right now, try again in a moment", http.StatusBadGateway)
	}
}
