package yearrecap

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/Bengo-Hub/httpware/recap"
	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/bengobox/logistics-service/internal/ent"
)

type fakeSettings struct{ platform, tenant string }

func (f fakeSettings) Overrides(context.Context, uuid.UUID) (string, string, error) {
	return f.platform, f.tenant, nil
}

// openDB gives the test its own schema on the local logistics database; skipped when none is
// reachable.
func openDB(t *testing.T) (*ent.Client, *sql.DB) {
	t.Helper()
	if os.Getenv("SKIP_POSTGRES_TESTS") != "" {
		t.Skip("SKIP_POSTGRES_TESTS set")
	}
	url := os.Getenv("LOGISTICS_TEST_DATABASE_URL")
	if url == "" {
		url = "postgres://postgres:postgres@localhost:5432/logistics?sslmode=disable"
	}
	admin, err := sql.Open("pgx", url)
	if err != nil || admin.Ping() != nil {
		t.Skip("local postgres unavailable")
	}
	schema := "lg_recap_" + strings.ReplaceAll(uuid.NewString()[:8], "-", "")
	if _, err := admin.Exec("CREATE SCHEMA " + schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.Exec("DROP SCHEMA " + schema + " CASCADE"); _ = admin.Close() })
	sep := "?"
	if strings.Contains(url, "?") {
		sep = "&"
	}
	db, err := sql.Open("pgx", url+sep+"search_path="+schema)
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

func cardsByKey(r *recap.Recap) map[string]recap.Card {
	out := map[string]recap.Card{}
	for _, c := range r.Cards {
		out[c.Key] = c
	}
	return out
}

