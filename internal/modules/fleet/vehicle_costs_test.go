package fleet

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	entoutbox "github.com/bengobox/logistics-service/internal/ent/outboxevent"
	entvehicle "github.com/bengobox/logistics-service/internal/ent/vehicle"
	"github.com/bengobox/logistics-service/internal/platform/events"
	"github.com/bengobox/logistics-service/internal/platform/treasury"
)

func TestCostInputCheck(t *testing.T) {
	today := time.Date(2026, 12, 29, 9, 0, 0, 0, time.UTC)
	good := CostInput{RequestID: uuid.New(), Kind: "fuel", Amount: "3500.00", PaidFromID: uuid.New(), Litres: 20}
	for name, c := range map[string]struct {
		change func(*CostInput)
		ok     bool
	}{
		"fuel":             {func(*CostInput) {}, true},
		"yesterday":        {func(in *CostInput) { in.Date = "2026-12-28" }, true},
		"tomorrow":         {func(in *CostInput) { in.Date = "2026-12-30" }, false},
		"no date format":   {func(in *CostInput) { in.Date = "28/12/2026" }, false},
		"unknown kind":     {func(in *CostInput) { in.Kind = "lunch" }, false},
		"nothing paid":     {func(in *CostInput) { in.Amount = "0" }, false},
		"not a number":     {func(in *CostInput) { in.Amount = "NaN" }, false},
		"no account":       {func(in *CostInput) { in.PaidFromID = uuid.Nil }, false},
		"no request id":    {func(in *CostInput) { in.RequestID = uuid.Nil }, false},
		"litres below 0":   {func(in *CostInput) { in.Litres = -1 }, false},
		"odometer below 0": {func(in *CostInput) { in.OdometerKm = -1 }, false},
	} {
		in := good
		c.change(&in)
		err := in.check(today)
		if c.ok != (err == nil) || (err != nil && !errors.Is(err, ErrBadCost)) {
			t.Errorf("%s: %v", name, err)
		}
	}
	empty := good
	if _ = empty.check(today); empty.Date != "2026-12-29" {
		t.Errorf("a cost without a date is of today, got %q", empty.Date)
	}
	tyres := good
	tyres.Kind = "tyres"
	if _ = tyres.check(today); tyres.Litres != 0 {
		t.Error("only fuel has litres")
	}
}

func TestFuelUse(t *testing.T) {
	fill := func(day int, litres, odometer float64, status string) treasury.Expense {
		meta := map[string]any{"litres": litres}
		if odometer > 0 {
			meta["odometer_km"] = odometer
		}
		return treasury.Expense{ExpenseDate: time.Date(2026, 12, day, 0, 0, 0, 0, time.UTC), Status: status, Metadata: meta}
	}
	repair := treasury.Expense{ExpenseDate: time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC), Status: "paid",
		Metadata: map[string]any{"odometer_km": 99999.0}}

	// 500 km on the 20 and 30 litres filled after the first reading; the entry without a reading
	// counts, the one refused in treasury and the fill after the last reading do not.
	got := fuelUse([]treasury.Expense{
		fill(20, 15, 0, "paid"), fill(15, 30, 10500, "paid"), repair, fill(8, 20, 0, "paid"),
		fill(1, 40, 10000, "paid"), fill(10, 70, 10300, "rejected"),
	})
	if got == nil || got.Km != 500 || got.Litres != 50 || got.LitresPer100 != 10 {
		t.Fatalf("fuel use %+v, want 500 km, 50 l, 10 l/100 km", got)
	}
	for name, fills := range map[string][]treasury.Expense{
		"none":             nil,
		"one reading":      {fill(1, 40, 10000, "paid"), fill(5, 20, 0, "paid")},
		"reading went low": {fill(1, 40, 10000, "paid"), fill(5, 20, 9000, "paid")},
	} {
		if u := fuelUse(fills); u != nil {
			t.Errorf("%s: %+v, want nothing", name, u)
		}
	}
}

// books records what the service asks treasury to book.
type books struct{ costs []treasury.Cost }

func (b *books) CostCentreCosts(_ context.Context, _ uuid.UUID, ref string, _, _ time.Time) (*treasury.Costs, error) {
	return &treasury.Costs{Total: "0.00", Currency: ref}, nil
}

func (b *books) RecordCost(_ context.Context, _ uuid.UUID, in treasury.Cost) error {
	b.costs = append(b.costs, in)
	return nil
}

func (b *books) PayingAccounts(context.Context, uuid.UUID) ([]treasury.Account, error) {
	return nil, nil
}

