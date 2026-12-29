package fleet

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"
	"go.uber.org/zap"

	"github.com/bengobox/logistics-service/internal/ent"
)

// testDB opens a throwaway schema of the local logistics database.
func testDB(t *testing.T) (*ent.Client, *sql.DB) {
	t.Helper()
	url := os.Getenv("LOGISTICS_TEST_DATABASE_URL")
	if url == "" {
		url = "postgres://postgres:postgres@localhost:5432/logistics?sslmode=disable"
	}
	admin, err := sql.Open("pgx", url)
	if err != nil || admin.Ping() != nil {
		t.Skip("local postgres unavailable")
	}
	schema := "lg_fleet_" + strings.ReplaceAll(uuid.NewString()[:8], "-", "")
	if _, err := admin.Exec("CREATE SCHEMA " + schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.Exec("DROP SCHEMA " + schema + " CASCADE"); _ = admin.Close() })
	db, err := sql.Open("pgx", url+"&search_path="+schema)
	if err != nil {
		t.Fatal(err)
	}
	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	t.Cleanup(func() { _ = client.Close() })
	if err := client.Schema.Create(context.Background()); err != nil {
		t.Fatalf("schema: %v", err)
	}
	return client, db
}

// A staff rider follows their employee record; freelance riders and riders suspended by hand do not.
func TestFollowEmployee(t *testing.T) {
	client, _ := testDB(t)
	ctx := context.Background()
	now := time.Now()
	tenantID := uuid.New()
	client.Tenant.Create().SetID(tenantID).SetName("Shop").SetSlug("shop").SetStatus("active").
		SetSyncStatus("synced").SetCreatedAt(now).SetUpdatedAt(now).ExecX(ctx)
	fleetID := client.Fleet.Create().SetTenantID(tenantID).SetTenantSlug("shop").SetName("Riders").SaveX(ctx).ID
	changes := 0
	svc := NewService(client, zap.NewNop(), nil)
	svc.OnStatusChange(func(context.Context, uuid.UUID) { changes++ })

	// Each rider has a login and a member row with the given terms and status.
	rider := func(kind, status string) (login, member uuid.UUID) {
		login = uuid.New()
		userID := client.User.Create().SetAuthServiceUserID(login).SetTenantID(tenantID).SetEmail(login.String() + "@shop.test").
			SetFullName("Rider").SetStatus("active").SetSyncStatus("synced").SetCreatedAt(now).SetUpdatedAt(now).SaveX(ctx).ID
		m := client.FleetMember.Create().SetTenantID(tenantID).SetFleetID(fleetID).SetUserID(userID).SetStatus(status).
			SetMetadata(map[string]any{MetaEmployment: map[string]any{"type": kind}, "note": "keep"}).SaveX(ctx)
		return login, m.ID
	}
	follow := func(login uuid.UUID, left bool) {
		t.Helper()
		if err := svc.FollowEmployee(ctx, tenantID, login, left); err != nil {
			t.Fatal(err)
		}
	}
	want := func(member uuid.UUID, status, when string) {
		t.Helper()
		m := client.FleetMember.GetX(ctx, member)
		if m.Status != status || m.Metadata["note"] != "keep" {
			t.Fatalf("%s: status %s (want %s), metadata %v", when, m.Status, status, m.Metadata)
		}
	}

	staff, staffRow := rider(EmploymentStaff, "active")
	follow(staff, false)
	want(staffRow, "active", "on staff")
	if changes != 0 {
		t.Fatal("an event that changes nothing must not drop the fleet cache")
	}
	follow(staff, true)
	want(staffRow, "suspended", "left")
	client.FleetMember.UpdateOneID(staffRow).SetStatus("active").ExecX(ctx) // an admin lets them ride
	follow(staff, true)
	want(staffRow, "active", "the same exit told twice")
	client.FleetMember.UpdateOneID(staffRow).SetStatus("suspended").ExecX(ctx)
	follow(staff, false)
	want(staffRow, "active", "back on staff")
	follow(staff, true)
	want(staffRow, "suspended", "left again")

	byHand, byHandRow := rider(EmploymentStaff, "suspended")
	follow(byHand, true)
	follow(byHand, false)
	want(byHandRow, "suspended", "suspended by hand before the exit")

	freelance, freelanceRow := rider(EmploymentFreelance, "active")
	follow(freelance, true)
	want(freelanceRow, "active", "freelance")

	follow(uuid.New(), true) // an employee who does not ride
	if err := svc.FollowEmployee(ctx, uuid.New(), staff, false); err != nil {
		t.Fatal(err)
	}
	want(staffRow, "suspended", "event of another company")
}
