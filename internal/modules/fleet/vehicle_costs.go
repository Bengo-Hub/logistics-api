package fleet

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/logistics-service/internal/ent"
	entvehicle "github.com/bengobox/logistics-service/internal/ent/vehicle"
	"github.com/bengobox/logistics-service/internal/platform/events"
	"github.com/bengobox/logistics-service/internal/platform/treasury"
	"github.com/bengobox/logistics-service/internal/shared/localtime"
)

// MetaOutletID is the vehicle metadata key for the outlet a van sells for. The outlet itself, its
// stock location and its sales target belong to auth-api, inventory-api and treasury-api.
const MetaOutletID = "outlet_id"

// Errors of vehicle costs.
var (
	ErrBadCost       = errors.New("fleet: check the cost")
	ErrRidersVehicle = errors.New("fleet: this vehicle belongs to the rider, so its costs are not the business's")
)

// Books is treasury-api, which keeps the cost centre of a vehicle and every amount on it.
type Books interface {
	CostCentreCosts(ctx context.Context, tenantID uuid.UUID, ref string, from, to time.Time) (*treasury.Costs, error)
	RecordCost(ctx context.Context, tenantID uuid.UUID, in treasury.Cost) error
	PayingAccounts(ctx context.Context, tenantID uuid.UUID) ([]treasury.Account, error)
}

// SetBooks wires treasury-api.
func (s *Service) SetBooks(b Books) { s.books = b }

// costKinds are the costs a vehicle can have, with treasury's expense category for each.
var costKinds = map[string]struct{ label, category string }{
	"fuel":      {"Fuel", "FUEL"},
	"repair":    {"Repair", "VEHICLE_REPAIRS"},
	"service":   {"Service", "VEHICLE_REPAIRS"},
	"tyres":     {"Tyres", "VEHICLE_REPAIRS"},
	"toll":      {"Toll", "TOLLS_PARKING"},
	"parking":   {"Parking", "TOLLS_PARKING"},
	"insurance": {"Insurance", "VEHICLE_INSURANCE"},
	"other":     {"Other cost", "VEHICLE_OTHER"},
}

func riderOwned(v *ent.Vehicle) bool { return v.Metadata[MetaVehicleOwner] == VehicleOwnerRider }

// costCentre names a vehicle's cost centre: the plate, with make and model in the name.
func costCentre(v *ent.Vehicle) treasury.CostCentre {
	name := v.LicensePlate
	for _, part := range []string{v.Make, v.Model} {
		if part != "" && part != "Unknown" {
			name += " " + part
		}
	}
	return treasury.CostCentre{Ref: "logistics.vehicle:" + v.ID.String(), Code: v.LicensePlate, Name: name}
}

// vehicleSaved tells treasury about a new or changed vehicle of the business, so that it has a cost
// centre before the first bill comes in. A lost event is made good by the first cost recorded here.
func (s *Service) vehicleSaved(ctx context.Context, v *ent.Vehicle) {
	if !riderOwned(v) {
		s.publishVehicle(ctx, events.EventVehicleSaved, v)
	}
}

// vehicleDeleted closes the cost centre. What is booked on it stays.
func (s *Service) vehicleDeleted(ctx context.Context, v *ent.Vehicle) {
	if !riderOwned(v) {
		s.publishVehicle(ctx, events.EventVehicleDeleted, v)
	}
}

func (s *Service) publishVehicle(ctx context.Context, event string, v *ent.Vehicle) {
	cc := costCentre(v)
	if err := s.publisher.PublishVehicle(ctx, v.TenantID, event, events.VehicleEventData{
		VehicleID: v.ID.String(), Ref: cc.Ref, Code: cc.Code, Name: cc.Name,
	}); err != nil {
		s.log.Warn("vehicle event not sent", zap.String("event", event), zap.String("vehicle_id", v.ID.String()), zap.Error(err))
	}
}

// CostInput is one cost of a vehicle that has been paid.
type CostInput struct {
	// RequestID is made by the caller for each entry, so sending it twice books it once.
	RequestID     uuid.UUID `json:"request_id"`
	Kind          string    `json:"kind"`
	Amount        string    `json:"amount"`
	Date          string    `json:"date"` // YYYY-MM-DD, empty: today
	PaidFromID    uuid.UUID `json:"paid_from_account_id"`
	Litres        float64   `json:"litres,omitempty"`
	OdometerKm    float64   `json:"odometer_km,omitempty"`
	Note          string    `json:"note,omitempty"`
	SubmittedByID uuid.UUID `json:"-"`
}

func (in *CostInput) check(today time.Time) error {
	if _, ok := costKinds[in.Kind]; !ok {
		return fmt.Errorf("%w: choose what it was for", ErrBadCost)
	}
	// Written as "not above 0" because NaN parses and is neither above nor below 0.
	if amount, err := strconv.ParseFloat(strings.TrimSpace(in.Amount), 64); err != nil || !(amount > 0) || math.IsInf(amount, 0) {
		return fmt.Errorf("%w: the amount must be above 0", ErrBadCost)
	}
	if in.RequestID == uuid.Nil {
		return fmt.Errorf("%w: request_id is missing", ErrBadCost)
	}
	if in.PaidFromID == uuid.Nil {
		return fmt.Errorf("%w: choose the account it was paid from", ErrBadCost)
	}
	if in.Date == "" {
		in.Date = today.Format(time.DateOnly)
	}
	if d, err := time.Parse(time.DateOnly, in.Date); err != nil || d.Format(time.DateOnly) > today.Format(time.DateOnly) {
		return fmt.Errorf("%w: the date must be today or earlier", ErrBadCost)
	}
	if in.Litres < 0 || in.OdometerKm < 0 {
		return fmt.Errorf("%w: litres and odometer cannot be below 0", ErrBadCost)
	}
	if in.Kind != "fuel" {
		in.Litres = 0
	}
	return nil
}