// A 2025 delivery year seen on 1 February 2026 (final): delivered jobs only, on time against
// the SLA, peaks in Nairobi time, each rider credited only for the jobs they kept, and other
// tenants, task types and years left out.
func TestYearRecap(t *testing.T) {
	client, db := openDB(t)
	ctx := context.Background()
	nairobi, _ := time.LoadLocation("Africa/Nairobi")
	at := func(y int, m time.Month, d, h, min int) time.Time { return time.Date(y, m, d, h, min, 0, 0, nairobi) }
	now := time.Now()

	tenantA, tenantB, tenantC := uuid.New(), uuid.New(), uuid.New()
	for i, id := range []uuid.UUID{tenantA, tenantB, tenantC} {
		slug := []string{"shop-a", "shop-b", "shop-c"}[i]
		client.Tenant.Create().SetID(id).SetName(slug).SetSlug(slug).SetStatus("active").
			SetSyncStatus("synced").SetCreatedAt(now).SetUpdatedAt(now).ExecX(ctx)
	}
	member := func(tenantID uuid.UUID) uuid.UUID {
		userID := uuid.New()
		client.User.Create().SetID(userID).SetAuthServiceUserID(userID).SetTenantID(tenantID).
			SetEmail(userID.String() + "@shop.test").SetFullName("Rider").SetStatus("active").
			SetSyncStatus("synced").SetCreatedAt(now).SetUpdatedAt(now).ExecX(ctx)
		fleetID := client.Fleet.Create().SetTenantID(tenantID).SetTenantSlug("shop").SetName("Fleet").SaveX(ctx).ID
		return client.FleetMember.Create().SetTenantID(tenantID).SetFleetID(fleetID).SetUserID(userID).SaveX(ctx).ID
	}
	riderOne, riderTwo, riderB := member(tenantA), member(tenantA), member(tenantB)

	type job struct {
		tenant     uuid.UUID
		taskType   string
		status     string
		created    time.Time
		slaAfter   time.Duration // zero means no SLA
		podAfter   time.Duration // zero means no proof of delivery
		distance   string
		zone       string
		kept       uuid.UUID // the rider credited with the job
		declinedBy uuid.UUID
	}
	add := func(j job) {
		meta := map[string]any{}
		if j.distance != "" {
			meta["distance_km"] = j.distance
		}
		if j.zone != "" {
			meta["zone_name"] = j.zone
		}
		c := client.Task.Create().SetTenantID(j.tenant).SetTaskType(j.taskType).SetStatus(j.status).
			SetMetadata(meta).SetCreatedAt(j.created).SetUpdatedAt(j.created)
		if j.slaAfter > 0 {
			c.SetSLADueAt(j.created.Add(j.slaAfter))
		}
		taskID := c.SaveX(ctx).ID
		if j.kept != uuid.Nil {
			client.TaskAssignment.Create().SetTaskID(taskID).SetFleetMemberID(j.kept).SetStatus("completed").ExecX(ctx)
		}
		if j.declinedBy != uuid.Nil {
			client.TaskAssignment.Create().SetTaskID(taskID).SetFleetMemberID(j.declinedBy).SetStatus("declined").ExecX(ctx)
		}
		if j.podAfter > 0 {
			client.ProofOfDelivery.Create().SetTenantID(j.tenant).SetTaskID(taskID).SetFleetMemberID(j.kept).
				SetCapturedAt(j.created.Add(j.podAfter)).ExecX(ctx)
		}
	}
	// Two Friday evening jobs in August for rider one, one on time and one late; rider two
	// declined the second. Rider two's Monday morning job has no SLA and a bad distance.
	add(job{tenant: tenantA, taskType: "delivery", status: "delivered", created: at(2025, time.August, 1, 18, 30),
		slaAfter: time.Hour, podAfter: 30 * time.Minute, distance: "5.5", zone: "Westlands", kept: riderOne})
	add(job{tenant: tenantA, taskType: "delivery", status: "completed", created: at(2025, time.August, 8, 18, 10),
		slaAfter: 30 * time.Minute, podAfter: 45 * time.Minute, distance: "4.5", zone: "Westlands", kept: riderOne, declinedBy: riderTwo})
	add(job{tenant: tenantA, taskType: "delivery", status: "delivered", created: at(2025, time.March, 3, 9, 0),
		podAfter: 20 * time.Minute, distance: "abc", zone: "Kilimani", kept: riderTwo})
	// Left out: a cancelled job, a pickup, next year's job, and another tenant's job.
	add(job{tenant: tenantA, taskType: "delivery", status: "cancelled", created: at(2025, time.August, 15, 18, 0), zone: "Westlands"})
	add(job{tenant: tenantA, taskType: "pickup", status: "delivered", created: at(2025, time.August, 22, 18, 0), kept: riderOne})
	add(job{tenant: tenantA, taskType: "delivery", status: "delivered", created: at(2026, time.January, 2, 10, 0), kept: riderOne})
	add(job{tenant: tenantB, taskType: "delivery", status: "delivered", created: at(2025, time.August, 1, 18, 0), kept: riderB})
	// Last year, for the growth card: two delivered jobs.
	add(job{tenant: tenantA, taskType: "delivery", status: "delivered", created: at(2024, time.May, 2, 12, 0), kept: riderOne})
	add(job{tenant: tenantA, taskType: "delivery", status: "delivered", created: at(2024, time.June, 2, 12, 0), kept: riderOne})

	rate := func(rider uuid.UUID, stars int, when time.Time) {
		client.RiderRating.Create().SetTenantID(tenantA).SetFleetMemberID(rider).SetRating(stars).SetCreatedAt(when).ExecX(ctx)
	}
	rate(riderOne, 5, at(2025, time.August, 1, 20, 0))
	rate(riderOne, 4, at(2025, time.August, 8, 20, 0))
	rate(riderOne, 1, at(2024, time.June, 2, 14, 0))

	svc := NewService(NewStore(db), fakeSettings{}, nil, nil)
	svc.now = func() time.Time { return at(2026, time.February, 1, 9, 0) }

	t.Run("business", func(t *testing.T) {
		r, err := svc.Business(ctx, tenantA, 2025)
		if err != nil || r == nil {
			t.Fatalf("business: %v %v", r, err)
		}
		if !r.Final || len(r.Missing) != 0 {
			t.Fatalf("final %v missing %v", r.Final, r.Missing)
		}
		c := cardsByKey(r)
		want := map[string]float64{
			"logistics_deliveries": 3, "logistics_on_time": 50, "logistics_avg_time": 32,
			"logistics_distance": 10, "logistics_top_zone": 2, "logistics_busiest_month": 2,
			"logistics_busiest_weekday": 2, "logistics_busiest_hour": 2, "logistics_riders": 2,
			"logistics_growth": 3,
		}
		for key, v := range want {
			if got, ok := c[key]; !ok || got.Value != v {
				t.Errorf("%s = %+v, want %v", key, got, v)
			}
		}
		if c["logistics_top_zone"].Label != "Westlands" || c["logistics_busiest_month"].Label != "August" ||
			c["logistics_busiest_weekday"].Label != "Friday" || !strings.HasPrefix(c["logistics_busiest_hour"].Label, "18:00") {
			t.Errorf("labels: %q %q %q %q", c["logistics_top_zone"].Label, c["logistics_busiest_month"].Label,
				c["logistics_busiest_weekday"].Label, c["logistics_busiest_hour"].Label)
		}
		if g := c["logistics_growth"]; g.ChangePct == nil || *g.ChangePct != 50 {
			t.Errorf("growth %+v", g)
		}
	})

	t.Run("riders", func(t *testing.T) {
		one, err := svc.Rider(ctx, tenantA, riderOne, 2025)
		if err != nil || one == nil {
			t.Fatalf("rider one: %v %v", one, err)
		}
		c := cardsByKey(one)
		for key, v := range map[string]float64{"rider_deliveries": 2, "rider_distance": 10, "rider_on_time": 50, "rider_rating": 4.5, "rider_busiest_weekday": 2} {
			if got, ok := c[key]; !ok || got.Value != v {
				t.Errorf("rider one %s = %+v, want %v", key, got, v)
			}
		}
		// The job rider two declined is not theirs; their own job had no SLA and no usable distance.
		two, err := svc.Rider(ctx, tenantA, riderTwo, 2025)
		if err != nil || two == nil {
			t.Fatalf("rider two: %v %v", two, err)
		}
		c = cardsByKey(two)
		if c["rider_deliveries"].Value != 1 || c["rider_busiest_weekday"].Label != "Monday" {
			t.Errorf("rider two cards %+v", two.Cards)
		}
		for _, key := range []string{"rider_distance", "rider_on_time", "rider_rating"} {
			if _, ok := c[key]; ok {
				t.Errorf("rider two should have no %s card", key)
			}
		}
		// Another tenant's rider is not reachable through this tenant.
		other, err := svc.Rider(ctx, tenantA, riderB, 2025)
		if err != nil || other == nil || len(other.Cards) != 0 || len(other.Missing) != 1 {
			t.Errorf("other tenant's rider: %+v %v", other, err)
		}
	})

	t.Run("staff recaps off", func(t *testing.T) {
		off := NewService(NewStore(db), fakeSettings{tenant: `{"staff_recaps": false}`}, nil, nil)
		off.now = svc.now
		if r, err := off.Rider(ctx, tenantA, riderOne, 2025); err != nil || r != nil {
			t.Fatalf("staff recaps off: %v %v", r, err)
		}
	})

	t.Run("closed and empty years", func(t *testing.T) {
		// 2026 does not open until 1 December 2026.
		if r, err := svc.Business(ctx, tenantA, 2026); err != nil || r != nil {
			t.Fatalf("2026 on 1 February: %v %v", r, err)
		}
		r, err := svc.Business(ctx, tenantC, 2025)
		if err != nil || r == nil {
			t.Fatalf("empty year: %v %v", r, err)
		}
		if len(r.Cards) != 0 || len(r.Missing) != 1 || r.Missing[0].Reason != "no_activity" {
			t.Fatalf("empty year %+v", r)
		}
	})
}