// The business's vehicles are announced to treasury and carry costs, on the outlet of a van that
// sells. A rider's own vehicle does neither.
func TestVehicleInTheBooks(t *testing.T) {
	client, db := testDB(t)
	ctx := context.Background()
	now := time.Now()
	tenantID := uuid.New()
	client.Tenant.Create().SetID(tenantID).SetName("Shop").SetSlug("shop").SetStatus("active").
		SetSyncStatus("synced").SetCreatedAt(now).SetUpdatedAt(now).ExecX(ctx)
	fleetID := client.Fleet.Create().SetTenantID(tenantID).SetTenantSlug("shop").SetName("Riders").SaveX(ctx).ID
	svc := NewService(client, zap.NewNop(), events.NewPublisher(db, zap.NewNop()))
	b := &books{}
	svc.SetBooks(b)
	sent := func(event string) int {
		return client.OutboxEvent.Query().Where(entoutbox.EventType(event)).CountX(ctx)
	}

	van, err := svc.CreateVehicle(ctx, tenantID, uuid.Nil, CreateVehicleRequest{
		VehicleType: "van", Make: "Toyota", Model: "HiAce", LicensePlate: "KDA 123A", ChassisNo: "CH1",
	}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	ref := "logistics.vehicle:" + van.ID.String()
	if cc := costCentre(van); cc.Ref != ref || cc.Code != van.LicensePlate || cc.Name != van.LicensePlate+" Toyota HiAce" {
		t.Fatalf("cost centre %+v", cc)
	}

	outlet := uuid.NewString()
	if van, err = svc.UpdateVehicle(ctx, tenantID, van.ID, UpdateVehicleRequest{OutletID: &outlet}); err != nil {
		t.Fatal(err)
	}
	if van.Metadata[MetaOutletID] != outlet || van.Metadata[MetaChassisNo] != "CH1" {
		t.Fatalf("metadata %v: want the outlet, with the chassis number kept", van.Metadata)
	}
	wrong := "nairobi"
	if _, err := svc.UpdateVehicle(ctx, tenantID, van.ID, UpdateVehicleRequest{OutletID: &wrong}); err == nil {
		t.Fatal("an outlet that is no id must be refused")
	}
	if n := sent(events.EventVehicleSaved); n != 2 {
		t.Fatalf("%d saved events, want 2 (created, changed)", n)
	}

	cost := CostInput{RequestID: uuid.New(), Kind: "fuel", Amount: "3500", PaidFromID: uuid.New(), Litres: 20, OdometerKm: 10000, Note: "Shell"}
	if err := svc.AddVehicleCost(ctx, tenantID, van.ID, cost); err != nil {
		t.Fatal(err)
	}
	got := b.costs[0]
	if got.CostCentre.Ref != ref || got.CategoryCode != "FUEL" || got.SourceRefID != cost.RequestID || got.OutletID == nil ||
		got.OutletID.String() != outlet || got.Metadata["litres"] != 20.0 || got.Description != "Fuel "+van.LicensePlate+": Shell" {
		t.Fatalf("booked %+v", got)
	}
	none, plate, chassis := "", "kda 124a", " ch2 "
	van, err = svc.UpdateVehicle(ctx, tenantID, van.ID, UpdateVehicleRequest{LicensePlate: &plate, ChassisNo: &chassis, Model: &none})
	if err != nil || van.LicensePlate != "KDA 124A" || van.Model != "Unknown" || van.Metadata[MetaChassisNo] != "CH2" || van.Metadata[MetaOutletID] != outlet {
		t.Fatalf("a corrected vehicle keeps its outlet: %v, %v", van, err)
	}
	if cc := costCentre(van); cc.Ref != ref || cc.Code != "KDA 124A" {
		t.Fatalf("a new plate renames the same cost centre: %+v", cc)
	}
	if van, err = svc.UpdateVehicle(ctx, tenantID, van.ID, UpdateVehicleRequest{OutletID: &none, ChassisNo: &none}); err != nil ||
		vehicleOutlet(van) != nil || van.Metadata[MetaChassisNo] != nil {
		t.Fatalf("the van no longer sells and has no chassis number: %v, %v", van, err)
	}
	if costs, err := svc.VehicleCosts(ctx, tenantID, van.ID, now, now); err != nil || costs.Currency != ref {
		t.Fatalf("costs %+v, %v", costs, err)
	}
	if err := svc.AddVehicleCost(ctx, uuid.New(), van.ID, cost); !errors.Is(err, ErrVehicleAbsent) {
		t.Fatalf("another company's vehicle: %v", err)
	}

	own := client.Vehicle.Create().SetTenantID(tenantID).SetFleetID(fleetID).SetVehicleType("motorcycle").SetLicensePlate("KMGX040M").
		SetMake("Boxer").SetModel("150").SetMetadata(map[string]any{MetaVehicleOwner: VehicleOwnerRider}).SaveX(ctx)
	before := sent(events.EventVehicleSaved)
	model := "125"
	if _, err := svc.UpdateVehicle(ctx, tenantID, own.ID, UpdateVehicleRequest{Model: &model}); err != nil {
		t.Fatal(err)
	}
	if sent(events.EventVehicleSaved) != before {
		t.Fatal("a rider's own vehicle has no cost centre")
	}
	if err := svc.AddVehicleCost(ctx, tenantID, own.ID, cost); !errors.Is(err, ErrRidersVehicle) || len(b.costs) != 1 {
		t.Fatalf("cost on a rider's own vehicle: %v", err)
	}

	// An application nobody looked at expires: the rider's own vehicle goes, the business's stays.
	for _, id := range []uuid.UUID{van.ID, own.ID} {
		userID := client.User.Create().SetAuthServiceUserID(uuid.New()).SetTenantID(tenantID).SetEmail(id.String() + "@shop.test").
			SetFullName("Rider").SetStatus("active").SetSyncStatus("synced").SetCreatedAt(now).SetUpdatedAt(now).SaveX(ctx).ID
		client.FleetMember.Create().SetTenantID(tenantID).SetFleetID(fleetID).SetUserID(userID).SetStatus("pending").
			SetVehicleID(id).SetCreatedAt(now.Add(-2 * StaleRiderAge)).ExecX(ctx)
	}
	svc.cleanupStaleRiders(ctx)
	if left := client.Vehicle.Query().Where(entvehicle.TenantID(tenantID)).AllX(ctx); len(left) != 1 || left[0].ID != van.ID ||
		client.FleetMember.Query().CountX(ctx) != 0 {
		t.Fatalf("after the clean-up %d vehicles are left", len(left))
	}

	if err := svc.DeleteVehicle(ctx, tenantID, van.ID); err != nil {
		t.Fatal(err)
	}
	if sent(events.EventVehicleDeleted) != 1 {
		t.Fatal("the deleted van must be announced")
	}
}