// AddVehicleCost books a paid cost on the vehicle's cost centre, and on the outlet the van sells
// for when it has one, so that outlet's profit is after the van's costs.
func (s *Service) AddVehicleCost(ctx context.Context, tenantID, vehicleID uuid.UUID, in CostInput) error {
	v, err := s.businessVehicle(ctx, tenantID, vehicleID)
	if err != nil {
		return err
	}
	if err := in.check(time.Now().In(localtime.Location)); err != nil {
		return err
	}
	kind := costKinds[in.Kind]
	desc := kind.label + " " + v.LicensePlate
	if note := strings.TrimSpace(in.Note); note != "" {
		desc += ": " + note
	}
	meta := map[string]any{"vehicle_id": v.ID.String(), "kind": in.Kind}
	if in.Litres > 0 {
		meta["litres"] = in.Litres
	}
	if in.OdometerKm > 0 {
		meta["odometer_km"] = in.OdometerKm
	}
	cost := treasury.Cost{
		SourceService: "logistics", SourceRefID: in.RequestID, CostCentre: costCentre(v), CategoryCode: kind.category,
		Description: desc, Amount: strings.TrimSpace(in.Amount), ExpenseDate: in.Date, PaidFromAccountID: in.PaidFromID,
		OutletID: vehicleOutlet(v), Metadata: meta,
	}
	if in.SubmittedByID != uuid.Nil {
		cost.SubmittedBy = in.SubmittedByID.String()
	}
	return s.books.RecordCost(ctx, tenantID, cost)
}

// VehicleCosts is what a vehicle has cost in a period, with its fuel use when the fills say enough.
type VehicleCosts struct {
	*treasury.Costs
	Fuel *FuelUse `json:"fuel,omitempty"`
}

// VehicleCosts reads the costs of a vehicle from treasury.
func (s *Service) VehicleCosts(ctx context.Context, tenantID, vehicleID uuid.UUID, from, to time.Time) (*VehicleCosts, error) {
	v, err := s.businessVehicle(ctx, tenantID, vehicleID)
	if err != nil {
		return nil, err
	}
	costs, err := s.books.CostCentreCosts(ctx, tenantID, costCentre(v).Ref, from, to)
	if err != nil {
		return nil, err
	}
	return &VehicleCosts{Costs: costs, Fuel: fuelUse(costs.Expenses)}, nil
}

// PayingAccounts lists the accounts a cost can be paid from.
func (s *Service) PayingAccounts(ctx context.Context, tenantID uuid.UUID) ([]treasury.Account, error) {
	return s.books.PayingAccounts(ctx, tenantID)
}

func (s *Service) businessVehicle(ctx context.Context, tenantID, vehicleID uuid.UUID) (*ent.Vehicle, error) {
	v, err := s.client.Vehicle.Query().Where(entvehicle.ID(vehicleID), entvehicle.TenantID(tenantID)).Only(ctx)
	if ent.IsNotFound(err) {
		return nil, ErrVehicleAbsent
	}
	if err != nil {
		return nil, fmt.Errorf("fleet: get vehicle: %w", err)
	}
	if riderOwned(v) {
		return nil, ErrRidersVehicle
	}
	return v, nil
}

// vehicleOutlet is the outlet a van sells for, nil for any other vehicle.
func vehicleOutlet(v *ent.Vehicle) *uuid.UUID {
	raw, _ := v.Metadata[MetaOutletID].(string)
	if id, err := uuid.Parse(raw); err == nil {
		return &id
	}
	return nil
}

// FuelUse is the fuel a vehicle used over a distance.
type FuelUse struct {
	Km           float64 `json:"km"`
	Litres       float64 `json:"litres"`
	LitresPer100 float64 `json:"litres_per_100km"`
}

// fuelUse works out consumption between the first and the last fill with an odometer reading. The
// first fill was for the road before it, so its litres do not count. nil without two readings that
// go up.
func fuelUse(expenses []treasury.Expense) *FuelUse {
	type fill struct {
		at           time.Time
		litres, odom float64
	}
	var fills []fill
	for _, e := range expenses {
		litres, _ := e.Metadata["litres"].(float64)
		if litres <= 0 || e.Status == "rejected" || e.Status == "cancelled" {
			continue
		}
		odom, _ := e.Metadata["odometer_km"].(float64)
		fills = append(fills, fill{e.ExpenseDate, litres, odom})
	}
	slices.SortStableFunc(fills, func(a, b fill) int { return cmp.Or(a.at.Compare(b.at), cmp.Compare(a.odom, b.odom)) })
	first := slices.IndexFunc(fills, func(f fill) bool { return f.odom > 0 })
	last := len(fills) - 1
	for last >= 0 && fills[last].odom == 0 {
		last--
	}
	if first < 0 || last <= first || fills[last].odom <= fills[first].odom {
		return nil
	}
	use := &FuelUse{Km: fills[last].odom - fills[first].odom}
	for _, f := range fills[first+1 : last+1] {
		use.Litres += f.litres
	}
	use.LitresPer100 = math.Round(use.Litres/use.Km*1000) / 10
	return use
}
